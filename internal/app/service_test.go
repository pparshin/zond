package app_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/zond-app/zond/internal/app"
	"github.com/zond-app/zond/internal/config"
	"github.com/zond-app/zond/internal/domain"
	"github.com/zond-app/zond/internal/netguard"
	"github.com/zond-app/zond/internal/secrets"
	"github.com/zond-app/zond/internal/storage"
)

func TestEnvironmentsIsolationAndConcurrentCalls(t *testing.T) {
	devSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"env":"dev","auth":"` + r.Header.Get("Authorization") + `"}`))
	}))
	defer devSrv.Close()

	stageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"env":"stage","auth":"` + r.Header.Get("Authorization") + `"}`))
	}))
	defer stageSrv.Close()

	paths := config.Paths{
		ConfigDir: t.TempDir(),
		CacheDir:  t.TempDir(),
		LogDir:    t.TempDir(),
	}
	settings := config.DefaultSettings()
	settings.PollIntervalSeconds = 60

	secStore := secrets.NewMemoryStore()
	svc, err := app.NewService(paths, settings, app.WithSecretStore(secStore))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer svc.Shutdown()

	wsDir := t.TempDir()
	if _, err := svc.OpenWorkspace(wsDir); err != nil {
		t.Fatalf("OpenWorkspace: %v", err)
	}

	// Create dev and stage environments with distinct addresses and distinct Bearer tokens.
	for _, item := range []struct {
		name string
		url  string
		tok  string
	}{
		{name: "dev", url: devSrv.URL, tok: "DEV_TOKEN_111"},
		{name: "stage", url: stageSrv.URL, tok: "STAGE_TOKEN_222"},
	} {
		if err := svc.SaveEnvironment(domain.Environment{
			Name:                 item.name,
			DefaultAuthProfileID: "bearer",
			Variables: []domain.Variable{
				{Name: "baseURL", Value: item.url},
			},
			AuthProfiles: []domain.AuthProfile{
				{ID: "bearer", Name: "Bearer", Mode: domain.AuthModeBearer, BearerSecret: "api_tok"},
			},
			TLSProfile: domain.TLSProfileRef{Mode: domain.TLSModePlaintext},
		}); err != nil {
			t.Fatalf("SaveEnvironment %s: %v", item.name, err)
		}
		if err := svc.SetSecret(item.name, "api_tok", item.tok); err != nil {
			t.Fatalf("SetSecret %s: %v", item.name, err)
		}
		target, _ := netguard.ParseHTTPTarget(item.url)
		if err := svc.AddTrustedRecipient(item.name, target.HostPort(), true, "127.0.0.1"); err != nil {
			t.Fatalf("AddTrustedRecipient %s: %v", item.name, err)
		}
	}

	// Verify dev token cannot be sent to stage host even if user points URL at stage!
	crossResp := svc.SendRequest(t.Context(), domain.ExecutionRequest{
		Protocol:        domain.ProtocolHTTP,
		EnvironmentName: "dev",
		Method:          "GET",
		URL:             stageSrv.URL + "/ping",
	})
	if crossResp.ErrorKind != domain.ErrorKindTrustRequired {
		t.Fatalf("expected TrustRequired when dev env sends token to stage host, got %s (%s)", crossResp.ErrorKind, crossResp.ErrorMessage)
	}

	// Execute dev and stage requests concurrently to verify isolation & race safety (§7).
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			r := svc.SendRequest(t.Context(), domain.ExecutionRequest{
				Protocol:        domain.ProtocolHTTP,
				EnvironmentName: "dev",
				Method:          "GET",
				URL:             "{{baseURL}}/orders",
			})
			if r.StatusCode != 200 || !strings.Contains(r.RawBody, "DEV_TOKEN_111") || strings.Contains(r.RawBody, "STAGE_TOKEN_222") {
				t.Errorf("dev call leaked or failed: %+v", r)
			}
		})
		wg.Go(func() {
			r := svc.SendRequest(t.Context(), domain.ExecutionRequest{
				Protocol:        domain.ProtocolHTTP,
				EnvironmentName: "stage",
				Method:          "GET",
				URL:             "{{baseURL}}/orders",
			})
			if r.StatusCode != 200 || !strings.Contains(r.RawBody, "STAGE_TOKEN_222") || strings.Contains(r.RawBody, "DEV_TOKEN_111") {
				t.Errorf("stage call leaked or failed: %+v", r)
			}
		})
	}
	wg.Wait()
}

func TestSourceParseErrorPreservesSnapshotAndVariants(t *testing.T) {
	paths := config.Paths{
		ConfigDir: t.TempDir(),
		CacheDir:  t.TempDir(),
		LogDir:    t.TempDir(),
	}
	settings := config.DefaultSettings()
	settings.PollIntervalSeconds = 60

	svc, err := app.NewService(paths, settings, app.WithSecretStore(secrets.NewMemoryStore()))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer svc.Shutdown()

	wsDir := t.TempDir()
	if _, err := svc.OpenWorkspace(wsDir); err != nil {
		t.Fatalf("OpenWorkspace: %v", err)
	}

	col, err := svc.CreateCollection("Orders")
	if err != nil {
		t.Fatalf("CreateCollection: %v", err)
	}

	specPath := filepath.Join(wsDir, "api.json")
	validSpec := `{"openapi":"3.0.3","info":{"title":"Orders","version":"1"},"paths":{"/orders":{"get":{"operationId":"listOrders","responses":{"200":{"description":"ok"}}}}}}`
	_ = os.WriteFile(specPath, []byte(validSpec), 0o600)

	col, res, err := svc.AddOpenAPIFileSource(t.Context(), col.ID, "api", specPath)
	if err != nil || len(res.AddedOps) != 1 {
		t.Fatalf("AddOpenAPIFileSource: err=%v res=%+v", err, res)
	}
	srcID := col.Sources[0].ID

	// Save a user variant.
	col, err = svc.SaveVariant(col.ID, domain.Variant{
		OperationKey: col.Operations[0].Key,
		Name:         "all orders",
	})
	if err != nil {
		t.Fatalf("SaveVariant: %v", err)
	}

	// Corrupt spec file -> sync fails, BUT last working operations & variants stay intact and source is marked Stale (§4.5).
	_ = os.WriteFile(specPath, []byte(`{invalid json`), 0o600)
	colAfterErr, _, syncErr := svc.SyncSource(t.Context(), col.ID, srcID, "", false, false)
	if syncErr == nil {
		t.Fatal("expected parse error for corrupted spec")
	}
	if len(colAfterErr.Operations) != 1 || len(colAfterErr.Variants) != 1 {
		t.Fatalf("expected operations and variants preserved on parse error, got ops=%d vars=%d", len(colAfterErr.Operations), len(colAfterErr.Variants))
	}
	if !colAfterErr.Sources[0].Stale || colAfterErr.Sources[0].LastSyncError == "" {
		t.Fatalf("expected source marked Stale with error message, got %+v", colAfterErr.Sources[0])
	}

	// Fix spec file -> recovers cleanly and clears Stale flag.
	_ = os.WriteFile(specPath, []byte(validSpec), 0o600)
	colRecovered, _, err := svc.SyncSource(t.Context(), col.ID, srcID, "", false, false)
	if err != nil {
		t.Fatalf("expected clean recovery, got %v", err)
	}
	if colRecovered.Sources[0].Stale {
		t.Fatal("expected Stale cleared after recovery")
	}
}

