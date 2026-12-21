package importer

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/zond-app/zond/internal/domain"
	"github.com/zond-app/zond/internal/netguard"
	"github.com/zond-app/zond/internal/storage"
)

func TestProtoTransitiveImport_BreakingChanges_SymlinkEscape_ZeroDiff(t *testing.T) {
	root := t.TempDir()
	outsideDir := t.TempDir()
	outsideProto := filepath.Join(outsideDir, "secret.proto")
	_ = os.WriteFile(outsideProto, []byte(`syntax="proto3"; package secret; message S { string x = 1; }`), 0o600)

	commonPath := filepath.Join(root, "common.proto")
	svcPath := filepath.Join(root, "orders.proto")

	commonV1 := `syntax = "proto3";
package acme.common.v1;
enum OrderState {
  ORDER_STATE_UNSPECIFIED = 0;
  ORDER_STATE_OPEN = 1;
  ORDER_STATE_LEGACY = 2;
}
message Filter {
  int32 limit = 1;
  string tag = 2;
  OrderState state = 3;
}
`
	svcProto := `syntax = "proto3";
package acme.orders.v1;
import "common.proto";
import "google/api/annotations.proto";
import "google/rpc/status.proto";

message ListOrdersRequest {
  acme.common.v1.Filter filter = 1;
}
message ListOrdersResponse {
  google.rpc.Status status = 1;
}
message PingRequest { string msg = 1; }
message PingResponse { string msg = 1; }

service OrderService {
  rpc ListOrders(ListOrdersRequest) returns (ListOrdersResponse) {
    option (google.api.http) = { get: "/v1/orders" };
  }
  rpc Ping(PingRequest) returns (PingResponse);
}
`
	_ = os.WriteFile(commonPath, []byte(commonV1), 0o600)
	_ = os.WriteFile(svcPath, []byte(svcProto), 0o600)

	snap1, err := ImportProtoFiles(t.Context(), "src1", []string{svcPath}, []string{root})
	if err != nil {
		t.Fatalf("ImportProtoFiles v1: %v", err)
	}
	if len(snap1.Operations) != 2 {
		t.Fatalf("expected 2 unary ops, got %d", len(snap1.Operations))
	}

	col := domain.Collection{
		ID:      "col1",
		Name:    "Orders",
		Sources: []domain.Source{{ID: "src1", Kind: domain.SourceKindProto, Name: "orders.proto"}},
	}
	col, res1 := MergeCatalog(col, "src1", snap1, "proto v1")
	if !res1.Changed || len(res1.AddedOps) != 2 {
		t.Fatalf("unexpected initial merge result: %+v", res1)
	}

	// Add saved variants: 2 on ListOrders (one uses removed field/enum/changed type), 1 on Ping (unaffected).
	col.Variants = []domain.Variant{
		{
			ID:           "v_list_1",
			OperationKey: "src1:/acme.orders.v1.OrderService/ListOrders",
			Name:         "legacy filter",
			Body:         `{"filter": {"limit": 10, "tag": "vip", "state": "ORDER_STATE_LEGACY"}}`,
		},
		{
			ID:           "v_ping",
			OperationKey: "src1:/acme.orders.v1.OrderService/Ping",
			Name:         "simple ping",
			Body:         `{"msg": "hi"}`,
		},
	}

	// Repeated sync with ZERO changes must yield zero diff (§4).
	_, resNoop := MergeCatalog(col, "src1", snap1, "proto v1")
	if resNoop.Changed {
		t.Fatalf("expected zero diff on unchanged re-sync, got %+v", resNoop)
	}

	// Modify ONLY common.proto: change limit type int32 -> string, remove tag, remove ORDER_STATE_LEGACY.
	commonV2 := `syntax = "proto3";
package acme.common.v1;
enum OrderState {
  ORDER_STATE_UNSPECIFIED = 0;
  ORDER_STATE_OPEN = 1;
}
message Filter {
  string limit = 1;
  OrderState state = 3;
}
`
	_ = os.WriteFile(commonPath, []byte(commonV2), 0o600)

	changed, err := SourceFilesChanged(col.Sources[0].TrackedFiles, nil)
	if err != nil || !changed {
		t.Fatalf("expected SourceFilesChanged=true after editing common.proto, got %v err=%v", changed, err)
	}

	snap2, err := ImportProtoFiles(t.Context(), "src1", []string{svcPath}, []string{root})
	if err != nil {
		t.Fatalf("ImportProtoFiles v2: %v", err)
	}
	col2, res2 := MergeCatalog(col, "src1", snap2, "proto v2")
	if !res2.Changed || len(res2.AffectedVariants) != 1 || res2.AffectedVariants[0].VariantID != "v_list_1" {
		t.Fatalf("expected v_list_1 affected by common.proto breaking change, got %+v", res2.AffectedVariants)
	}

	// Variants must be preserved intact; v_ping stays clean; v_list_1 marked NeedsReview.
	if len(col2.Variants) != 2 {
		t.Fatalf("expected both variants preserved, got %d", len(col2.Variants))
	}
	for _, v := range col2.Variants {
		if v.ID == "v_list_1" && (!v.NeedsReview || len(v.ReviewReasons) == 0) {
			t.Errorf("expected v_list_1 marked NeedsReview with reasons")
		}
		if v.ID == "v_ping" && v.NeedsReview {
			t.Errorf("expected unaffected v_ping NOT marked NeedsReview")
		}
	}

	// Test os.Root symlink escape rejection (§7).
	symlinkPath := filepath.Join(root, "escape.proto")
	if err := os.Symlink(outsideProto, symlinkPath); err == nil {
		badSvc := filepath.Join(root, "bad.proto")
		_ = os.WriteFile(badSvc, []byte(`syntax="proto3"; package bad; import "escape.proto";`), 0o600)
		if _, err := ImportProtoFiles(t.Context(), "src_bad", []string{badSvc}, []string{root}); err == nil {
			t.Fatal("expected symlink escape outside os.Root to be rejected")
		}
	}
}

