package importer_test

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/zond-app/zond/internal/domain"
	"github.com/zond-app/zond/internal/importer"
)

func TestGenerateOperationBody_GRPC_DeprecatedAndOneof(t *testing.T) {
	root := t.TempDir()
	protoSrc := `syntax = "proto3";
package acme.orders.v1;

import "google/protobuf/empty.proto";
import "google/protobuf/field_mask.proto";
import "google/protobuf/timestamp.proto";
import "google/protobuf/wrappers.proto";

enum Status {
  STATUS_LEGACY = 0 [deprecated = true];
  STATUS_ACTIVE = 1;
}

message LegacyConfig {
  string legacy_url = 1;
  int32 legacy_retries = 2 [deprecated = true];
}

message NestedFilter {
  string tag = 1;
  string old_tag = 2 [deprecated = true];
  oneof only_deprecated {
    string old_a = 3 [deprecated = true];
    int32 old_b = 4 [deprecated = true];
  }
}

message CreateOrderRequest {
  string customer_id = 1;
  int64 amount_cents = 2;
  string legacy_code = 3 [deprecated = true];
  LegacyConfig legacy_config = 4 [deprecated = true];
  NestedFilter filter = 5;
  Status status = 6;
  oneof target {
    string deprecated_target = 7 [deprecated = true];
    string cluster_id = 8;
    string node_id = 9;
  }
  google.protobuf.Timestamp created_at = 10;
  google.protobuf.StringValue comment = 11;
  google.protobuf.FieldMask update_mask = 12;
}

message CreateOrderResponse {}

service OrderService {
  rpc CreateOrder(CreateOrderRequest) returns (CreateOrderResponse);
  rpc Ping(google.protobuf.Empty) returns (google.protobuf.Empty);
}
`
	protoPath := filepath.Join(root, "orders.proto")
	if err := os.WriteFile(protoPath, []byte(protoSrc), 0o600); err != nil {
		t.Fatalf("write proto: %v", err)
	}

	snap, err := importer.ImportProtoFiles(t.Context(), "src_proto", []string{protoPath}, []string{root})
	if err != nil {
		t.Fatalf("ImportProtoFiles: %v", err)
	}

	col := domain.Collection{
		ID:               "col_orders",
		Name:             "Orders",
		Operations:       snap.Operations,
		DescriptorSetB64: snap.DescriptorSetB64,
	}

	createKey := "src_proto:/acme.orders.v1.OrderService/CreateOrder"
	pingKey := "src_proto:/acme.orders.v1.OrderService/Ping"

	// Default (includeDeprecated = false): exclude all deprecated fields and deprecated-only oneofs.
	bodyNoDep, err := importer.GenerateOperationBody(col, createKey, false)
	if err != nil {
		t.Fatalf("GenerateOperationBody(false): %v", err)
	}
	assertValidProtoJSON(t, snap.DescriptorSetB64, "acme.orders.v1.OrderService", "CreateOrder", bodyNoDep)

	var mNoDep map[string]any
	if err := json.Unmarshal([]byte(bodyNoDep), &mNoDep); err != nil {
		t.Fatalf("json.Unmarshal(noDep): %v\n%s", err, bodyNoDep)
	}
	if _, ok := mNoDep["customerId"]; !ok {
		t.Errorf("expected customerId in bodyNoDep: %v", mNoDep)
	}
	if mNoDep["amountCents"] != "0" {
		t.Errorf("expected int64 amountCents=\"0\", got %#v", mNoDep["amountCents"])
	}
	if mNoDep["status"] != "STATUS_ACTIVE" {
		t.Errorf("expected non-deprecated enum STATUS_ACTIVE, got %#v", mNoDep["status"])
	}
	if _, ok := mNoDep["clusterId"]; !ok {
		t.Errorf("expected non-deprecated oneof branch clusterId, got %v", mNoDep)
	}
	if _, ok := mNoDep["deprecatedTarget"]; ok {
		t.Errorf("expected deprecated oneof branch omitted, got %v", mNoDep)
	}
	if _, ok := mNoDep["nodeId"]; ok {
		t.Errorf("expected only one oneof branch set, got %v", mNoDep)
	}
	if _, ok := mNoDep["legacyCode"]; ok {
		t.Errorf("expected deprecated legacyCode excluded by default, got %v", mNoDep)
	}
	if _, ok := mNoDep["legacyConfig"]; ok {
		t.Errorf("expected deprecated legacyConfig excluded by default, got %v", mNoDep)
	}
	if mNoDep["comment"] != "" || mNoDep["updateMask"] != "" {
		t.Errorf("expected well-known scalar wrappers serialized as empty strings, got comment=%#v updateMask=%#v", mNoDep["comment"], mNoDep["updateMask"])
	}
	filterNoDep, ok := mNoDep["filter"].(map[string]any)
	if !ok {
		t.Fatalf("expected filter object, got %T", mNoDep["filter"])
	}
	if _, ok := filterNoDep["tag"]; !ok {
		t.Errorf("expected filter.tag present, got %v", filterNoDep)
	}
	if _, ok := filterNoDep["oldTag"]; ok {
		t.Errorf("expected deprecated filter.oldTag excluded, got %v", filterNoDep)
	}
	if _, ok := filterNoDep["oldA"]; ok {
		t.Errorf("expected deprecated-only oneof oldA excluded by default, got %v", filterNoDep)
	}
	if _, ok := filterNoDep["oldB"]; ok {
		t.Errorf("expected deprecated-only oneof oldB excluded by default, got %v", filterNoDep)
	}

	// includeDeprecated = true: include deprecated fields & deprecated-only oneof fallback, still valid ProtoJSON.
	bodyWithDep, err := importer.GenerateOperationBody(col, createKey, true)
	if err != nil {
		t.Fatalf("GenerateOperationBody(true): %v", err)
	}
	assertValidProtoJSON(t, snap.DescriptorSetB64, "acme.orders.v1.OrderService", "CreateOrder", bodyWithDep)

	var mWithDep map[string]any
	if err := json.Unmarshal([]byte(bodyWithDep), &mWithDep); err != nil {
		t.Fatalf("json.Unmarshal(withDep): %v\n%s", err, bodyWithDep)
	}
	if _, ok := mWithDep["legacyCode"]; !ok {
		t.Errorf("expected deprecated legacyCode included when includeDeprecated=true, got %v", mWithDep)
	}
	legacyCfg, ok := mWithDep["legacyConfig"].(map[string]any)
	if !ok {
		t.Fatalf("expected deprecated legacyConfig object included, got %T", mWithDep["legacyConfig"])
	}
	if _, ok := legacyCfg["legacyUrl"]; !ok {
		t.Errorf("expected legacyConfig.legacyUrl included, got %v", legacyCfg)
	}
	if _, ok := legacyCfg["legacyRetries"]; !ok {
		t.Errorf("expected deprecated legacyConfig.legacyRetries included, got %v", legacyCfg)
	}
	filterWithDep, ok := mWithDep["filter"].(map[string]any)
	if !ok {
		t.Fatalf("expected filter object, got %T", mWithDep["filter"])
	}
	if _, ok := filterWithDep["oldTag"]; !ok {
		t.Errorf("expected deprecated filter.oldTag included, got %v", filterWithDep)
	}
	_, hasOldA := filterWithDep["oldA"]
	_, hasOldB := filterWithDep["oldB"]
	if !hasOldA || hasOldB {
		t.Errorf("expected exactly first fallback branch oldA in deprecated-only oneof, got %v", filterWithDep)
	}

	// Empty message generates "{}".
	pingBody, err := importer.GenerateOperationBody(col, pingKey, false)
	if err != nil {
		t.Fatalf("GenerateOperationBody(Ping): %v", err)
	}
	if pingBody != "{}" {
		t.Errorf("expected \"{}\" for Empty request, got %q", pingBody)
	}

	// Unknown operation returns error.
	if _, err := importer.GenerateOperationBody(col, "src_proto:/nope/Unknown", false); err == nil {
		t.Fatal("expected error for unknown operation key")
	}
}

