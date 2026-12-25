package desktop_test

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"

	"github.com/zond-app/zond/internal/app"
	"github.com/zond-app/zond/internal/config"
	"github.com/zond-app/zond/internal/desktop"
	"github.com/zond-app/zond/internal/domain"
	"github.com/zond-app/zond/internal/secrets"
)

func TestBridgeSyncReturnsTrustPromptWithoutRPCError(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	grpcSrv := grpc.NewServer()
	healthpb.RegisterHealthServer(grpcSrv, health.NewServer())
	reflection.Register(grpcSrv)
	go func() { _ = grpcSrv.Serve(lis) }()
	defer grpcSrv.Stop()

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
	col, err := svc.CreateCollection("Admin")
	if err != nil {
		t.Fatalf("CreateCollection: %v", err)
	}
	if err := svc.SaveEnvironment(domain.Environment{
		Name:                 "dev",
		Variables:            []domain.Variable{{Name: "tok", Secret: true}},
		DefaultAuthProfileID: "p1",
		AuthProfiles: []domain.AuthProfile{
			{
				ID:           "p1",
				Name:         "Bearer",
				Mode:         domain.AuthModeBearer,
				HeaderName:   "Authorization",
				HeaderPrefix: "Bearer ",
				BearerSecret: "tok",
			},
		},
		TLSProfile: domain.TLSProfileRef{Mode: domain.TLSModePlaintext},
	}); err != nil {
		t.Fatalf("SaveEnvironment: %v", err)
	}
	if err := svc.SetSecret("dev", "tok", "secret"); err != nil {
		t.Fatalf("SetSecret: %v", err)
	}

	bridge, err := desktop.NewBridge(svc, &atomic.Bool{})
	if err != nil {
		t.Fatalf("NewBridge: %v", err)
	}

	targetAddr := lis.Addr().String()

	// Bridge must return (SyncResult{TrustPrompt: ...}, nil) so Wails delivers the prompt to the UI.
	res, err := bridge.AddReflectionSource(t.Context(), col.ID, "refl", targetAddr, "", "dev", false)
	if err != nil {
		t.Fatalf("Bridge.AddReflectionSource returned RPC error instead of TrustPrompt: %v", err)
	}
	if res.SourceID == "" || res.TrustPrompt == nil || res.TrustPrompt.HostPort != targetAddr {
		t.Fatalf("unexpected SyncResult from Bridge.AddReflectionSource: %+v", res)
	}

	// SyncSource on the created source must also return TrustPrompt with nil RPC error.
	res2, err := bridge.SyncSource(t.Context(), col.ID, res.SourceID, "dev", false, false)
	if err != nil {
		t.Fatalf("Bridge.SyncSource returned RPC error instead of TrustPrompt: %v", err)
	}
	if res2.TrustPrompt == nil || res2.TrustPrompt.HostPort != targetAddr {
		t.Fatalf("unexpected SyncResult from Bridge.SyncSource: %+v", res2)
	}

	// After trusting the recipient via Bridge, SyncSource succeeds cleanly.
	if err := bridge.AddTrustedRecipient("dev", targetAddr, true, "127.0.0.1"); err != nil {
		t.Fatalf("Bridge.AddTrustedRecipient: %v", err)
	}
	res3, err := bridge.SyncSource(t.Context(), col.ID, res.SourceID, "dev", false, false)
	if err != nil {
		t.Fatalf("Bridge.SyncSource after trust: %v", err)
	}
	if res3.TrustPrompt != nil {
		t.Fatalf("unexpected TrustPrompt after trust: %+v", res3.TrustPrompt)
	}
}