func TestOpenAPI_Swagger2_OpenAPI3_LocalRef_Cyclic_URL_CrossOrigin(t *testing.T) {
	dir := t.TempDir()

	// 1. Swagger 2.0 YAML
	sw2Path := filepath.Join(dir, "swagger.yaml")
	sw2 := `swagger: "2.0"
info:
  title: Legacy API
  version: "1.0"
host: api.example.com
basePath: /v1
schemes: [https]
paths:
  /orders/{id}:
    get:
      summary: Get Order
      tags: [orders]
      parameters:
        - name: id
          in: path
          required: true
          type: string
      responses:
        "200":
          description: ok
`
	_ = os.WriteFile(sw2Path, []byte(sw2), 0o600)
	snapSW2, err := ImportOpenAPIFile(t.Context(), "src_sw2", sw2Path, dir)
	if err != nil {
		t.Fatalf("ImportOpenAPIFile Swagger 2.0 YAML: %v", err)
	}
	if len(snapSW2.Operations) != 1 || snapSW2.Operations[0].Key != "src_sw2:GET /orders/{}" {
		t.Fatalf("unexpected Swagger 2.0 ops: %+v", snapSW2.Operations)
	}

	// 2. OpenAPI 3.0 JSON with local $ref AND cyclic schema (must NOT hang!) + positional path param rename.
	schemaRefPath := filepath.Join(dir, "schemas.json")
	_ = os.WriteFile(schemaRefPath, []byte(`{
		"Node": {
			"type": "object",
			"required": ["name"],
			"properties": {
				"name": { "type": "string" },
				"next": { "$ref": "#/Node" }
			}
		}
	}`), 0o600)

	oa3Path := filepath.Join(dir, "openapi.json")
	oa3 := `{
		"openapi": "3.0.3",
		"info": { "title": "Orders", "version": "1.0" },
		"servers": [{ "url": "https://api.example.com" }],
		"tags": [{ "name": "orders", "description": "Order management" }],
		"components": {
			"securitySchemes": {
				"bearerAuth": { "type": "http", "scheme": "bearer" }
			}
		},
		"paths": {
			"/orders/{orderId}": {
				"post": {
					"tags": ["orders"],
					"parameters": [{ "name": "orderId", "in": "path", "required": true, "schema": { "type": "string" } }],
					"requestBody": {
						"content": {
							"application/json": {
								"schema": { "$ref": "./schemas.json#/Node" }
							}
						}
					},
					"responses": { "200": { "description": "ok" } }
				}
			}
		}
	}`
	_ = os.WriteFile(oa3Path, []byte(oa3), 0o600)
	snapOA3, err := ImportOpenAPIFile(t.Context(), "src_oa3", oa3Path, dir)
	if err != nil {
		t.Fatalf("ImportOpenAPIFile OpenAPI 3.0 with local $ref & cycle: %v", err)
	}
	if len(snapOA3.Operations) != 1 {
		t.Fatalf("expected 1 op, got %d", len(snapOA3.Operations))
	}
	op := snapOA3.Operations[0]
	if op.Key != "src_oa3:POST /orders/{}" || !op.SuggestsBearer || op.SuggestedBase != "https://api.example.com" || op.GroupDescription != "Order management" {
		t.Fatalf("unexpected OpenAPI 3 op metadata: %+v", op)
	}

	// 3. OpenAPI URL with ETag (304) and cross-origin $ref blocking (§4.2, §7).
	etag := `"v1-etag"`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/spec.json":
			if r.Header.Get("If-None-Match") == etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", etag)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"openapi":"3.0.3","info":{"title":"URL","version":"1"},"paths":{"/ping":{"get":{"responses":{"200":{"description":"ok"}}}}}}`))
		case "/cross.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"openapi":"3.0.3","info":{"title":"Cross","version":"1"},"paths":{"/x":{"post":{"requestBody":{"content":{"application/json":{"schema":{"$ref":"http://other-host.invalid/evil.json#/S"}}}},"responses":{"200":{"description":"ok"}}}}}}`))
		}
	}))
	defer srv.Close()

	pool := netguard.NewClientPool()
	defer pool.InvalidateAll()
	env := domain.Environment{Name: "dev", TLSProfile: domain.TLSProfileRef{Mode: domain.TLSModePlaintext}}

	urlSnap, err := ImportOpenAPIURL(t.Context(), OpenAPIURLInput{
		WorkspaceID: "ws1",
		SourceID:    "src_url",
		URLTemplate: srv.URL + "/spec.json",
		Environment: env,
		ClientPool:  pool,
	})
	if err != nil || len(urlSnap.Operations) != 1 || urlSnap.ETag != etag {
		t.Fatalf("URL import failed: err=%v snap=%+v", err, urlSnap)
	}

	// Conditional GET with matching ETag returns NotModified.
	notModSnap, err := ImportOpenAPIURL(t.Context(), OpenAPIURLInput{
		WorkspaceID: "ws1",
		SourceID:    "src_url",
		URLTemplate: srv.URL + "/spec.json",
		Environment: env,
		PrevETag:    etag,
		ClientPool:  pool,
	})
	if err != nil || !notModSnap.NotModified {
		t.Fatalf("expected 304 NotModified, got err=%v snap=%+v", err, notModSnap)
	}

	// Cross-origin $ref must be rejected with TrustRequiredError ("external_ref").
	_, crossErr := ImportOpenAPIURL(t.Context(), OpenAPIURLInput{
		WorkspaceID: "ws1",
		SourceID:    "src_cross",
		URLTemplate: srv.URL + "/cross.json",
		Environment: env,
		ClientPool:  pool,
	})
	if trustErr, ok := errors.AsType[*netguard.TrustRequiredError](crossErr); !ok || trustErr.Prompt.Reason != "external_ref" {
		t.Fatalf("expected TrustRequiredError(external_ref) for cross-origin $ref, got %v", crossErr)
	}
}