func TestCollectionScopedBaseURLOverrides(t *testing.T) {
	newEchoServer := func(label string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/swagger.json" {
				_, _ = w.Write([]byte(`{"openapi":"3.0.3","info":{"title":"` + label + `","version":"1"},"paths":{"/ping":{"get":{"operationId":"ping_` + label + `","responses":{"200":{"description":"ok"}}}}}}`))
				return
			}
			_, _ = w.Write([]byte(`{"service":"` + label + `","token":"` + r.Header.Get("X-Token") + `","tag":"` + r.Header.Get("X-Tag") + `"}`))
		}))
	}

	defaultDevSrv := newEchoServer("default-dev")
	defer defaultDevSrv.Close()
	adminDevSrv := newEchoServer("admin-dev")
	defer adminDevSrv.Close()
	userDevSrv := newEchoServer("user-dev")
	defer userDevSrv.Close()
	adminStageSrv := newEchoServer("admin-stage")
	defer adminStageSrv.Close()

	paths := config.Paths{
		ConfigDir: t.TempDir(),
		CacheDir:  t.TempDir(),
		LogDir:    t.TempDir(),
	}
	settings := config.DefaultSettings()
	settings.PollIntervalSeconds = 60

	svc, err := app.NewService(paths, settings, app.WithSecretStore(secrets.NewMemoryStore()))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer svc.Shutdown()

	if _, err := svc.OpenWorkspace(t.TempDir()); err != nil {
		t.Fatalf("OpenWorkspace: %v", err)
	}

	adminCol, err := svc.CreateCollection("Admin API")
	if err != nil {
		t.Fatalf("CreateCollection Admin: %v", err)
	}
	userCol, err := svc.CreateCollection("User API")
	if err != nil {
		t.Fatalf("CreateCollection User: %v", err)
	}
	defaultCol, err := svc.CreateCollection("Default API")
	if err != nil {
		t.Fatalf("CreateCollection Default: %v", err)
	}

	if err := svc.SaveEnvironment(domain.Environment{
		Name: "dev",
		Variables: []domain.Variable{
			{Name: "baseURL", Value: defaultDevSrv.URL},
			{Name: "tag", Value: "env-tag"},
			{Name: "secretTok", Secret: true},
		},
		CollectionVars: map[string][]domain.Variable{
			adminCol.ID: {
				{Name: "baseURL", Value: adminDevSrv.URL},
				{Name: "tag", Value: "admin-tag"},
				// Attempt to downgrade env secret with plain collection var — must be ignored.
				{Name: "secretTok", Value: "DOWNGRADED"},
			},
		},
		TLSProfile: domain.TLSProfileRef{Mode: domain.TLSModePlaintext},
	}); err != nil {
		t.Fatalf("SaveEnvironment dev: %v", err)
	}
	if err := svc.SetSecret("dev", "secretTok", "REAL_SECRET"); err != nil {
		t.Fatalf("SetSecret: %v", err)
	}
	if err := svc.SaveEnvironment(domain.Environment{
		Name: "stage",
		Variables: []domain.Variable{
			{Name: "baseURL", Value: defaultDevSrv.URL},
		},
		TLSProfile: domain.TLSProfileRef{Mode: domain.TLSModePlaintext},
	}); err != nil {
		t.Fatalf("SaveEnvironment stage: %v", err)
	}

	// Update userCol in dev and adminCol in stage via SaveCollectionEnvVars.
	if err := svc.SaveCollectionEnvVars(userCol.ID, "dev", []domain.Variable{
		{Name: "baseURL", Value: userDevSrv.URL},
	}); err != nil {
		t.Fatalf("SaveCollectionEnvVars user/dev: %v", err)
	}
	if err := svc.SaveCollectionEnvVars(adminCol.ID, "stage", []domain.Variable{
		{Name: "baseURL", Value: adminStageSrv.URL},
	}); err != nil {
		t.Fatalf("SaveCollectionEnvVars admin/stage: %v", err)
	}

	// Trust adminDevSrv for dev so secretTok can be sent to verify sticky secret protection.
	adminTarget, _ := netguard.ParseHTTPTarget(adminDevSrv.URL)
	if err := svc.AddTrustedRecipient("dev", adminTarget.HostPort(), true, "127.0.0.1"); err != nil {
		t.Fatalf("AddTrustedRecipient: %v", err)
	}

	// 1. Admin API in dev uses adminDevSrv, admin-tag, and REAL_SECRET (not DOWNGRADED).
	resp := svc.SendRequest(t.Context(), domain.ExecutionRequest{
		CollectionID:    adminCol.ID,
		EnvironmentName: "dev",
		Protocol:        domain.ProtocolHTTP,
		Method:          "GET",
		URL:             "{{baseURL}}/ping",
		Headers: []domain.KeyValue{
			{Key: "X-Token", Value: "{{secretTok}}", Enabled: true},
			{Key: "X-Tag", Value: "{{tag}}", Enabled: true},
		},
	})
	if resp.StatusCode != 200 || !strings.Contains(resp.RawBody, `"service":"admin-dev"`) || !strings.Contains(resp.RawBody, `"tag":"admin-tag"`) || !strings.Contains(resp.RawBody, `"token":"REAL_SECRET"`) {
		t.Fatalf("unexpected admin/dev response: %+v", resp)
	}

	// 2. Variant variables still beat CollectionVars.
	respVar := svc.SendRequest(t.Context(), domain.ExecutionRequest{
		CollectionID:    adminCol.ID,
		EnvironmentName: "dev",
		Protocol:        domain.ProtocolHTTP,
		Method:          "GET",
		URL:             "{{baseURL}}/ping",
		Variables:       []domain.Variable{{Name: "tag", Value: "variant-tag"}},
		Headers:         []domain.KeyValue{{Key: "X-Tag", Value: "{{tag}}", Enabled: true}},
	})
	if respVar.StatusCode != 200 || !strings.Contains(respVar.RawBody, `"tag":"variant-tag"`) {
		t.Fatalf("expected variant override to win over collection override: %+v", respVar)
	}

	// 3. User API in dev uses userDevSrv while Default API inherits defaultDevSrv.
	userResp := svc.SendRequest(t.Context(), domain.ExecutionRequest{
		CollectionID:    userCol.ID,
		EnvironmentName: "dev",
		Protocol:        domain.ProtocolHTTP,
		Method:          "GET",
		URL:             "{{baseURL}}/ping",
	})
	if userResp.StatusCode != 200 || !strings.Contains(userResp.RawBody, `"service":"user-dev"`) {
		t.Fatalf("unexpected user/dev response: %+v", userResp)
	}
	defResp := svc.SendRequest(t.Context(), domain.ExecutionRequest{
		CollectionID:    defaultCol.ID,
		EnvironmentName: "dev",
		Protocol:        domain.ProtocolHTTP,
		Method:          "GET",
		URL:             "{{baseURL}}/ping",
	})
	if defResp.StatusCode != 200 || !strings.Contains(defResp.RawBody, `"service":"default-dev"`) {
		t.Fatalf("unexpected default/dev response: %+v", defResp)
	}

	// 4. Switching environment to stage routes Admin API to adminStageSrv.
	stageResp := svc.SendRequest(t.Context(), domain.ExecutionRequest{
		CollectionID:    adminCol.ID,
		EnvironmentName: "stage",
		Protocol:        domain.ProtocolHTTP,
		Method:          "GET",
		URL:             "{{baseURL}}/ping",
	})
	if stageResp.StatusCode != 200 || !strings.Contains(stageResp.RawBody, `"service":"admin-stage"`) {
		t.Fatalf("unexpected admin/stage response: %+v", stageResp)
	}

	// 5. OpenAPI URL sync resolves {{baseURL}} using CollectionVars[col.ID].
	syncedCol, syncRes, err := svc.AddOpenAPIURLSource(t.Context(), adminCol.ID, "admin-spec", "{{baseURL}}/swagger.json", "", "dev", false, false)
	if err != nil || len(syncRes.AddedOps) != 1 || syncedCol.Operations[0].Name != "ping_admin-dev" {
		t.Fatalf("expected OpenAPI sync to use adminDevSrv, err=%v res=%+v ops=%+v", err, syncRes, syncedCol.Operations)
	}

	// 6. Deleting a collection cleans up its overrides across all environments without touching other collections.
	if err := svc.DeleteCollection(adminCol.ID); err != nil {
		t.Fatalf("DeleteCollection: %v", err)
	}
	state, err := svc.GetState()
	if err != nil {
		t.Fatalf("GetState: %v", err)
	}
	for _, env := range state.Environments {
		if _, exists := env.CollectionVars[adminCol.ID]; exists {
			t.Fatalf("expected deleted collection %s cleaned up from env %s, got %+v", adminCol.ID, env.Name, env.CollectionVars)
		}
		if env.Name == "dev" {
			if got := env.CollectionVars[userCol.ID]; len(got) != 1 || got[0].Value != userDevSrv.URL {
				t.Fatalf("expected userCol overrides preserved in dev, got %+v", got)
			}
		}
	}
}