func TestGenerateOperationBody_OpenAPI_DeprecatedOneOfAndExample(t *testing.T) {
	root := t.TempDir()
	spec := `{
  "openapi": "3.0.3",
  "info": {"title": "Orders", "version": "1.0.0"},
  "paths": {
    "/orders": {
      "post": {
        "operationId": "createOrder",
        "requestBody": {
          "content": {
            "application/json": {
              "schema": {
                "type": "object",
                "required": ["name"],
                "properties": {
                  "name": {"type": "string"},
                  "createdAt": {"type": "string", "format": "date-time"},
                  "customerId": {"type": "string"},
                  "productInstanceId": {"type": "string"},
                  "legacyFlag": {"type": "boolean", "deprecated": true},
                  "legacyObj": {
                    "type": "object",
                    "deprecated": true,
                    "properties": {
                      "oldId": {"type": "integer"},
                      "oldMode": {"type": "string", "enum": ["FAST", "SLOW"]}
                    }
                  },
                  "nested": {
                    "type": "object",
                    "properties": {
                      "keep": {"type": "string"},
                      "oldNested": {"type": "string", "deprecated": true}
                    }
                  },
                  "items": {
                    "type": "array",
                    "items": {
                      "type": "object",
                      "properties": {
                        "sku": {"type": "string"},
                        "oldSku": {"type": "string", "deprecated": true}
                      }
                    }
                  },
                  "depOneof": {
                    "type": "object",
                    "properties": {
                      "oldByEmail": {"type": "string", "deprecated": true},
                      "oldByPhone": {"type": "string", "deprecated": true}
                    },
                    "oneOf": [
                      {"required": ["oldByEmail"]},
                      {"required": ["oldByPhone"]}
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
    },
    "/orders/with-example": {
      "post": {
        "operationId": "createOrderExample",
        "requestBody": {
          "content": {
            "application/json": {
              "example": {
                "name": "Sample Order",
                "legacyNote": "drop me by default"
              },
              "schema": {
                "type": "object",
                "properties": {
                  "name": {"type": "string"},
                  "legacyNote": {"type": "string", "deprecated": true}
                }
              }
            }
          }
        },
        "responses": {"200": {"description": "ok"}}
      }
    },
    "/orders/{id}": {
      "get": {
        "operationId": "getOrder",
        "parameters": [{"name": "id", "in": "path", "required": true, "schema": {"type": "string"}}],
        "responses": {"200": {"description": "ok"}}
      }
    }
  }
}`
	specPath := filepath.Join(root, "openapi.json")
	if err := os.WriteFile(specPath, []byte(spec), 0o600); err != nil {
		t.Fatalf("write spec: %v", err)
	}

	snap, err := importer.ImportOpenAPIFile(t.Context(), "src_oa", specPath, root)
	if err != nil {
		t.Fatalf("ImportOpenAPIFile: %v", err)
	}
	col := domain.Collection{
		ID:         "col_oa",
		Name:       "Orders",
		Operations: snap.Operations,
	}

	createKey := "src_oa:op:createOrder"
	exampleKey := "src_oa:op:createOrderExample"
	getKey := "src_oa:op:getOrder"

	// 1. OpenAPI schema with includeDeprecated = false (default).
	bodyNoDep, err := importer.GenerateOperationBody(col, createKey, false)
	if err != nil {
		t.Fatalf("GenerateOperationBody(createOrder, false): %v", err)
	}
	var mNoDep map[string]any
	if err := json.Unmarshal([]byte(bodyNoDep), &mNoDep); err != nil {
		t.Fatalf("unmarshal bodyNoDep: %v\n%s", err, bodyNoDep)
	}
	if mNoDep["createdAt"] != "2026-01-01T00:00:00Z" {
		t.Errorf("expected date-time format preserved, got %#v", mNoDep["createdAt"])
	}
	_, hasCust := mNoDep["customerId"]
	_, hasProd := mNoDep["productInstanceId"]
	if hasCust == hasProd {
		t.Errorf("expected exactly one root oneOf branch, got %v", mNoDep)
	}
	for _, excluded := range []string{"legacyFlag", "legacyObj"} {
		if _, ok := mNoDep[excluded]; ok {
			t.Errorf("expected deprecated field %q excluded by default, got %v", excluded, mNoDep)
		}
	}
	nestedNoDep := mNoDep["nested"].(map[string]any)
	if _, ok := nestedNoDep["oldNested"]; ok {
		t.Errorf("expected deprecated nested.oldNested excluded, got %v", nestedNoDep)
	}
	itemsNoDep := mNoDep["items"].([]any)
	if len(itemsNoDep) != 1 {
		t.Fatalf("expected 1 sample item, got %v", itemsNoDep)
	}
	if _, ok := itemsNoDep[0].(map[string]any)["oldSku"]; ok {
		t.Errorf("expected deprecated items[].oldSku excluded, got %v", itemsNoDep[0])
	}
	depOneofNoDep := mNoDep["depOneof"].(map[string]any)
	if len(depOneofNoDep) != 0 {
		t.Errorf("expected deprecated-only depOneof empty by default, got %v", depOneofNoDep)
	}

	// 2. OpenAPI schema with includeDeprecated = true.
	bodyWithDep, err := importer.GenerateOperationBody(col, createKey, true)
	if err != nil {
		t.Fatalf("GenerateOperationBody(createOrder, true): %v", err)
	}
	var mWithDep map[string]any
	if err := json.Unmarshal([]byte(bodyWithDep), &mWithDep); err != nil {
		t.Fatalf("unmarshal bodyWithDep: %v\n%s", err, bodyWithDep)
	}
	_, hasCust2 := mWithDep["customerId"]
	_, hasProd2 := mWithDep["productInstanceId"]
	if hasCust2 == hasProd2 {
		t.Errorf("expected no root oneOf conflict when includeDeprecated=true, got %v", mWithDep)
	}
	if v, ok := mWithDep["legacyFlag"]; !ok || v != false {
		t.Errorf("expected legacyFlag=false included, got %#v", mWithDep["legacyFlag"])
	}
	legacyObj, ok := mWithDep["legacyObj"].(map[string]any)
	if !ok {
		t.Fatalf("expected legacyObj object included, got %T", mWithDep["legacyObj"])
	}
	if legacyObj["oldId"] != float64(0) || legacyObj["oldMode"] != "FAST" {
		t.Errorf("unexpected legacyObj fields: %v", legacyObj)
	}
	nestedWithDep := mWithDep["nested"].(map[string]any)
	if _, ok := nestedWithDep["oldNested"]; !ok {
		t.Errorf("expected nested.oldNested included, got %v", nestedWithDep)
	}
	itemsWithDep := mWithDep["items"].([]any)
	if _, ok := itemsWithDep[0].(map[string]any)["oldSku"]; !ok {
		t.Errorf("expected items[].oldSku included, got %v", itemsWithDep[0])
	}
	depOneofWithDep := mWithDep["depOneof"].(map[string]any)
	_, hasOldEmail := depOneofWithDep["oldByEmail"]
	_, hasOldPhone := depOneofWithDep["oldByPhone"]
	if hasOldEmail == hasOldPhone {
		t.Errorf("expected exactly one fallback branch in depOneof when includeDeprecated=true, got %v", depOneofWithDep)
	}

	// 3. OpenAPI media.Example: deprecated fields pruned by default, preserved when includeDeprecated = true.
	exNoDep, err := importer.GenerateOperationBody(col, exampleKey, false)
	if err != nil {
		t.Fatalf("GenerateOperationBody(example, false): %v", err)
	}
	var mExNoDep map[string]any
	if err := json.Unmarshal([]byte(exNoDep), &mExNoDep); err != nil {
		t.Fatalf("unmarshal exNoDep: %v", err)
	}
	if mExNoDep["name"] != "Sample Order" {
		t.Errorf("expected example name preserved, got %v", mExNoDep)
	}
	if _, ok := mExNoDep["legacyNote"]; ok {
		t.Errorf("expected deprecated legacyNote pruned from media.Example by default, got %v", mExNoDep)
	}

	exWithDep, err := importer.GenerateOperationBody(col, exampleKey, true)
	if err != nil {
		t.Fatalf("GenerateOperationBody(example, true): %v", err)
	}
	var mExWithDep map[string]any
	if err := json.Unmarshal([]byte(exWithDep), &mExWithDep); err != nil {
		t.Fatalf("unmarshal exWithDep: %v", err)
	}
	if mExWithDep["legacyNote"] != "drop me by default" {
		t.Errorf("expected deprecated legacyNote preserved from media.Example when includeDeprecated=true, got %v", mExWithDep)
	}

	// 4. GET operation without requestBody returns an error.
	if _, err := importer.GenerateOperationBody(col, getKey, false); err == nil {
		t.Fatal("expected error generating body for GET operation without requestBody schema")
	}
}