// TestPerformance1000Operations verifies the §3 target:
// import 1,000 operations <= 3s, reopen collection <= 1s.
func TestPerformance1000Operations(t *testing.T) {
	dir := t.TempDir()
	var b strings.Builder
	b.WriteString(`{"openapi":"3.0.3","info":{"title":"Large","version":"1.0"},"paths":{`)
	for i := range 1000 {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"/res/%d":{"get":{"operationId":"op_%d","tags":["g%d"],"responses":{"200":{"description":"ok"}}}}`, i, i, i%10)
	}
	b.WriteString(`}}`)
	specPath := filepath.Join(dir, "large.json")
	_ = os.WriteFile(specPath, []byte(b.String()), 0o600)

	tImport := time.Now()
	snap, err := ImportOpenAPIFile(t.Context(), "src_large", specPath, dir)
	if err != nil {
		t.Fatalf("import 1000 ops: %v", err)
	}
	importDur := time.Since(tImport)
	if len(snap.Operations) != 1000 {
		t.Fatalf("expected 1000 ops, got %d", len(snap.Operations))
	}
	if importDur > 3*time.Second {
		t.Errorf("import 1000 ops took %v, exceeds 3s target", importDur)
	}

	ws, err := storage.OpenWorkspace(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatalf("open ws: %v", err)
	}
	defer func() { _ = ws.Close() }()

	col, _ := MergeCatalog(domain.Collection{
		ID:      "col_large",
		Name:    "Large",
		Sources: []domain.Source{{ID: "src_large", Kind: domain.SourceKindOpenAPI}},
	}, "src_large", snap, "file")
	if _, err := ws.SaveCollection(col, -1); err != nil {
		t.Fatalf("save 1000 ops: %v", err)
	}

	tReopen := time.Now()
	loaded, err := ws.LoadCollection("col_large")
	if err != nil {
		t.Fatalf("reopen 1000 ops: %v", err)
	}
	reopenDur := time.Since(tReopen)
	if len(loaded.Operations) != 1000 {
		t.Fatalf("expected 1000 loaded ops, got %d", len(loaded.Operations))
	}
	if reopenDur > time.Second {
		t.Errorf("reopen 1000 ops took %v, exceeds 1s target", reopenDur)
	}
	t.Logf("Performance 1000 ops: import=%v (target <=3s), reopen=%v (target <=1s)", importDur, reopenDur)
}

func TestRemoveSource_PrunesOpsVariantsArchiveAndDescriptors(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	protoA := filepath.Join(dirA, "alpha.proto")
	protoB := filepath.Join(dirB, "beta.proto")

	_ = os.WriteFile(protoA, []byte(`syntax = "proto3";