func TestDeleteSourceRemovesOpsVariantsDraftsAndDescriptors(t *testing.T) {
	paths := config.Paths{
		ConfigDir: t.TempDir(),
		CacheDir:  t.TempDir(),
		LogDir:    t.TempDir(),
	}
	settings := config.DefaultSettings()
	settings.PollIntervalSeconds = 60

	svc, err := app.NewService(paths, settings, app.WithSecretStore(secrets.NewMemoryStore()))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer svc.Shutdown()

	wsDir := t.TempDir()
	if _, err := svc.OpenWorkspace(wsDir); err != nil {
		t.Fatalf("OpenWorkspace: %v", err)
	}

	col, err := svc.CreateCollection("API")
	if err != nil {
		t.Fatalf("CreateCollection: %v", err)
	}

	// Add a proto directory source (simulating wrong directory added by mistake).
	wrongProtoDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(wrongProtoDir, "wrong.proto"), []byte(`syntax = "proto3";
package wrong.v1;
message PingReq { string msg = 1; }
message PingResp { string msg = 1; }
service WrongService {
  rpc Ping(PingReq) returns (PingResp);
}
`), 0o600)
	col, _, err = svc.AddProtoSource(t.Context(), col.ID, "wrong-dir", []string{wrongProtoDir}, nil)
	if err != nil {
		t.Fatalf("AddProtoSource: %v", err)
	}
	protoSrcID := col.Sources[0].ID
	protoOpKey := col.Operations[0].Key

	// Also add an OpenAPI source and a manual request that should survive deletion.
	specPath := filepath.Join(wsDir, "keep.json")
	_ = os.WriteFile(specPath, []byte(`{"openapi":"3.0.3","info":{"title":"Keep","version":"1"},"paths":{"/keep":{"get":{"operationId":"keepOp","responses":{"200":{"description":"ok"}}}}}}`), 0o600)
	col, _, err = svc.AddOpenAPIFileSource(t.Context(), col.ID, "keep-api", specPath)
	if err != nil {
		t.Fatalf("AddOpenAPIFileSource: %v", err)
	}
	col, err = svc.SaveManualRequest(col.ID, domain.ManualRequest{Name: "Manual", Method: "GET", URL: "https://example.test"})
	if err != nil {
		t.Fatalf("SaveManualRequest: %v", err)
	}

	// Save variants on both sources and a draft on the proto operation.
	col, err = svc.SaveVariant(col.ID, domain.Variant{OperationKey: protoOpKey, Name: "Wrong variant"})
	if err != nil {
		t.Fatalf("SaveVariant proto: %v", err)
	}
	var keepOpKey string
	for _, op := range col.Operations {
		if op.SourceID != protoSrcID {
			keepOpKey = op.Key
		}
	}
	col, err = svc.SaveVariant(col.ID, domain.Variant{OperationKey: keepOpKey, Name: "Keep variant"})
	if err != nil {
		t.Fatalf("SaveVariant keep: %v", err)
	}
	if err := svc.SaveDraft(domain.Draft{
		Key:          protoOpKey,
		CollectionID: col.ID,
		Dirty:        true,
	}); err != nil {
		t.Fatalf("SaveDraft: %v", err)
	}

	// Also add an empty (stale/failed) proto directory source and verify it can be deleted too.
	emptyDir := t.TempDir()
	colWithStale, staleRes, staleErr := svc.AddProtoSource(t.Context(), col.ID, "empty-dir", []string{emptyDir}, nil)
	if staleErr == nil || staleRes.SourceID == "" {
		t.Fatalf("expected stale proto source on empty dir, err=%v res=%+v", staleErr, staleRes)
	}
	if len(colWithStale.Sources) != 3 {
		t.Fatalf("expected 3 sources before deletion, got %d", len(colWithStale.Sources))
	}

	// Delete the stale source first.
	col, err = svc.DeleteSource(col.ID, staleRes.SourceID)
	if err != nil {
		t.Fatalf("DeleteSource stale: %v", err)
	}
	if len(col.Sources) != 2 {
		t.Fatalf("expected 2 sources after deleting stale source, got %d", len(col.Sources))
	}

	// Delete the wrong proto source.
	col, err = svc.DeleteSource(col.ID, protoSrcID)
	if err != nil {
		t.Fatalf("DeleteSource proto: %v", err)
	}
	if len(col.Sources) != 1 || col.Sources[0].Name != "keep-api" {
		t.Fatalf("unexpected remaining sources: %+v", col.Sources)
	}
	if len(col.Operations) != 1 || col.Operations[0].Key != keepOpKey {
		t.Fatalf("unexpected remaining operations: %+v", col.Operations)
	}
	if len(col.Variants) != 1 || col.Variants[0].OperationKey != keepOpKey {
		t.Fatalf("unexpected remaining variants: %+v", col.Variants)
	}
	if len(col.ManualRequests) != 1 {
		t.Fatalf("expected manual request preserved, got %+v", col.ManualRequests)
	}
	if col.DescriptorSetB64 != "" {
		t.Fatalf("expected DescriptorSetB64 cleared, got %d bytes", len(col.DescriptorSetB64))
	}

	st, err := svc.GetState()
	if err != nil {
		t.Fatalf("GetState: %v", err)
	}
	for _, d := range st.Drafts {
		if d.Key == protoOpKey {
			t.Fatalf("expected draft for removed operation %q to be deleted", protoOpKey)
		}
	}

	// Deleting the same source again must return an error.
	if _, err := svc.DeleteSource(col.ID, protoSrcID); err == nil {
		t.Fatal("expected error when deleting already-removed source")
	}
}