func assertValidProtoJSON(t *testing.T, descB64, serviceName, methodName, body string) {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(descB64)
	if err != nil {
		t.Fatalf("decode descriptor set: %v", err)
	}
	var fds descriptorpb.FileDescriptorSet
	if err := proto.Unmarshal(raw, &fds); err != nil {
		t.Fatalf("unmarshal descriptor set: %v", err)
	}
	files, err := protodesc.NewFiles(&fds)
	if err != nil {
		t.Fatalf("protodesc.NewFiles: %v", err)
	}
	desc, err := files.FindDescriptorByName(protoreflect.FullName(serviceName))
	if err != nil {
		t.Fatalf("find service %s: %v", serviceName, err)
	}
	sd := desc.(protoreflect.ServiceDescriptor)
	md := sd.Methods().ByName(protoreflect.Name(methodName))
	if md == nil {
		t.Fatalf("method %s not found", methodName)
	}
	msg := dynamicpb.NewMessage(md.Input())
	um := protojson.UnmarshalOptions{
		DiscardUnknown: false,
		Resolver:       dynamicpb.NewTypes(files),
	}
	if err := um.Unmarshal([]byte(body), msg); err != nil {
		t.Fatalf("generated body failed strict protojson.Unmarshal: %v\nbody:\n%s", err, body)
	}
}