package acme.alpha.v1;
message ReqA { string id = 1; }
message RespA { string ok = 1; }
service AlphaService {
  rpc CallA(ReqA) returns (RespA);
}
`), 0o600)
	_ = os.WriteFile(protoB, []byte(`syntax = "proto3";
package acme.beta.v1;
message ReqB { string id = 1; }
message RespB { string ok = 1; }
service BetaService {
  rpc CallB(ReqB) returns (RespB);
}
`), 0o600)

	snapA, err := ImportProtoFiles(t.Context(), "srcA", []string{protoA}, []string{dirA})
	if err != nil {
		t.Fatalf("ImportProtoFiles A: %v", err)
	}
	snapB, err := ImportProtoFiles(t.Context(), "srcB", []string{protoB}, []string{dirB})
	if err != nil {
		t.Fatalf("ImportProtoFiles B: %v", err)
	}

	col := domain.Collection{
		ID:   "col1",
		Name: "Mixed",
		Sources: []domain.Source{
			{ID: "srcA", Kind: domain.SourceKindProto, Name: "alpha"},
			{ID: "srcB", Kind: domain.SourceKindProto, Name: "beta"},
		},
		ManualRequests: []domain.ManualRequest{
			{ID: "req_manual", Name: "Health", Method: "GET", URL: "https://example.test/health"},
		},
	}
	col, _ = MergeCatalog(col, "srcA", snapA, "alpha")
	col, _ = MergeCatalog(col, "srcB", snapB, "beta")

	col.Variants = []domain.Variant{
		{ID: "varA", OperationKey: "srcA:/acme.alpha.v1.AlphaService/CallA", Name: "A variant"},
		{ID: "varB", OperationKey: "srcB:/acme.beta.v1.BetaService/CallB", Name: "B variant"},
	}
	col.Archive = []domain.ArchivedOp{
		{
			Operation: domain.Operation{Key: "srcA:/acme.alpha.v1.AlphaService/OldA", SourceID: "srcA", Protocol: domain.ProtocolGRPC, Path: "/acme.alpha.v1.AlphaService/OldA"},
			Variants:  []domain.Variant{{ID: "archVarA", OperationKey: "srcA:/acme.alpha.v1.AlphaService/OldA", Name: "Old A"}},
		},
		{
			Operation: domain.Operation{Key: "srcB:/acme.beta.v1.BetaService/OldB", SourceID: "srcB", Protocol: domain.ProtocolGRPC, Path: "/acme.beta.v1.BetaService/OldB"},
			Variants:  []domain.Variant{{ID: "archVarB", OperationKey: "srcB:/acme.beta.v1.BetaService/OldB", Name: "Old B"}},
		},
	}

	// Removing unknown source returns found=false.
	if _, _, found := RemoveSource(col, "src_unknown"); found {
		t.Fatal("expected found=false for nonexistent source")
	}

	// Remove srcA: srcB, its ops/variants/archive, manual requests, and Beta descriptors stay intact.
	afterA, draftKeys, found := RemoveSource(col, "srcA")
	if !found {
		t.Fatal("expected found=true for srcA")
	}
	if len(afterA.Sources) != 1 || afterA.Sources[0].ID != "srcB" {
		t.Fatalf("unexpected remaining sources: %+v", afterA.Sources)
	}
	if len(afterA.Operations) != 1 || afterA.Operations[0].SourceID != "srcB" {
		t.Fatalf("unexpected remaining operations: %+v", afterA.Operations)
	}
	if len(afterA.Variants) != 1 || afterA.Variants[0].ID != "varB" {
		t.Fatalf("unexpected remaining variants: %+v", afterA.Variants)
	}
	if len(afterA.Archive) != 1 || afterA.Archive[0].Operation.SourceID != "srcB" {
		t.Fatalf("unexpected remaining archive: %+v", afterA.Archive)
	}
	if len(afterA.ManualRequests) != 1 || afterA.ManualRequests[0].ID != "req_manual" {
		t.Fatalf("manual request should be preserved: %+v", afterA.ManualRequests)
	}
	if len(draftKeys) != 4 {
		t.Fatalf("expected 4 removed draft keys (op + variant + archived op + archived variant), got %v", draftKeys)
	}

	files, _, err := loadProtoDescriptors(afterA.DescriptorSetB64)
	if err != nil {
		t.Fatalf("loadProtoDescriptors after removing srcA: %v", err)
	}
	if _, err := findMethod(files, "/acme.beta.v1.BetaService/CallB"); err != nil {
		t.Fatalf("expected BetaService/CallB descriptor preserved: %v", err)
	}
	if _, err := findMethod(files, "/acme.alpha.v1.AlphaService/CallA"); err == nil {
		t.Fatal("expected AlphaService/CallA descriptor pruned")
	}

	// Remove last gRPC source srcB: DescriptorSetB64 must be cleared completely.
	afterB, _, found := RemoveSource(afterA, "srcB")
	if !found {
		t.Fatal("expected found=true for srcB")
	}
	if len(afterB.Sources) != 0 || len(afterB.Operations) != 0 || len(afterB.Variants) != 0 || len(afterB.Archive) != 0 {
		t.Fatalf("expected empty sources/ops/variants/archive, got %+v", afterB)
	}
	if afterB.DescriptorSetB64 != "" {
		t.Fatalf("expected empty DescriptorSetB64 after removing last gRPC source, got %d bytes", len(afterB.DescriptorSetB64))
	}
}

func TestProtoOneofAndDeprecatedMetadata(t *testing.T) {
	root := t.TempDir()
	protoSrc := `syntax = "proto3";