func TestReflectionSourceTrustPromptAndRecovery(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	grpcSrv := grpc.NewServer()
	healthpb.RegisterHealthServer(grpcSrv, health.NewServer())
	reflection.Register(grpcSrv)
	go func() { _ = grpcSrv.Serve(lis) }()
	defer grpcSrv.Stop()

	loginSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"fresh-tok"}`))
	}))
	defer loginSrv.Close()

	paths := config.Paths{
		ConfigDir: t.TempDir(),
		CacheDir:  t.TempDir(),
		LogDir:    t.TempDir(),
	}
	settings := config.DefaultSettings()
	settings.PollIntervalSeconds = 60

	svc, err := app.NewService(paths, settings, app.WithSecretStore(secrets.NewMemoryStore()))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer svc.Shutdown()

	if _, err := svc.OpenWorkspace(t.TempDir()); err != nil {
		t.Fatalf("OpenWorkspace: %v", err)
	}
	col, err := svc.CreateCollection("gRPC API")
	if err != nil {
		t.Fatalf("CreateCollection: %v", err)
	}
	if err := svc.SaveEnvironment(domain.Environment{
		Name: "dev",
		Variables: []domain.Variable{
			{Name: "token", Secret: true},
		},
		DefaultAuthProfileID: "bearer-prof",
		AuthProfiles: []domain.AuthProfile{
			{
				ID:           "bearer-prof",
				Name:         "Bearer",
				Mode:         domain.AuthModeBearer,
				HeaderName:   "Authorization",
				HeaderPrefix: "Bearer ",
				BearerSecret: "token",
			},
			{
				ID:           "login-prof",
				Name:         "AutoLogin",
				Mode:         domain.AuthModeAutoLogin,
				HeaderName:   "Authorization",
				HeaderPrefix: "Bearer ",
				Login: &domain.AutoLoginConfig{
					Method:   "POST",
					URL:      loginSrv.URL,
					BodyMode: domain.BodyModeJSON,
					Body:     `{"token":"{{token}}"}`,
					Extractions: []domain.JSONExtract{
						{Variable: "access_token", JSONPointer: "/access_token", Secret: true},
					},
					TokenVar: "access_token",
				},
			},
		},
		TLSProfile: domain.TLSProfileRef{Mode: domain.TLSModePlaintext},
	}); err != nil {
		t.Fatalf("SaveEnvironment: %v", err)
	}
	if err := svc.SetSecret("dev", "token", "secret-val"); err != nil {
		t.Fatalf("SetSecret: %v", err)
	}

	targetAddr := lis.Addr().String()

	// 1. Adding a reflection source with default auth against an untrusted host must return
	//    both TrustRequiredError and a populated SyncResult.TrustPrompt.
	colAfterAdd, res, syncErr := svc.AddReflectionSource(t.Context(), col.ID, "refl", targetAddr, "", "dev", false)
	if _, ok := errors.AsType[*netguard.TrustRequiredError](syncErr); !ok {
		t.Fatalf("expected TrustRequiredError, got %v", syncErr)
	}
	if res.SourceID == "" || res.TrustPrompt == nil {
		t.Fatalf("expected SourceID and TrustPrompt in SyncResult, got %+v", res)
	}
	if res.TrustPrompt.Environment != "dev" || res.TrustPrompt.HostPort != targetAddr || !res.TrustPrompt.AllowPlaintext {
		t.Fatalf("unexpected TrustPrompt: %+v", res.TrustPrompt)
	}
	if len(colAfterAdd.Sources) != 1 || !colAfterAdd.Sources[0].Stale {
		t.Fatalf("expected single stale source, got %+v", colAfterAdd.Sources)
	}

	// 2. EnsureReflectionForEnv must also surface TrustPrompt.
	ensured, err := svc.EnsureReflectionForEnv(t.Context(), col.ID, "dev")
	if err != nil {
		t.Fatalf("EnsureReflectionForEnv: %v", err)
	}
	if len(ensured) != 1 || ensured[0].TrustPrompt == nil || ensured[0].TrustPrompt.HostPort != targetAddr {
		t.Fatalf("expected EnsureReflectionForEnv TrustPrompt, got %+v", ensured)
	}

	// 3. Trusting the recipient and re-syncing must succeed and clear Stale.
	if err := svc.AddTrustedRecipient("dev", targetAddr, true, "127.0.0.1"); err != nil {
		t.Fatalf("AddTrustedRecipient: %v", err)
	}
	colSynced, syncRes, err := svc.SyncSource(t.Context(), col.ID, res.SourceID, "dev", false, false)
	if err != nil {
		t.Fatalf("SyncSource after trust: %v", err)
	}
	if syncRes.TrustPrompt != nil {
		t.Fatalf("unexpected TrustPrompt after trusting host: %+v", syncRes.TrustPrompt)
	}
	if colSynced.Sources[0].Stale {
		t.Fatalf("expected Stale cleared after successful sync, got %+v", colSynced.Sources[0])
	}

	// 4. RefreshAuthToken against untrusted login host must return TrustPrompt, then succeed after trust.
	loginTarget, _ := netguard.ParseHTTPTarget(loginSrv.URL)
	prompt, err := svc.RefreshAuthToken(t.Context(), "dev", "", "login-prof", false)
	if _, ok := errors.AsType[*netguard.TrustRequiredError](err); !ok || prompt == nil {
		t.Fatalf("expected TrustRequiredError with prompt, got prompt=%+v err=%v", prompt, err)
	}
	if prompt.HostPort != loginTarget.HostPort() {
		t.Fatalf("unexpected login TrustPrompt host: %+v", prompt)
	}
	if err := svc.AddTrustedRecipient("dev", loginTarget.HostPort(), true, "127.0.0.1"); err != nil {
		t.Fatalf("AddTrustedRecipient login: %v", err)
	}
	prompt, err = svc.RefreshAuthToken(t.Context(), "dev", "", "login-prof", false)
	if err != nil || prompt != nil {
		t.Fatalf("RefreshAuthToken after trust: prompt=%+v err=%v", prompt, err)
	}
}

func TestAddTrustedRecipientNormalizationAndValidation(t *testing.T) {
	paths := config.Paths{
		ConfigDir: t.TempDir(),
		CacheDir:  t.TempDir(),
		LogDir:    t.TempDir(),
	}
	settings := config.DefaultSettings()
	settings.PollIntervalSeconds = 60

	svc, err := app.NewService(paths, settings, app.WithSecretStore(secrets.NewMemoryStore()))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer svc.Shutdown()

	if _, err := svc.OpenWorkspace(t.TempDir()); err != nil {
		t.Fatalf("OpenWorkspace: %v", err)
	}

	// Host without port defaults to :443; HTTPS URL normalizes to the same canonical host:port.
	if err := svc.AddTrustedRecipient("dev", "admin.sks-dev2.sbercloud.dev", false, ""); err != nil {
		t.Fatalf("AddTrustedRecipient bare host: %v", err)
	}
	if err := svc.AddTrustedRecipient("dev", "https://ADMIN.SKS-DEV2.SBERCLOUD.DEV/api", false, "10.0.0.1"); err != nil {
		t.Fatalf("AddTrustedRecipient https URL: %v", err)
	}
	// HTTP loopback URL normalizes and permits allowPlaintext.
	if err := svc.AddTrustedRecipient("dev", "http://localhost:8080/v1", true, ""); err != nil {
		t.Fatalf("AddTrustedRecipient loopback http: %v", err)
	}

	// Invalid cases must be rejected.
	if err := svc.AddTrustedRecipient("dev", "", false, ""); err == nil {
		t.Fatal("expected error for empty host")
	}
	if err := svc.AddTrustedRecipient("dev", "admin.sks-dev2.sbercloud.dev:443", true, ""); !errors.Is(err, netguard.ErrPlaintextSecrets) {
		t.Fatalf("expected ErrPlaintextSecrets for non-loopback plaintext, got %v", err)
	}
	if err := svc.AddTrustedRecipient("dev", "example.com/path", false, ""); err == nil {
		t.Fatal("expected error for host with path without scheme")
	}
	if err := svc.AddTrustedRecipient("dev", "example.com:99999", false, ""); err == nil {
		t.Fatal("expected error for out-of-range port")
	}

	st, err := svc.GetState()
	if err != nil {
		t.Fatalf("GetState: %v", err)
	}
	got := st.LocalBindings.TrustedRecipients
	if len(got) != 2 {
		t.Fatalf("expected 2 deduplicated trusted recipients, got %+v", got)
	}
	if got[0].HostPort != "admin.sks-dev2.sbercloud.dev:443" || got[0].ResolvedIP != "10.0.0.1" {
		t.Fatalf("unexpected first recipient: %+v", got[0])
	}
	if got[1].HostPort != "localhost:8080" || !got[1].AllowPlaintext {
		t.Fatalf("unexpected second recipient: %+v", got[1])
	}
}

func TestSaveEnvironmentWithSecretsRenameSwapClearAndReveal(t *testing.T) {
	paths := config.Paths{
		ConfigDir: t.TempDir(),
		CacheDir:  t.TempDir(),
		LogDir:    t.TempDir(),
	}
	settings := config.DefaultSettings()
	settings.PollIntervalSeconds = 60

	secStore := secrets.NewMemoryStore()
	svc, err := app.NewService(paths, settings, app.WithSecretStore(secStore))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer svc.Shutdown()

	state, err := svc.OpenWorkspace(t.TempDir())
	if err != nil {
		t.Fatalf("OpenWorkspace: %v", err)
	}
	wsID := state.Meta.ID

	// 1. Initial save with two secrets and one plain variable.
	if err := svc.SaveEnvironmentWithSecrets(domain.Environment{
		Name: "dev",
		Variables: []domain.Variable{
			{Name: "alpha", Secret: true},
			{Name: "beta", Secret: true},
			{Name: "host", Value: "https://dev.example"},
		},
		TLSProfile: domain.TLSProfileRef{Mode: domain.TLSModeSystem},
	}, []app.SecretChange{
		{NewName: "alpha", Value: "VAL_ALPHA", HasValue: true},
		{NewName: "beta", Value: "VAL_BETA", HasValue: true},
	}); err != nil {
		t.Fatalf("initial SaveEnvironmentWithSecrets: %v", err)
	}

	// Reveal declared secrets works; plain or unknown names are rejected.
	if got, err := svc.GetSecret("dev", "alpha"); err != nil || got != "VAL_ALPHA" {
		t.Fatalf("GetSecret(alpha) = %q, %v; want VAL_ALPHA", got, err)
	}
	if _, err := svc.GetSecret("dev", "host"); !errors.Is(err, secrets.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for plain var host, got %v", err)
	}
	if _, err := svc.GetSecret("dev", "unknown"); !errors.Is(err, secrets.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for undeclared secret, got %v", err)
	}

	// 2. Rename alpha -> alpha_renamed without re-entering value; old key must be cleaned up.
	if err := svc.SaveEnvironmentWithSecrets(domain.Environment{
		Name: "dev",
		Variables: []domain.Variable{
			{Name: "alpha_renamed", Secret: true},
			{Name: "beta", Secret: true},
			{Name: "host", Value: "https://dev.example"},
		},
		TLSProfile: domain.TLSProfileRef{Mode: domain.TLSModeSystem},
	}, []app.SecretChange{
		{OldName: "alpha", NewName: "alpha_renamed"},
	}); err != nil {
		t.Fatalf("rename SaveEnvironmentWithSecrets: %v", err)
	}

	if got, err := svc.GetSecret("dev", "alpha_renamed"); err != nil || got != "VAL_ALPHA" {
		t.Fatalf("GetSecret(alpha_renamed) = %q, %v; want VAL_ALPHA", got, err)
	}
	if _, err := secStore.Get(wsID, "dev", "alpha"); !errors.Is(err, secrets.ErrNotFound) {
		t.Fatalf("expected old key alpha deleted from secretStore, got %v", err)
	}

	// 3. Swap alpha_renamed <-> beta without clobbering either value.
	if err := svc.SaveEnvironmentWithSecrets(domain.Environment{
		Name: "dev",
		Variables: []domain.Variable{
			{Name: "beta", Secret: true},
			{Name: "alpha_renamed", Secret: true},
			{Name: "host", Value: "https://dev.example"},
		},
		TLSProfile: domain.TLSProfileRef{Mode: domain.TLSModeSystem},
	}, []app.SecretChange{
		{OldName: "alpha_renamed", NewName: "beta"},
		{OldName: "beta", NewName: "alpha_renamed"},
	}); err != nil {
		t.Fatalf("swap SaveEnvironmentWithSecrets: %v", err)
	}

	if got, err := svc.GetSecret("dev", "beta"); err != nil || got != "VAL_ALPHA" {
		t.Fatalf("after swap GetSecret(beta) = %q, %v; want VAL_ALPHA", got, err)
	}
	if got, err := svc.GetSecret("dev", "alpha_renamed"); err != nil || got != "VAL_BETA" {
		t.Fatalf("after swap GetSecret(alpha_renamed) = %q, %v; want VAL_BETA", got, err)
	}

	// 4. Rename beta -> beta_new while an AuthProfile still references BearerSecret="beta".
	// Both beta_new and beta must remain available so auth does not break.
	if err := svc.SaveEnvironmentWithSecrets(domain.Environment{
		Name: "dev",
		Variables: []domain.Variable{
			{Name: "beta_new", Secret: true},
			{Name: "alpha_renamed", Secret: true},
			{Name: "host", Value: "https://dev.example"},
		},
		AuthProfiles: []domain.AuthProfile{
			{ID: "p1", Name: "Bearer", Mode: domain.AuthModeBearer, BearerSecret: "beta"},
		},
		TLSProfile: domain.TLSProfileRef{Mode: domain.TLSModeSystem},
	}, []app.SecretChange{
		{OldName: "beta", NewName: "beta_new"},
	}); err != nil {
		t.Fatalf("rename with auth ref SaveEnvironmentWithSecrets: %v", err)
	}
	if got, err := svc.GetSecret("dev", "beta_new"); err != nil || got != "VAL_ALPHA" {
		t.Fatalf("GetSecret(beta_new) = %q, %v; want VAL_ALPHA", got, err)
	}
	if got, err := svc.GetSecret("dev", "beta"); err != nil || got != "VAL_ALPHA" {
		t.Fatalf("GetSecret(beta) referenced by AuthProfile = %q, %v; want VAL_ALPHA", got, err)
	}

	// 5. Explicitly clear alpha_renamed and convert beta_new to plain variable.
	if err := svc.SaveEnvironmentWithSecrets(domain.Environment{
		Name: "dev",
		Variables: []domain.Variable{
			{Name: "beta_new", Value: "VAL_ALPHA", Secret: false},
			{Name: "alpha_renamed", Secret: true},
		},
		AuthProfiles: []domain.AuthProfile{
			{ID: "p1", Name: "Bearer", Mode: domain.AuthModeBearer, BearerSecret: "beta"},
		},
		TLSProfile: domain.TLSProfileRef{Mode: domain.TLSModeSystem},
	}, []app.SecretChange{
		{OldName: "beta_new"},
		{OldName: "alpha_renamed", NewName: "alpha_renamed", Delete: true},
	}); err != nil {
		t.Fatalf("clear and convert SaveEnvironmentWithSecrets: %v", err)
	}

	if _, err := svc.GetSecret("dev", "alpha_renamed"); !errors.Is(err, secrets.ErrNotFound) {
		t.Fatalf("expected cleared alpha_renamed to be ErrNotFound, got %v", err)
	}
	if _, err := secStore.Get(wsID, "dev", "beta_new"); !errors.Is(err, secrets.ErrNotFound) {
		t.Fatalf("expected converted beta_new removed from secretStore, got %v", err)
	}

	st, err := svc.GetState()
	if err != nil {
		t.Fatalf("GetState: %v", err)
	}
	if slices.Contains(st.SecretStatus["dev"], "alpha_renamed") {
		t.Fatalf("SecretStatus should not contain cleared alpha_renamed: %v", st.SecretStatus["dev"])
	}
	if !slices.Contains(st.SecretStatus["dev"], "beta") {
		t.Fatalf("SecretStatus should still contain auth profile secret beta: %v", st.SecretStatus["dev"])
	}

	// 6. Duplicate variable names must be rejected without mutating existing secrets.
	if err := svc.SaveEnvironmentWithSecrets(domain.Environment{
		Name: "dev",
		Variables: []domain.Variable{
			{Name: "dup", Secret: true},
			{Name: "dup", Secret: true},
		},
		TLSProfile: domain.TLSProfileRef{Mode: domain.TLSModeSystem},
	}, []app.SecretChange{
		{NewName: "dup", Value: "SHOULD_NOT_WRITE", HasValue: true},
	}); err == nil {
		t.Fatal("expected error for duplicate variable names")
	}
	if _, err := secStore.Get(wsID, "dev", "dup"); !errors.Is(err, secrets.ErrNotFound) {
		t.Fatalf("expected dup not written on validation error, got %v", err)
	}
}

func TestStandardGRPCErrorDetailsRegisteredInProduction(t *testing.T) {
	// app_test intentionally does NOT import google.golang.org/genproto/googleapis/rpc/errdetails;
	// this verifies the production binary registers all standard google.rpc error details.
	types := []string{
		"type.googleapis.com/google.rpc.ErrorInfo",
		"type.googleapis.com/google.rpc.BadRequest",
		"type.googleapis.com/google.rpc.PreconditionFailure",
		"type.googleapis.com/google.rpc.QuotaFailure",
		"type.googleapis.com/google.rpc.RetryInfo",
		"type.googleapis.com/google.rpc.DebugInfo",
		"type.googleapis.com/google.rpc.RequestInfo",
		"type.googleapis.com/google.rpc.ResourceInfo",
		"type.googleapis.com/google.rpc.Help",
		"type.googleapis.com/google.rpc.LocalizedMessage",
		"type.googleapis.com/google.rpc.Status",
	}
	for _, typeURL := range types {
		if _, err := protoregistry.GlobalTypes.FindMessageByURL(typeURL); err != nil {
			t.Errorf("expected %s registered in protoregistry.GlobalTypes: %v", typeURL, err)
		}
	}
}

func TestCollectionAuthProfileOverridesAndCleanup(t *testing.T) {
	var adminLogins atomic.Int32
	loginSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ClientID     string `json:"clientId"`
			ClientSecret string `json:"clientSecret"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case body.ClientID == "default-client" && body.ClientSecret == "DEFAULT_SECRET":
			_, _ = w.Write([]byte(`{"access_token":"tok-default"}`))
		case body.ClientID == "admin-client" && body.ClientSecret == "ADMIN_SECRET":
			n := adminLogins.Add(1)
			_, _ = fmt.Fprintf(w, `{"access_token":"tok-admin-%d"}`, n)
		default:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"bad client credentials"}`))
		}
	}))
	defer loginSrv.Close()

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/swagger.json" {
			if r.Header.Get("Authorization") != "Bearer tok-admin-2" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"openapi":"3.0.3","info":{"title":"Admin","version":"1.0"},"paths":{"/ping":{"get":{"operationId":"pingAdmin","responses":{"200":{"description":"ok"}}}}}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"auth":%q}`, r.Header.Get("Authorization"))
	}))
	defer apiSrv.Close()

	paths := config.Paths{
		ConfigDir: t.TempDir(),
		CacheDir:  t.TempDir(),
		LogDir:    t.TempDir(),
	}
	settings := config.DefaultSettings()
	settings.PollIntervalSeconds = 60

	svc, err := app.NewService(paths, settings, app.WithSecretStore(secrets.NewMemoryStore()))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer svc.Shutdown()

	if _, err := svc.OpenWorkspace(t.TempDir()); err != nil {
		t.Fatalf("OpenWorkspace: %v", err)
	}
	defaultCol, err := svc.CreateCollection("Default API")
	if err != nil {
		t.Fatalf("CreateCollection default: %v", err)
	}
	adminCol, err := svc.CreateCollection("Admin API")
	if err != nil {
		t.Fatalf("CreateCollection admin: %v", err)
	}
	publicCol, err := svc.CreateCollection("Public API")
	if err != nil {
		t.Fatalf("CreateCollection public: %v", err)
	}

	if err := svc.SaveEnvironment(domain.Environment{
		Name: "dev",
		Variables: []domain.Variable{
			{Name: "baseURL", Value: apiSrv.URL},
			{Name: "authURL", Value: loginSrv.URL},
			{Name: "defaultClientId", Value: "default-client"},
			{Name: "defaultClientSecret", Secret: true},
			{Name: "adminClientId", Value: "admin-client"},
			{Name: "adminClientSecret", Secret: true},
		},
		DefaultAuthProfileID: "prof_default",
		AuthProfiles: []domain.AuthProfile{
			{
				ID:   "prof_default",
				Name: "Default Login",
				Mode: domain.AuthModeAutoLogin,
				Login: &domain.AutoLoginConfig{
					Method:   "POST",
					URL:      "{{authURL}}/token",
					BodyMode: domain.BodyModeJSON,
					Body:     `{"clientId":"{{defaultClientId}}","clientSecret":"{{defaultClientSecret}}"}`,
					Extractions: []domain.JSONExtract{
						{Variable: "access_token", JSONPointer: "/access_token", Secret: true},
					},
					TokenVar: "access_token",
				},
			},
			{
				ID:   "prof_admin",
				Name: "Admin Login",
				Mode: domain.AuthModeAutoLogin,
				Login: &domain.AutoLoginConfig{
					Method:   "POST",
					URL:      "{{authURL}}/token",
					BodyMode: domain.BodyModeJSON,
					Body:     `{"clientId":"{{adminClientId}}","clientSecret":"{{adminClientSecret}}"}`,
					Extractions: []domain.JSONExtract{
						{Variable: "access_token", JSONPointer: "/access_token", Secret: true},
					},
					TokenVar: "access_token",
				},
			},
		},
		TLSProfile: domain.TLSProfileRef{Mode: domain.TLSModePlaintext},
	}); err != nil {
		t.Fatalf("SaveEnvironment: %v", err)
	}
	if err := svc.SetSecret("dev", "defaultClientSecret", "DEFAULT_SECRET"); err != nil {
		t.Fatalf("SetSecret default: %v", err)
	}
	if err := svc.SetSecret("dev", "adminClientSecret", "ADMIN_SECRET"); err != nil {
		t.Fatalf("SetSecret admin: %v", err)
	}

	loginTarget, _ := netguard.ParseHTTPTarget(loginSrv.URL)
	apiTarget, _ := netguard.ParseHTTPTarget(apiSrv.URL)
	if err := svc.AddTrustedRecipient("dev", loginTarget.HostPort(), true, "127.0.0.1"); err != nil {
		t.Fatalf("AddTrustedRecipient login: %v", err)
	}
	if err := svc.AddTrustedRecipient("dev", apiTarget.HostPort(), true, "127.0.0.1"); err != nil {
		t.Fatalf("AddTrustedRecipient api: %v", err)
	}

	// Unknown auth profile must be rejected.
	if err := svc.SaveCollectionEnvOverrides(adminCol.ID, "dev", nil, "nonexistent"); err == nil {
		t.Fatal("expected error for unknown auth profile ID")
	}

	// Configure per-collection auth overrides.
	if err := svc.SaveCollectionEnvOverrides(adminCol.ID, "dev", []domain.Variable{
		{Name: "baseURL", Value: apiSrv.URL},
	}, "prof_admin"); err != nil {
		t.Fatalf("SaveCollectionEnvOverrides admin: %v", err)
	}
	if err := svc.SaveCollectionEnvOverrides(publicCol.ID, "dev", nil, "none"); err != nil {
		t.Fatalf("SaveCollectionEnvOverrides public: %v", err)
	}

	// 1. Default collection inherits environment default auto-login profile.
	defResp := svc.SendRequest(t.Context(), domain.ExecutionRequest{
		CollectionID:    defaultCol.ID,
		EnvironmentName: "dev",
		Protocol:        domain.ProtocolHTTP,
		Method:          "GET",
		URL:             "{{baseURL}}/ping",
	})
	if defResp.StatusCode != 200 || !strings.Contains(defResp.RawBody, `"auth":"Bearer tok-default"`) {
		t.Fatalf("expected default collection to use prof_default, got %+v", defResp)
	}

	// 2. Admin collection uses its own auto-login profile with separate token cache.
	adminResp := svc.SendRequest(t.Context(), domain.ExecutionRequest{
		CollectionID:    adminCol.ID,
		EnvironmentName: "dev",
		Protocol:        domain.ProtocolHTTP,
		Method:          "GET",
		URL:             "{{baseURL}}/ping",
	})
	if adminResp.StatusCode != 200 || !strings.Contains(adminResp.RawBody, `"auth":"Bearer tok-admin-1"`) {
		t.Fatalf("expected admin collection to use prof_admin, got %+v", adminResp)
	}

	// 3. Public collection explicitly disables auth ("none") despite env default.
	pubResp := svc.SendRequest(t.Context(), domain.ExecutionRequest{
		CollectionID:    publicCol.ID,
		EnvironmentName: "dev",
		Protocol:        domain.ProtocolHTTP,
		Method:          "GET",
		URL:             "{{baseURL}}/ping",
	})
	if pubResp.StatusCode != 200 || !strings.Contains(pubResp.RawBody, `"auth":""`) {
		t.Fatalf("expected public collection to omit Authorization header, got %+v", pubResp)
	}

	// 4. Explicit request-level auth override still beats collection auth.
	overrideResp := svc.SendRequest(t.Context(), domain.ExecutionRequest{
		CollectionID:    adminCol.ID,
		EnvironmentName: "dev",
		AuthProfileID:   "prof_default",
		Protocol:        domain.ProtocolHTTP,
		Method:          "GET",
		URL:             "{{baseURL}}/ping",
	})
	if overrideResp.StatusCode != 200 || !strings.Contains(overrideResp.RawBody, `"auth":"Bearer tok-default"`) {
		t.Fatalf("expected request auth override to beat collection auth, got %+v", overrideResp)
	}

	// 5. RefreshAuthToken with adminCol.ID and empty profileID refreshes prof_admin (tok-admin-2).
	if prompt, err := svc.RefreshAuthToken(t.Context(), "dev", adminCol.ID, "", false); err != nil || prompt != nil {
		t.Fatalf("RefreshAuthToken admin collection: prompt=%+v err=%v", prompt, err)
	}
	adminResp2 := svc.SendRequest(t.Context(), domain.ExecutionRequest{
		CollectionID:    adminCol.ID,
		EnvironmentName: "dev",
		Protocol:        domain.ProtocolHTTP,
		Method:          "GET",
		URL:             "{{baseURL}}/ping",
	})
	if adminResp2.StatusCode != 200 || !strings.Contains(adminResp2.RawBody, `"auth":"Bearer tok-admin-2"`) {
		t.Fatalf("expected refreshed admin token tok-admin-2, got %+v", adminResp2)
	}

	// 6. OpenAPI URL sync for adminCol uses admin collection's auth profile when source AuthProfileID is empty.
	syncedCol, syncRes, err := svc.AddOpenAPIURLSource(t.Context(), adminCol.ID, "admin-spec", "{{baseURL}}/swagger.json", "", "dev", false, false)
	if err != nil || len(syncRes.AddedOps) != 1 || syncedCol.Operations[0].Name != "pingAdmin" {
		t.Fatalf("expected OpenAPI sync to authenticate with prof_admin, err=%v res=%+v ops=%+v", err, syncRes, syncedCol.Operations)
	}

	// 7. Deleting adminCol cleans up its CollectionAuth while preserving publicCol's entry.
	if err := svc.DeleteCollection(adminCol.ID); err != nil {
		t.Fatalf("DeleteCollection: %v", err)
	}
	st, err := svc.GetState()
	if err != nil {
		t.Fatalf("GetState: %v", err)
	}
	if len(st.Environments) != 1 {
		t.Fatalf("expected 1 env, got %d", len(st.Environments))
	}
	if _, exists := st.Environments[0].CollectionAuth[adminCol.ID]; exists {
		t.Fatalf("expected deleted collection auth cleaned up, got %+v", st.Environments[0].CollectionAuth)
	}
	if got := st.Environments[0].CollectionAuth[publicCol.ID]; got != "none" {
		t.Fatalf("expected publicCol auth override preserved, got %+v", st.Environments[0].CollectionAuth)
	}
}