func TestBridgeProtoSourceSetupLifecycleAndNoRawPaths(t *testing.T) {
	tempBase := t.TempDir()
	repoDir := filepath.Join(tempBase, "admin-api")
	v2Dir := filepath.Join(repoDir, "api", "admin-api", "v2")
	vendorDir := filepath.Join(repoDir, "vendor.pb", "protoc-gen-openapiv2", "options")

	for _, d := range []string{filepath.Join(repoDir, ".git"), v2Dir, vendorDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	writeFile := func(p, body string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	writeFile(filepath.Join(vendorDir, "openapiv2.proto"), `syntax = "proto3";
package grpc.gateway.protoc_gen_openapiv2.options;
message Swagger { string title = 1; }
`)
	writeFile(filepath.Join(vendorDir, "annotations.proto"), `syntax = "proto3";
package grpc.gateway.protoc_gen_openapiv2.options;
import "google/protobuf/descriptor.proto";
import "protoc-gen-openapiv2/options/openapiv2.proto";
extend google.protobuf.FileOptions { Swagger openapiv2_swagger = 1042; }
`)
	writeFile(filepath.Join(v2Dir, "common_types.proto"), `syntax = "proto3";
package cloud.k8s.admin.api.v2;
message Addon { string name = 1; }
`)
	writeFile(filepath.Join(v2Dir, "doc.proto"), `syntax = "proto3";
package cloud.k8s.admin.api.v2;
import "protoc-gen-openapiv2/options/annotations.proto";
option (grpc.gateway.protoc_gen_openapiv2.options.openapiv2_swagger) = { title: "Admin" };
`)
	writeFile(filepath.Join(v2Dir, "addon_service.proto"), `syntax = "proto3";
package cloud.k8s.admin.api.v2;
import "admin-api/v2/common_types.proto";
message GetAddonReq { string name = 1; }
message GetAddonResp { Addon addon = 1; }
service AddonService {
  rpc GetAddon(GetAddonReq) returns (GetAddonResp);
}
`)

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
	col, err := svc.CreateCollection("Admin")
	if err != nil {
		t.Fatalf("CreateCollection: %v", err)
	}

	// Add proto directory without roots: initial sync fails and marks source stale.
	_, failedRes, syncErr := svc.AddProtoSource(t.Context(), col.ID, "v2", []string{v2Dir}, nil)
	if syncErr == nil || failedRes.SourceID == "" {
		t.Fatalf("expected initial sync failure without roots, got res=%+v err=%v", failedRes, syncErr)
	}

	bridge, err := desktop.NewBridge(svc, &atomic.Bool{})
	if err != nil {
		t.Fatalf("NewBridge: %v", err)
	}

	// Open setup modal session for the stale source: must auto-discover both api and vendor.pb.
	setup, err := bridge.OpenProtoSourceSetup(col.ID, failedRes.SourceID)
	if err != nil {
		t.Fatalf("OpenProtoSourceSetup: %v", err)
	}
	if setup.SessionID == "" || setup.FileCount != 3 || setup.ProjectLabel != "admin-api" {
		t.Fatalf("unexpected setup state: %+v", setup)
	}
	if len(setup.UnresolvedImports) != 0 {
		t.Fatalf("expected all imports resolved by auto-selected candidates, got %v", setup.UnresolvedImports)
	}
	if len(setup.Roots) != 2 {
		t.Fatalf("expected 2 discovered roots (api, vendor.pb), got %+v", setup.Roots)
	}

	// Security invariant: raw absolute host path must never appear in serialized WebView payload.
	rawJSON, err := json.Marshal(setup)
	if err != nil {
		t.Fatalf("marshal setup: %v", err)
	}
	if strings.Contains(string(rawJSON), tempBase) {
		t.Fatalf("ProtoSetupState leaked raw absolute host path %q in %s", tempBase, string(rawJSON))
	}

	// Unchecking vendor.pb keeps it visible and immediately surfaces the unresolved import.
	var vendorToken string
	for _, r := range setup.Roots {
		if r.DisplayName == "vendor.pb" {
			vendorToken = r.Token
		}
	}
	if vendorToken == "" {
		t.Fatalf("vendor.pb root not found in %+v", setup.Roots)
	}
	afterUncheck, err := bridge.ToggleProtoSetupImportRoot(setup.SessionID, vendorToken, false)
	if err != nil {
		t.Fatalf("ToggleProtoSetupImportRoot(false): %v", err)
	}
	if len(afterUncheck.Roots) != 2 {
		t.Fatalf("expected unchecked vendor.pb to remain in list, got %+v", afterUncheck.Roots)
	}
	if len(afterUncheck.UnresolvedImports) != 1 || afterUncheck.UnresolvedImports[0] != "protoc-gen-openapiv2/options/annotations.proto" {
		t.Fatalf("expected annotations.proto unresolved after unchecking vendor.pb, got %v", afterUncheck.UnresolvedImports)
	}

	// Re-checking vendor.pb clears unresolved imports again.
	afterRecheck, err := bridge.ToggleProtoSetupImportRoot(setup.SessionID, vendorToken, true)
	if err != nil {
		t.Fatalf("ToggleProtoSetupImportRoot(true): %v", err)
	}
	if len(afterRecheck.UnresolvedImports) != 0 {
		t.Fatalf("expected zero unresolved imports after re-checking vendor.pb, got %v", afterRecheck.UnresolvedImports)
	}

	// Committing updates the source, compiles cleanly, and cleans up the ephemeral session.
	commitRes, err := bridge.CommitProtoSourceSetup(t.Context(), setup.SessionID, "Admin API v2")
	if err != nil {
		t.Fatalf("CommitProtoSourceSetup: %v", err)
	}
	if !commitRes.Changed || len(commitRes.AddedOps) != 1 {
		t.Fatalf("expected 1 added op after commit, got %+v", commitRes)
	}

	state, err := bridge.GetState()
	if err != nil {
		t.Fatalf("GetState: %v", err)
	}
	if len(state.Collections) != 1 || len(state.Collections[0].Sources) != 1 {
		t.Fatalf("unexpected collections/sources after commit: %+v", state.Collections)
	}
	src := state.Collections[0].Sources[0]
	if src.Stale || src.Name != "Admin API v2" || len(src.ImportRoots) != 2 {
		t.Fatalf("expected clean updated source with 2 roots, got %+v", src)
	}

	// Session must be discarded after successful commit.
	if _, err := bridge.ToggleProtoSetupImportRoot(setup.SessionID, vendorToken, false); err == nil {
		t.Fatal("expected error for expired session after commit")
	}
}

func TestBridgeRevealSecretAndSaveEnvironmentWithSecrets(t *testing.T) {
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
	bridge, err := desktop.NewBridge(svc, &atomic.Bool{})
	if err != nil {
		t.Fatalf("NewBridge: %v", err)
	}

	const secretVal = "SUPER_SECRET_TOKEN_VALUE"
	if err := bridge.SaveEnvironmentWithSecrets(domain.Environment{
		Name: "dev",
		Variables: []domain.Variable{
			{Name: "api_key", Secret: true},
		},
		TLSProfile: domain.TLSProfileRef{Mode: domain.TLSModeSystem},
	}, []app.SecretChange{
		{NewName: "api_key", Value: secretVal, HasValue: true},
	}); err != nil {
		t.Fatalf("SaveEnvironmentWithSecrets: %v", err)
	}

	// GetState must never include secret values in the serialized payload.
	st, err := bridge.GetState()
	if err != nil {
		t.Fatalf("GetState: %v", err)
	}
	rawState, err := json.Marshal(st)
	if err != nil {
		t.Fatalf("marshal state: %v", err)
	}
	if strings.Contains(string(rawState), secretVal) {
		t.Fatalf("GetState leaked secret value in payload: %s", string(rawState))
	}

	// Explicit RevealSecret returns the secret value.
	got, err := bridge.RevealSecret("dev", "api_key")
	if err != nil || got != secretVal {
		t.Fatalf("RevealSecret(api_key) = %q, %v; want %q", got, err, secretVal)
	}

	// Renaming the secret preserves its value under the new name.
	if err := bridge.SaveEnvironmentWithSecrets(domain.Environment{
		Name: "dev",
		Variables: []domain.Variable{
			{Name: "service_api_key", Secret: true},
		},
		TLSProfile: domain.TLSProfileRef{Mode: domain.TLSModeSystem},
	}, []app.SecretChange{
		{OldName: "api_key", NewName: "service_api_key"},
	}); err != nil {
		t.Fatalf("SaveEnvironmentWithSecrets rename: %v", err)
	}

	gotRenamed, err := bridge.RevealSecret("dev", "service_api_key")
	if err != nil || gotRenamed != secretVal {
		t.Fatalf("RevealSecret(service_api_key) = %q, %v; want %q", gotRenamed, err, secretVal)
	}
	if _, err := bridge.RevealSecret("dev", "api_key"); err == nil {
		t.Fatal("expected error revealing old renamed secret name api_key")
	}
}

func TestBridgeGenerateOperationBody(t *testing.T) {
	tempDir := t.TempDir()
	protoPath := filepath.Join(tempDir, "svc.proto")
	protoSrc := `syntax = "proto3";
package demo.v1;
message CreateReq {
  string name = 1;
  string legacy_code = 2 [deprecated = true];
}
message CreateResp {}
service DemoService {
  rpc Create(CreateReq) returns (CreateResp);
}
`
	if err := os.WriteFile(protoPath, []byte(protoSrc), 0o600); err != nil {
		t.Fatalf("write proto: %v", err)
	}

	oaPath := filepath.Join(tempDir, "openapi.json")
	oaSrc := `{
  "openapi": "3.0.3",
  "info": {"title": "Demo", "version": "1.0.0"},
  "paths": {
    "/items": {
      "post": {
        "operationId": "createItem",
        "requestBody": {
          "content": {
            "application/json": {
              "schema": {
                "type": "object",
                "properties": {
                  "title": {"type": "string"},
                  "oldTitle": {"type": "string", "deprecated": true}
                }
              }
            }
          }
        },
        "responses": {"200": {"description": "ok"}}
      }
    }
  }
}`
	if err := os.WriteFile(oaPath, []byte(oaSrc), 0o600); err != nil {
		t.Fatalf("write openapi: %v", err)
	}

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
	col, err := svc.CreateCollection("Demo")
	if err != nil {
		t.Fatalf("CreateCollection: %v", err)
	}
	col, _, err = svc.AddProtoSource(t.Context(), col.ID, "proto", []string{protoPath}, []string{tempDir})
	if err != nil {
		t.Fatalf("AddProtoSource: %v", err)
	}
	col, _, err = svc.AddOpenAPIFileSource(t.Context(), col.ID, "openapi", oaPath)
	if err != nil {
		t.Fatalf("AddOpenAPIFileSource: %v", err)
	}

	bridge, err := desktop.NewBridge(svc, &atomic.Bool{})
	if err != nil {
		t.Fatalf("NewBridge: %v", err)
	}

	var grpcKey, httpKey string
	for _, op := range col.Operations {
		switch op.Protocol {
		case domain.ProtocolGRPC:
			grpcKey = op.Key
		case domain.ProtocolHTTP:
			httpKey = op.Key
		}
	}
	if grpcKey == "" || httpKey == "" {
		t.Fatalf("expected both gRPC and HTTP ops, got %+v", col.Operations)
	}

	// gRPC: exclude deprecated by default, include when requested.
	grpcNoDep, err := bridge.GenerateOperationBody(col.ID, grpcKey, false)
	if err != nil {
		t.Fatalf("GenerateOperationBody(grpc, false): %v", err)
	}
	if strings.Contains(grpcNoDep, "legacyCode") || !strings.Contains(grpcNoDep, `"name"`) {
		t.Errorf("unexpected grpc body without deprecated: %s", grpcNoDep)
	}
	grpcWithDep, err := bridge.GenerateOperationBody(col.ID, grpcKey, true)
	if err != nil {
		t.Fatalf("GenerateOperationBody(grpc, true): %v", err)
	}
	if !strings.Contains(grpcWithDep, `"legacyCode"`) || !strings.Contains(grpcWithDep, `"name"`) {
		t.Errorf("unexpected grpc body with deprecated: %s", grpcWithDep)
	}

	// OpenAPI: exclude deprecated by default, include when requested.
	httpNoDep, err := bridge.GenerateOperationBody(col.ID, httpKey, false)
	if err != nil {
		t.Fatalf("GenerateOperationBody(http, false): %v", err)
	}
	if strings.Contains(httpNoDep, "oldTitle") || !strings.Contains(httpNoDep, `"title"`) {
		t.Errorf("unexpected http body without deprecated: %s", httpNoDep)
	}
	httpWithDep, err := bridge.GenerateOperationBody(col.ID, httpKey, true)
	if err != nil {
		t.Fatalf("GenerateOperationBody(http, true): %v", err)
	}
	if !strings.Contains(httpWithDep, `"oldTitle"`) || !strings.Contains(httpWithDep, `"title"`) {
		t.Errorf("unexpected http body with deprecated: %s", httpWithDep)
	}
}

func TestBridgeSetThemePersistsAndValidates(t *testing.T) {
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

	bridge, err := desktop.NewBridge(svc, &atomic.Bool{})
	if err != nil {
		t.Fatalf("NewBridge: %v", err)
	}

	st, err := bridge.GetState()
	if err != nil {
		t.Fatalf("GetState: %v", err)
	}
	if st.Settings.Theme != config.ThemeSystem {
		t.Fatalf("initial Settings.Theme = %q, want %q", st.Settings.Theme, config.ThemeSystem)
	}

	for _, want := range []string{config.ThemeDark, config.ThemeLight, config.ThemeSystem} {
		if err := bridge.SetTheme(want); err != nil {
			t.Fatalf("SetTheme(%q): %v", want, err)
		}
		gotState, err := bridge.GetState()
		if err != nil {
			t.Fatalf("GetState after SetTheme(%q): %v", want, err)
		}
		if gotState.Settings.Theme != want {
			t.Fatalf("GetState().Settings.Theme = %q, want %q", gotState.Settings.Theme, want)
		}
		persisted, err := config.LoadSettings(paths.ConfigDir)
		if err != nil {
			t.Fatalf("LoadSettings after SetTheme(%q): %v", want, err)
		}
		if persisted.Theme != want {
			t.Fatalf("persisted Theme = %q, want %q", persisted.Theme, want)
		}
	}

	if err := bridge.SetTheme("dark"); err != nil {
		t.Fatalf("SetTheme(dark): %v", err)
	}
	if err := bridge.SetTheme("neon"); err == nil {
		t.Fatal("expected error for unsupported theme value")
	}
	afterInvalid, err := bridge.GetState()
	if err != nil {
		t.Fatalf("GetState after invalid SetTheme: %v", err)
	}
	if afterInvalid.Settings.Theme != config.ThemeDark {
		t.Fatalf("theme changed on invalid SetTheme: got %q, want %q", afterInvalid.Settings.Theme, config.ThemeDark)
	}
}

func TestBridgeSetLanguagePersistsAndValidates(t *testing.T) {
	paths := config.Paths{
		ConfigDir: t.TempDir(),
		CacheDir:  t.TempDir(),
		LogDir:    t.TempDir(),
	}
	settings := config.DefaultSettings()
	settings.PollIntervalSeconds = 60

	// Unsupported OS locale must fall back to English by default.
	svc, err := app.NewService(
		paths,
		settings,
		app.WithSecretStore(secrets.NewMemoryStore()),
		app.WithSystemLanguage("de_DE.UTF-8"),
	)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer svc.Shutdown()

	bridge, err := desktop.NewBridge(svc, &atomic.Bool{})
	if err != nil {
		t.Fatalf("NewBridge: %v", err)
	}

	st, err := bridge.GetState()
	if err != nil {
		t.Fatalf("GetState: %v", err)
	}
	if st.Settings.Language != config.LanguageSystem {
		t.Fatalf("initial Settings.Language = %q, want %q", st.Settings.Language, config.LanguageSystem)
	}
	if st.SystemLanguage != config.LanguageEn {
		t.Fatalf("initial SystemLanguage = %q, want %q", st.SystemLanguage, config.LanguageEn)
	}
	if got := svc.ResolvedLanguage(); got != config.LanguageEn {
		t.Fatalf("initial ResolvedLanguage() = %q, want %q", got, config.LanguageEn)
	}

	// Desktop errors reflect active language (English by default when system falls back to English).
	if err := bridge.OpenActiveWorkspaceDir(); err == nil || !strings.Contains(err.Error(), "no workspace") {
		t.Fatalf("expected English no-workspace error, got %v", err)
	}

	for _, want := range []string{config.LanguageRu, config.LanguageEn, config.LanguageSystem} {
		if err := bridge.SetLanguage(want); err != nil {
			t.Fatalf("SetLanguage(%q): %v", want, err)
		}
		gotState, err := bridge.GetState()
		if err != nil {
			t.Fatalf("GetState after SetLanguage(%q): %v", want, err)
		}
		if gotState.Settings.Language != want {
			t.Fatalf("GetState().Settings.Language = %q, want %q", gotState.Settings.Language, want)
		}
		persisted, err := config.LoadSettings(paths.ConfigDir)
		if err != nil {
			t.Fatalf("LoadSettings after SetLanguage(%q): %v", want, err)
		}
		if persisted.Language != want {
			t.Fatalf("persisted Language = %q, want %q", persisted.Language, want)
		}
	}

	if err := bridge.SetLanguage(config.LanguageRu); err != nil {
		t.Fatalf("SetLanguage(ru): %v", err)
	}
	if err := bridge.OpenActiveWorkspaceDir(); err == nil || !strings.Contains(err.Error(), "workspace не открыт") {
		t.Fatalf("expected Russian no-workspace error, got %v", err)
	}
	if err := bridge.SetLanguage("fr"); err == nil {
		t.Fatal("expected error for unsupported language value")
	}
	afterInvalid, err := bridge.GetState()
	if err != nil {
		t.Fatalf("GetState after invalid SetLanguage: %v", err)
	}
	if afterInvalid.Settings.Language != config.LanguageRu {
		t.Fatalf("language changed on invalid SetLanguage: got %q, want %q", afterInvalid.Settings.Language, config.LanguageRu)
	}
}

func TestBridgeGetBuildInfo(t *testing.T) {
	paths := config.Paths{
		ConfigDir:     t.TempDir(),
		CacheDir:      t.TempDir(),
		LogDir:        t.TempDir(),
		WorkspacesDir: t.TempDir(),
	}
	svc, err := app.NewService(paths, config.DefaultSettings(), app.WithSecretStore(secrets.NewMemoryStore()))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer svc.Shutdown()

	bridge, err := desktop.NewBridge(svc, &atomic.Bool{})
	if err != nil {
		t.Fatalf("NewBridge: %v", err)
	}

	info := bridge.GetBuildInfo()
	if info.Version == "" {
		t.Fatalf("GetBuildInfo().Version must not be empty: %+v", info)
	}
}

func TestBridgeRenameCollectionManualRequestAndEnvironment(t *testing.T) {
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
	bridge, err := desktop.NewBridge(svc, &atomic.Bool{})
	if err != nil {
		t.Fatalf("NewBridge: %v", err)
	}

	col, err := bridge.CreateCollection("Old Col")
	if err != nil {
		t.Fatalf("CreateCollection: %v", err)
	}
	col, err = bridge.SaveManualRequest(col.ID, domain.ManualRequest{
		Name:   "Old Req",
		Method: "GET",
		URL:    "https://example.test/ping",
	})
	if err != nil {
		t.Fatalf("SaveManualRequest: %v", err)
	}
	reqID := col.ManualRequests[0].ID

	if err := bridge.SaveEnvironmentWithSecrets(domain.Environment{
		Name:      "dev",
		Variables: []domain.Variable{{Name: "tok", Secret: true}},
	}, []app.SecretChange{{NewName: "tok", Value: "BRIDGE_SECRET", HasValue: true}}); err != nil {
		t.Fatalf("SaveEnvironmentWithSecrets: %v", err)
	}

	renamedCol, err := bridge.RenameCollection(col.ID, "New Col")
	if err != nil || renamedCol.Name != "New Col" {
		t.Fatalf("RenameCollection: col=%+v err=%v", renamedCol, err)
	}
	colAfterReq, err := bridge.RenameManualRequest(col.ID, reqID, "New Req")
	if err != nil || colAfterReq.ManualRequests[0].Name != "New Req" {
		t.Fatalf("RenameManualRequest: col=%+v err=%v", colAfterReq, err)
	}
	renamedEnv, err := bridge.RenameEnvironment("dev", "qa")
	if err != nil || renamedEnv.Name != "qa" {
		t.Fatalf("RenameEnvironment: env=%+v err=%v", renamedEnv, err)
	}

	st, err := bridge.GetState()
	if err != nil {
		t.Fatalf("GetState: %v", err)
	}
	if len(st.Collections) != 1 || st.Collections[0].Name != "New Col" || st.Collections[0].ManualRequests[0].Name != "New Req" {
		t.Fatalf("unexpected collections in state: %+v", st.Collections)
	}
	if len(st.Environments) != 1 || st.Environments[0].Name != "qa" {
		t.Fatalf("unexpected environments in state: %+v", st.Environments)
	}
	rawState, err := json.Marshal(st)
	if err != nil {
		t.Fatalf("marshal state: %v", err)
	}
	if strings.Contains(string(rawState), "BRIDGE_SECRET") {
		t.Fatalf("GetState leaked secret value: %s", string(rawState))
	}
	if got, err := bridge.RevealSecret("qa", "tok"); err != nil || got != "BRIDGE_SECRET" {
		t.Fatalf("RevealSecret(qa, tok) = %q, %v; want BRIDGE_SECRET", got, err)
	}
}