package sbercloud.inventory.api;

enum FilterMode {
  FILTER_MODE_UNSPECIFIED = 0;
  FILTER_MODE_LEGACY = 1 [deprecated = true];
  FILTER_MODE_ACTIVE = 2;
}

message NestedTarget {
  oneof target_ref {
    string old_ref = 1 [deprecated = true];
    string current_ref = 2;
  }
  string deprecated_nested = 3 [deprecated = true];
}

message ListCustomersWithFiltersRequest {
  oneof root_id {
    string customer_id = 1;
    string product_instance_id = 2;
    string legacy_root_id = 3 [deprecated = true];
  }
  optional string maybe_note = 4;
  string legacy_field = 5 [deprecated = true];
  FilterMode mode = 6;
  NestedTarget nested_target = 7;
}

message ListCustomersWithFiltersResponse {}

service InventoryService {
  rpc ListCustomersWithFilters(ListCustomersWithFiltersRequest) returns (ListCustomersWithFiltersResponse);
  rpc LegacyList(ListCustomersWithFiltersRequest) returns (ListCustomersWithFiltersResponse) {
    option deprecated = true;
  }
}
`
	protoPath := filepath.Join(root, "inventory.proto")
	if err := os.WriteFile(protoPath, []byte(protoSrc), 0o600); err != nil {
		t.Fatalf("write proto: %v", err)
	}

	snap, err := ImportProtoFiles(t.Context(), "src_inv", []string{protoPath}, []string{root})
	if err != nil {
		t.Fatalf("ImportProtoFiles: %v", err)
	}
	if len(snap.Operations) != 2 {
		t.Fatalf("expected 2 operations, got %d", len(snap.Operations))
	}

	var listOp, legacyOp domain.Operation
	for _, op := range snap.Operations {
		switch op.Name {
		case "ListCustomersWithFilters":
			listOp = op
		case "LegacyList":
			legacyOp = op
		}
	}

	if listOp.Deprecated {
		t.Errorf("expected ListCustomersWithFilters Deprecated=false")
	}
	if !legacyOp.Deprecated {
		t.Errorf("expected LegacyList Deprecated=true")
	}

	// DefaultBody must unmarshal strictly via protojson without oneof conflict errors.
	files, dynTypes, err := loadProtoDescriptors(snap.DescriptorSetB64)
	if err != nil {
		t.Fatalf("loadProtoDescriptors: %v", err)
	}
	md, err := findMethod(files, listOp.Path)
	if err != nil {
		t.Fatalf("findMethod: %v", err)
	}
	reqMsg := dynamicpb.NewMessage(md.Input())
	if err := (protojson.UnmarshalOptions{DiscardUnknown: false, Resolver: dynTypes}).Unmarshal([]byte(listOp.DefaultBody), reqMsg); err != nil {
		t.Fatalf("DefaultBody failed strict protojson.Unmarshal: %v\nbody:\n%s", err, listOp.DefaultBody)
	}

	// Verify DefaultBody picks only the first non-deprecated branch per real oneof,
	// omits deprecated fields, and keeps synthetic proto3 optional fields.
	var bodyMap map[string]any
	if err := json.Unmarshal([]byte(listOp.DefaultBody), &bodyMap); err != nil {
		t.Fatalf("json.Unmarshal DefaultBody: %v", err)
	}
	if _, ok := bodyMap["customerId"]; !ok {
		t.Errorf("expected customerId in DefaultBody, got %v", bodyMap)
	}
	if _, ok := bodyMap["productInstanceId"]; ok {
		t.Errorf("expected productInstanceId omitted from DefaultBody (oneof conflict), got %v", bodyMap)
	}
	if _, ok := bodyMap["legacyField"]; ok {
		t.Errorf("expected deprecated legacyField omitted from DefaultBody, got %v", bodyMap)
	}
	if _, ok := bodyMap["maybeNote"]; !ok {
		t.Errorf("expected proto3 optional maybeNote preserved in DefaultBody, got %v", bodyMap)
	}
	if nested, ok := bodyMap["nestedTarget"].(map[string]any); !ok {
		t.Errorf("expected nestedTarget object in DefaultBody, got %T", bodyMap["nestedTarget"])
	} else {
		if _, hasCurrent := nested["currentRef"]; !hasCurrent {
			t.Errorf("expected non-deprecated currentRef chosen in nested oneof, got %v", nested)
		}
		if _, hasOld := nested["oldRef"]; hasOld {
			t.Errorf("expected deprecated oldRef omitted from nested oneof, got %v", nested)
		}
		if _, hasDep := nested["deprecatedNested"]; hasDep {
			t.Errorf("expected deprecatedNested omitted from nested object, got %v", nested)
		}
	}

	// OneofGroups: must include root_id and nestedTarget.target_ref, and NOT synthetic _maybe_note.
	if len(listOp.OneofGroups) != 2 {
		t.Fatalf("expected 2 real oneof groups, got %+v", listOp.OneofGroups)
	}
	if listOp.OneofGroups[0].ParentPath != "" || listOp.OneofGroups[0].Name != "root_id" || len(listOp.OneofGroups[0].Fields) != 3 {
		t.Errorf("unexpected root oneof group: %+v", listOp.OneofGroups[0])
	}
	if listOp.OneofGroups[0].Fields[1].JSONName != "productInstanceId" || listOp.OneofGroups[0].Fields[1].ProtoName != "product_instance_id" {
		t.Errorf("expected camelCase + proto snake_case on oneof field, got %+v", listOp.OneofGroups[0].Fields[1])
	}
	if !listOp.OneofGroups[0].Fields[2].Deprecated {
		t.Errorf("expected legacyRootId marked deprecated in oneof group")
	}
	if listOp.OneofGroups[1].ParentPath != "nestedTarget" || listOp.OneofGroups[1].Name != "target_ref" {
		t.Errorf("unexpected nested oneof group: %+v", listOp.OneofGroups[1])
	}

	// Deprecated fields & enums & snake_case aliases.
	for _, wantDep := range []string{"legacyField", "legacyRootId", "nestedTarget.deprecatedNested", "nestedTarget.oldRef"} {
		if !slices.Contains(listOp.DeprecatedFields, wantDep) {
			t.Errorf("expected %q in DeprecatedFields, got %v", wantDep, listOp.DeprecatedFields)
		}
	}
	if !slices.Contains(listOp.DeprecatedEnums["mode"], "FILTER_MODE_LEGACY") {
		t.Errorf("expected FILTER_MODE_LEGACY in DeprecatedEnums[mode], got %v", listOp.DeprecatedEnums)
	}
	if listOp.FieldAliases["product_instance_id"] != "productInstanceId" || listOp.FieldAliases["nested_target"] != "nestedTarget" {
		t.Errorf("unexpected FieldAliases: %v", listOp.FieldAliases)
	}

	// EnrichCollectionFromDescriptors must hydrate legacy collections lacking stored schema fields.
	strippedCol := domain.Collection{
		ID:               "col_legacy",
		DescriptorSetB64: snap.DescriptorSetB64,
		Operations: []domain.Operation{
			{Key: listOp.Key, Protocol: domain.ProtocolGRPC, Path: listOp.Path},
			{Key: legacyOp.Key, Protocol: domain.ProtocolGRPC, Path: legacyOp.Path},
		},
	}
	enriched := EnrichCollectionFromDescriptors(strippedCol)
	if len(enriched.Operations[0].OneofGroups) != 2 || len(enriched.Operations[0].DeprecatedFields) != 4 {
		t.Errorf("expected enriched oneof & deprecated metadata, got %+v", enriched.Operations[0])
	}
	if !enriched.Operations[1].Deprecated {
		t.Errorf("expected enriched LegacyList Deprecated=true")
	}
}

func TestOpenAPIOneOfAndDeprecatedMetadata(t *testing.T) {
	root := t.TempDir()
	spec := `{
  "openapi": "3.0.3",
  "info": {"title": "Inventory", "version": "1.0.0"},
  "paths": {
    "/customers/search": {
      "post": {
        "operationId": "searchCustomers",
        "deprecated": true,
        "parameters": [
          {"name": "old_cursor", "in": "query", "deprecated": true, "schema": {"type": "string"}}
        ],
        "requestBody": {
          "content": {
            "application/json": {
              "schema": {
                "type": "object",
                "properties": {
                  "customerId": {"type": "string"},
                  "productInstanceId": {"type": "string"},
                  "legacyFlag": {"type": "boolean", "deprecated": true},
                  "nested": {
                    "oneOf": [
                      {"type": "object", "properties": {"byEmail": {"type": "string"}}},
                      {"type": "object", "properties": {"byPhone": {"type": "string", "deprecated": true}}}
                    ]
                  }
                },
                "oneOf": [
                  {"required": ["customerId"]},
                  {"required": ["productInstanceId"]}
                ]
              }
            }
          }
        },
        "responses": {"200": {"description": "ok"}}
      }
    }
  }
}`
	specPath := filepath.Join(root, "openapi.json")
	if err := os.WriteFile(specPath, []byte(spec), 0o600); err != nil {
		t.Fatalf("write spec: %v", err)
	}

	snap, err := ImportOpenAPIFile(t.Context(), "src_oa", specPath, root)
	if err != nil {
		t.Fatalf("ImportOpenAPIFile: %v", err)
	}
	if len(snap.Operations) != 1 {
		t.Fatalf("expected 1 op, got %d", len(snap.Operations))
	}
	op := snap.Operations[0]
	if !op.Deprecated {
		t.Errorf("expected op.Deprecated=true")
	}
	if len(op.QueryParams) != 1 || !op.QueryParams[0].Deprecated {
		t.Errorf("expected deprecated query param, got %+v", op.QueryParams)
	}
	if len(op.OneofGroups) != 2 {
		t.Fatalf("expected 2 OpenAPI oneOf groups (root + nested), got %+v", op.OneofGroups)
	}
	if !slices.Contains(op.DeprecatedFields, "legacyFlag") || !slices.Contains(op.DeprecatedFields, "nested.byPhone") {
		t.Errorf("expected deprecated fields legacyFlag & nested.byPhone, got %v", op.DeprecatedFields)
	}

	var bodyMap map[string]any
	if err := json.Unmarshal([]byte(op.DefaultBody), &bodyMap); err != nil {
		t.Fatalf("json.Unmarshal DefaultBody: %v\nbody:\n%s", err, op.DefaultBody)
	}
	_, hasCust := bodyMap["customerId"]
	_, hasProd := bodyMap["productInstanceId"]
	if hasCust == hasProd {
		t.Errorf("expected exactly one root oneOf branch in DefaultBody, got %v", bodyMap)
	}
	if _, hasLegacy := bodyMap["legacyFlag"]; hasLegacy {
		t.Errorf("expected non-required deprecated legacyFlag omitted from DefaultBody, got %v", bodyMap)
	}
}

func TestOpenAPI_LocalRefPathResolutionCrossPlatform(t *testing.T) {
	if got := filePathToURLPath(`C:\Users\dev\api\openapi.json`); got != "/C:/Users/dev/api/openapi.json" {
		t.Fatalf("filePathToURLPath(windows) = %q", got)
	}
	if got := filePathToURLPath("/tmp/api/openapi.json"); got != "/tmp/api/openapi.json" {
		t.Fatalf("filePathToURLPath(unix) = %q", got)
	}

	winRoot := filePathToURLPath(`C:\Users\dev\api`)
	for _, tc := range []struct {
		name            string
		raw             string
		root            string
		caseInsensitive bool
		want            string
		wantErr         bool
	}{
		{
			name:            "windows same case ref",
			raw:             "/C:/Users/dev/api/schemas.json",
			root:            winRoot,
			caseInsensitive: true,
			want:            "schemas.json",
		},
		{
			name:            "windows different drive letter case",
			raw:             "/c:/users/dev/api/sub/types.yaml",
			root:            winRoot,
			caseInsensitive: true,
			want:            "sub/types.yaml",
		},
		{
			name:            "windows drive path without leading slash",
			raw:             `C:\Users\dev\api\schemas.json`,
			root:            winRoot,
			caseInsensitive: true,
			want:            "schemas.json",
		},
		{
			name:            "windows escape outside root",
			raw:             "/C:/Users/dev/secret.json",
			root:            winRoot,
			caseInsensitive: true,
			wantErr:         true,
		},
		{
			name:            "windows different drive escape",
			raw:             `D:\secret.json`,
			root:            winRoot,
			caseInsensitive: true,
			wantErr:         true,
		},
		{
			name:            "unix valid ref",
			raw:             "/tmp/api/sub/schemas.json",
			root:            "/tmp/api",
			caseInsensitive: false,
			want:            "sub/schemas.json",
		},
		{
			name:            "unix escape outside root",
			raw:             "/etc/passwd",
			root:            "/tmp/api",
			caseInsensitive: false,
			wantErr:         true,
		},
		{
			name:            "relative ref passthrough",
			raw:             "schemas.json",
			root:            winRoot,
			caseInsensitive: true,
			want:            "schemas.json",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveLocalOpenAPIRefPath(tc.raw, tc.root, tc.caseInsensitive)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q, got %q", tc.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tc.raw, err)
			}
			if got != tc.want {
				t.Fatalf("resolveLocalOpenAPIRefPath(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}