func TestRenameCollectionManualRequestAndEnvironment(t *testing.T) {
	paths := config.Paths{
		ConfigDir: t.TempDir(),
		CacheDir:  t.TempDir(),
		LogDir:    t.TempDir(),
	}
	settings := config.DefaultSettings()
	settings.PollIntervalSeconds = 60
	settings.LastEnvironmentName = "dev"

	secStore := secrets.NewMemoryStore()
	svc, err := app.NewService(paths, settings, app.WithSecretStore(secStore))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer svc.Shutdown()

	state, err := svc.OpenWorkspace(t.TempDir())
	if err != nil {
		t.Fatalf("OpenWorkspace: %v", err)
	}
	wsID := state.Meta.ID

	// 1. Collection rename updates both collection JSON and WorkspaceMeta, preserving ID and contents.
	col, err := svc.CreateCollection("Orders")
	if err != nil {
		t.Fatalf("CreateCollection: %v", err)
	}
	col, err = svc.SaveManualRequest(col.ID, domain.ManualRequest{
		Name:   "Get Order",
		Method: "POST",
		URL:    "{{baseURL}}/orders",
		Body:   `{"id":1}`,
	})
	if err != nil {
		t.Fatalf("SaveManualRequest: %v", err)
	}
	reqID := col.ManualRequests[0].ID

	if _, err := svc.RenameCollection(col.ID, "   "); err == nil {
		t.Fatal("expected error for blank collection name")
	}
	renamedCol, err := svc.RenameCollection(col.ID, "Billing Orders")
	if err != nil {
		t.Fatalf("RenameCollection: %v", err)
	}
	if renamedCol.ID != col.ID || renamedCol.Name != "Billing Orders" || len(renamedCol.ManualRequests) != 1 {
		t.Fatalf("unexpected renamed collection: %+v", renamedCol)
	}
	sameCol, err := svc.RenameCollection(col.ID, "Billing Orders")
	if err != nil || sameCol.Revision != renamedCol.Revision {
		t.Fatalf("expected same-name RenameCollection no-op without revision bump, got rev=%d want=%d err=%v", sameCol.Revision, renamedCol.Revision, err)
	}
	stAfterCol, err := svc.GetState()
	if err != nil {
		t.Fatalf("GetState after RenameCollection: %v", err)
	}
	if len(stAfterCol.Meta.Collections) != 1 || stAfterCol.Meta.Collections[0].Name != "Billing Orders" {
		t.Fatalf("expected zond.json collection ref updated, got %+v", stAfterCol.Meta.Collections)
	}

	// 2. Manual request rename updates Name only and preserves unsaved draft.
	if err := svc.SaveDraft(domain.Draft{
		Key:          reqID,
		CollectionID: col.ID,
		Dirty:        true,
		Request: domain.ExecutionRequest{
			ManualRequestID: reqID,
			URL:             "{{baseURL}}/orders/unsaved",
		},
	}); err != nil {
		t.Fatalf("SaveDraft: %v", err)
	}
	if _, err := svc.RenameManualRequest(col.ID, reqID, "  "); err == nil {
		t.Fatal("expected error for blank manual request name")
	}
	if _, err := svc.RenameManualRequest(col.ID, "req_missing", "New"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing manual request, got %v", err)
	}
	colAfterReqRename, err := svc.RenameManualRequest(col.ID, reqID, "Create Order")
	if err != nil {
		t.Fatalf("RenameManualRequest: %v", err)
	}
	gotMR := colAfterReqRename.ManualRequests[0]
	if gotMR.ID != reqID || gotMR.Name != "Create Order" || gotMR.Method != "POST" || gotMR.URL != "{{baseURL}}/orders" || gotMR.Body != `{"id":1}` {
		t.Fatalf("unexpected renamed manual request: %+v", gotMR)
	}
	stAfterReq, err := svc.GetState()
	if err != nil {
		t.Fatalf("GetState after RenameManualRequest: %v", err)
	}
	if len(stAfterReq.Drafts) != 1 || stAfterReq.Drafts[0].Key != reqID || stAfterReq.Drafts[0].Request.URL != "{{baseURL}}/orders/unsaved" {
		t.Fatalf("expected unsaved draft preserved across manual request rename, got %+v", stAfterReq.Drafts)
	}

	// 3. Environment rename migrates all secret types, trusted recipients, env proxy, and LastEnvironmentName.
	if err := svc.SaveEnvironment(domain.Environment{
		Name: "dev",
		Variables: []domain.Variable{
			{Name: "baseURL", Value: "https://dev.example"},
			{Name: "api_key", Secret: true},
		},
		CollectionVars: map[string][]domain.Variable{
			col.ID: {{Name: "baseURL", Value: "https://orders.dev.example"}},
		},
		AuthProfiles: []domain.AuthProfile{
			{ID: "p1", Name: "Bearer", Mode: domain.AuthModeBearer, BearerSecret: "bearer_tok"},
		},
		TLSProfile: domain.TLSProfileRef{
			Mode:              domain.TLSModeMTLS,
			KeyPassSecretName: "tls_pass",
		},
		HostTLSOverrides: map[string]domain.TLSProfileRef{
			"alt.example:443": {Mode: domain.TLSModeMTLS, KeyPassSecretName: "host_tls_pass"},
		},
	}); err != nil {
		t.Fatalf("SaveEnvironment dev: %v", err)
	}
	if err := svc.SaveEnvironment(domain.Environment{Name: "prod"}); err != nil {
		t.Fatalf("SaveEnvironment prod: %v", err)
	}
	for k, v := range map[string]string{
		"api_key":       "SECRET_API",
		"bearer_tok":    "SECRET_BEARER",
		"tls_pass":      "SECRET_TLS",
		"host_tls_pass": "SECRET_HOST_TLS",
	} {
		if err := svc.SetSecret("dev", k, v); err != nil {
			t.Fatalf("SetSecret(%s): %v", k, err)
		}
	}
	if err := svc.AddTrustedRecipient("dev", "dev.example:443", false, "198.51.100.10"); err != nil {
		t.Fatalf("AddTrustedRecipient: %v", err)
	}
	if err := svc.SaveProxyConfig(domain.ProxyConfig{}, map[string]domain.ProxyConfig{
		"dev": {URL: "http://proxy.internal:8080"},
	}); err != nil {
		t.Fatalf("SaveProxyConfig: %v", err)
	}

	// Reject empty, invalid, and colliding environment names.
	if _, err := svc.RenameEnvironment("dev", "   "); err == nil {
		t.Fatal("expected error for blank environment name")
	}
	if _, err := svc.RenameEnvironment("dev", "bad name!"); !errors.Is(err, storage.ErrInvalidIdentifier) {
		t.Fatalf("expected ErrInvalidIdentifier for invalid env name, got %v", err)
	}
	if _, err := svc.RenameEnvironment("dev", "prod"); !errors.Is(err, storage.ErrAlreadyExists) {
		t.Fatalf("expected ErrAlreadyExists when renaming over existing env, got %v", err)
	}

	// Rename dev -> development and verify full migration.
	renamedEnv, err := svc.RenameEnvironment("dev", "development")
	if err != nil {
		t.Fatalf("RenameEnvironment dev->development: %v", err)
	}
	if renamedEnv.Name != "development" || len(renamedEnv.CollectionVars[col.ID]) != 1 {
		t.Fatalf("unexpected renamed environment: %+v", renamedEnv)
	}
	for k, want := range map[string]string{
		"api_key":       "SECRET_API",
		"bearer_tok":    "SECRET_BEARER",
		"tls_pass":      "SECRET_TLS",
		"host_tls_pass": "SECRET_HOST_TLS",
	} {
		got, gErr := svc.GetSecret("development", k)
		if gErr != nil || got != want {
			t.Fatalf("GetSecret(development, %s) = %q, %v; want %q", k, got, gErr, want)
		}
		if _, oldErr := secStore.Get(wsID, "dev", k); !errors.Is(oldErr, secrets.ErrNotFound) {
			t.Fatalf("expected old secret (dev, %s) removed, got err=%v", k, oldErr)
		}
	}
	stAfterEnv, err := svc.GetState()
	if err != nil {
		t.Fatalf("GetState after RenameEnvironment: %v", err)
	}
	if len(stAfterEnv.LocalBindings.TrustedRecipients) != 1 || stAfterEnv.LocalBindings.TrustedRecipients[0].Environment != "development" {
		t.Fatalf("expected trusted recipient migrated to development, got %+v", stAfterEnv.LocalBindings.TrustedRecipients)
	}
	if stAfterEnv.LocalBindings.EnvProxies["development"].URL != "http://proxy.internal:8080" || stAfterEnv.LocalBindings.EnvProxies["dev"].URL != "" {
		t.Fatalf("expected env proxy migrated to development, got %+v", stAfterEnv.LocalBindings.EnvProxies)
	}
	if stAfterEnv.Settings.LastEnvironmentName != "development" {
		t.Fatalf("expected LastEnvironmentName updated to development, got %q", stAfterEnv.Settings.LastEnvironmentName)
	}

	// Same-name rename and case-only rename must preserve environment and secrets.
	if _, err := svc.RenameEnvironment("development", "development"); err != nil {
		t.Fatalf("same-name RenameEnvironment: %v", err)
	}
	if got, err := svc.GetSecret("development", "api_key"); err != nil || got != "SECRET_API" {
		t.Fatalf("secret lost after same-name rename: %q, %v", got, err)
	}
	if _, err := svc.RenameEnvironment("development", "DEVELOPMENT"); err != nil {
		t.Fatalf("case-only RenameEnvironment: %v", err)
	}
	if got, err := svc.GetSecret("DEVELOPMENT", "api_key"); err != nil || got != "SECRET_API" {
		t.Fatalf("secret lost after case-only rename: %q, %v", got, err)
	}
}
