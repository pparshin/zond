package importer_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zond-app/zond/internal/importer"
)

func writeProtoFile(t *testing.T, absPath, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(absPath), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(absPath), err)
	}
	if err := os.WriteFile(absPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", absPath, err)
	}
}

// buildAdminAPILayout creates a temporary repo mirroring admin-api's proto structure:
// .git, go.mod, api/admin-api/v2/*.proto, api/admin-api/v3/*.proto, and vendor.pb/protoc-gen-openapiv2/options/*.proto.
func buildAdminAPILayout(t *testing.T) (repoDir, v2Dir, v3Dir, apiDir, vendorDir string) {
	t.Helper()
	repoDir = filepath.Join(t.TempDir(), "admin-api")
	apiDir = filepath.Join(repoDir, "api")
	v2Dir = filepath.Join(apiDir, "admin-api", "v2")
	v3Dir = filepath.Join(apiDir, "admin-api", "v3")
	vendorDir = filepath.Join(repoDir, "vendor.pb")

	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o700); err != nil {
		t.Fatalf("mkdir .git: %v", err)
	}
	writeProtoFile(t, filepath.Join(repoDir, "go.mod"), "module example.com/admin-api\n\ngo 1.25\n")

	writeProtoFile(t, filepath.Join(vendorDir, "protoc-gen-openapiv2", "options", "openapiv2.proto"), `syntax = "proto3";
package grpc.gateway.protoc_gen_openapiv2.options;
import "google/protobuf/struct.proto";
message Swagger { string title = 1; }
`)
	writeProtoFile(t, filepath.Join(vendorDir, "protoc-gen-openapiv2", "options", "annotations.proto"), `syntax = "proto3";
package grpc.gateway.protoc_gen_openapiv2.options;
import "google/protobuf/descriptor.proto";
import "protoc-gen-openapiv2/options/openapiv2.proto";
extend google.protobuf.FileOptions {
  Swagger openapiv2_swagger = 1042;
}
`)

	writeProtoFile(t, filepath.Join(v2Dir, "common_types.proto"), `syntax = "proto3";
package cloud.k8s.admin.api.v2;
message Addon { string name = 1; }
`)
	writeProtoFile(t, filepath.Join(v2Dir, "doc.proto"), `syntax = "proto3";
package cloud.k8s.admin.api.v2;
import "protoc-gen-openapiv2/options/annotations.proto";
option (grpc.gateway.protoc_gen_openapiv2.options.openapiv2_swagger) = { title: "Admin API" };
`)
	writeProtoFile(t, filepath.Join(v2Dir, "addon_service.proto"), `syntax = "proto3";
package cloud.k8s.admin.api.v2;
import "admin-api/v2/common_types.proto";
import "google/api/annotations.proto";
import "google/protobuf/timestamp.proto";

message GetAddonRequest { string name = 1; }
message GetAddonResponse { Addon addon = 1; google.protobuf.Timestamp updated_at = 2; }

service AddonManagementService {
  rpc GetAddon(GetAddonRequest) returns (GetAddonResponse) {
    option (google.api.http) = { get: "/v2/addons/{name}" };
  }
}
`)

	writeProtoFile(t, filepath.Join(v3Dir, "os.proto"), `syntax = "proto3";
package cloud.k8s.admin.api.v3;
message OS { string name = 1; }
`)
	writeProtoFile(t, filepath.Join(v3Dir, "os_service.proto"), `syntax = "proto3";
package cloud.k8s.admin.api.v3;
import "admin-api/v3/os.proto";
import "google/protobuf/empty.proto";

message GetOSRequest { string name = 1; }

service OSService {
  rpc Get(GetOSRequest) returns (OS);
  rpc Ping(google.protobuf.Empty) returns (google.protobuf.Empty);
}
`)

	return repoDir, v2Dir, v3Dir, apiDir, vendorDir
}

func TestImportProtoFiles_SubdirectoryWithinImportRoot(t *testing.T) {
	_, v2Dir, v3Dir, apiDir, vendorDir := buildAdminAPILayout(t)

	// Selecting subdirectory api/admin-api/v2 with roots [api, vendor.pb] must compile cleanly
	// without duplicate symbol errors.
	snap, err := importer.ImportProtoFiles(t.Context(), "src_v2", []string{v2Dir}, []string{apiDir, vendorDir})
	if err != nil {
		t.Fatalf("ImportProtoFiles(v2Dir, [apiDir, vendorDir]): %v", err)
	}
	if len(snap.Operations) != 1 || snap.Operations[0].Name != "GetAddon" {
		t.Fatalf("expected 1 GetAddon op, got %+v", snap.Operations)
	}

	// Selecting both v2Dir and v3Dir under apiDir must also compile cleanly.
	snapBoth, err := importer.ImportProtoFiles(t.Context(), "src_both", []string{v2Dir, v3Dir}, []string{apiDir, vendorDir})
	if err != nil {
		t.Fatalf("ImportProtoFiles([v2Dir, v3Dir], [apiDir, vendorDir]): %v", err)
	}
	if len(snapBoth.Operations) != 3 {
		t.Fatalf("expected 3 unary ops across v2+v3, got %d", len(snapBoth.Operations))
	}

	// Selecting apiDir itself with only [vendorDir] must also compile cleanly.
	snapAPI, err := importer.ImportProtoFiles(t.Context(), "src_api", []string{apiDir}, []string{vendorDir})
	if err != nil {
		t.Fatalf("ImportProtoFiles([apiDir], [vendorDir]): %v", err)
	}
	if len(snapAPI.Operations) != 3 {
		t.Fatalf("expected 3 unary ops from apiDir, got %d", len(snapAPI.Operations))
	}
}

func TestDiscoverProtoImportRoots_AdminAPILayout(t *testing.T) {
	repoDir, v2Dir, v3Dir, apiDir, vendorDir := buildAdminAPILayout(t)

	// 1. Selecting v2Dir with no active roots discovers both api and vendor.pb (including transitive openapiv2.proto).
	disc, err := importer.DiscoverProtoImportRoots([]string{v2Dir}, nil)
	if err != nil {
		t.Fatalf("DiscoverProtoImportRoots(v2Dir): %v", err)
	}
	if disc.ProjectLabel != "admin-api" {
		t.Fatalf("expected ProjectLabel=admin-api, got %q", disc.ProjectLabel)
	}
	if disc.FileCount != 3 {
		t.Fatalf("expected FileCount=3, got %d", disc.FileCount)
	}
	if len(disc.StillUnresolved) != 0 {
		t.Fatalf("expected all imports resolved by candidates, got still unresolved: %v", disc.StillUnresolved)
	}
	if len(disc.Candidates) != 2 {
		t.Fatalf("expected 2 candidates (api, vendor.pb), got %+v", disc.Candidates)
	}
	if disc.Candidates[0].DisplayPath != "api" || disc.Candidates[1].DisplayPath != "vendor.pb" {
		t.Fatalf("unexpected candidate order/labels: %+v", disc.Candidates)
	}
	if !slices.Contains(disc.Candidates[1].ResolvedImports, "protoc-gen-openapiv2/options/openapiv2.proto") {
		t.Fatalf("expected transitive openapiv2.proto resolved by vendor.pb, got %v", disc.Candidates[1].ResolvedImports)
	}
	for _, c := range disc.Candidates {
		if strings.Contains(c.DisplayPath, repoDir) || filepath.IsAbs(c.DisplayPath) {
			t.Fatalf("DisplayPath leaked raw host path: %q", c.DisplayPath)
		}
	}

	// 2. Selecting apiDir with no active roots discovers only vendor.pb.
	discAPI, err := importer.DiscoverProtoImportRoots([]string{apiDir}, nil)
	if err != nil {
		t.Fatalf("DiscoverProtoImportRoots(apiDir): %v", err)
	}
	if len(discAPI.Candidates) != 1 || discAPI.Candidates[0].DisplayPath != "vendor.pb" {
		t.Fatalf("expected only vendor.pb candidate for apiDir, got %+v", discAPI.Candidates)
	}

	// 3. Selecting v3Dir (which does not import openapiv2) discovers only api (not vendor.pb).
	discV3, err := importer.DiscoverProtoImportRoots([]string{v3Dir}, nil)
	if err != nil {
		t.Fatalf("DiscoverProtoImportRoots(v3Dir): %v", err)
	}
	if len(discV3.Candidates) != 1 || discV3.Candidates[0].DisplayPath != "api" {
		t.Fatalf("expected only api candidate for v3Dir, got %+v", discV3.Candidates)
	}

	// 4. Passing apiDir as active root leaves only vendor.pb as candidate and reports openapiv2 as unresolved.
	discPartial, err := importer.DiscoverProtoImportRoots([]string{v2Dir}, []string{apiDir})
	if err != nil {
		t.Fatalf("DiscoverProtoImportRoots(v2Dir, [apiDir]): %v", err)
	}
	if len(discPartial.UnresolvedImports) != 1 || discPartial.UnresolvedImports[0] != "protoc-gen-openapiv2/options/annotations.proto" {
		t.Fatalf("expected annotations.proto unresolved without vendor.pb, got %v", discPartial.UnresolvedImports)
	}
	if len(discPartial.Candidates) != 1 || discPartial.Candidates[0].DisplayPath != "vendor.pb" {
		t.Fatalf("expected vendor.pb candidate, got %+v", discPartial.Candidates)
	}

	// 5. Passing both apiDir and vendorDir leaves zero unresolved imports and zero new candidates.
	discFull, err := importer.DiscoverProtoImportRoots([]string{v2Dir}, []string{apiDir, vendorDir})
	if err != nil {
		t.Fatalf("DiscoverProtoImportRoots(v2Dir, [apiDir, vendorDir]): %v", err)
	}
	if len(discFull.UnresolvedImports) != 0 || len(discFull.Candidates) != 0 {
		t.Fatalf("expected zero unresolved/candidates, got unresolved=%v candidates=%+v", discFull.UnresolvedImports, discFull.Candidates)
	}
}

func TestDiscoverProtoImportRoots_BufConfigAndExternalUnresolved(t *testing.T) {
	repoDir := filepath.Join(t.TempDir(), "buf-proj")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o700); err != nil {
		t.Fatalf("mkdir .git: %v", err)
	}
	writeProtoFile(t, filepath.Join(repoDir, "buf.yaml"), `version: v2
modules:
  - path: custom_defs
  - path: services
`)
	writeProtoFile(t, filepath.Join(repoDir, "custom_defs", "shared", "v1", "types.proto"), `syntax = "proto3";
package shared.v1;
message ID { string value = 1; }
`)
	svcFile := filepath.Join(repoDir, "services", "billing", "v1", "billing.proto")
	writeProtoFile(t, svcFile, `syntax = "proto3";
package billing.v1;
// import "commented/ignored.proto";
/* import "block_comment/ignored.proto"; */
import public "shared/v1/types.proto";
import weak "missing/external/v1/ext.proto";

message Note {
  string text = 1; // import "inside_block/ignored.proto";
}
`)

	disc, err := importer.DiscoverProtoImportRoots([]string{svcFile}, nil)
	if err != nil {
		t.Fatalf("DiscoverProtoImportRoots: %v", err)
	}
	if len(disc.Candidates) != 1 || disc.Candidates[0].DisplayPath != "custom_defs" {
		t.Fatalf("expected custom_defs discovered from buf.yaml, got %+v", disc.Candidates)
	}
	if !strings.Contains(disc.Candidates[0].Reason, "buf.yaml") {
		t.Fatalf("expected buf.yaml reason, got %q", disc.Candidates[0].Reason)
	}
	if len(disc.StillUnresolved) != 1 || disc.StillUnresolved[0] != "missing/external/v1/ext.proto" {
		t.Fatalf("expected only missing/external/v1/ext.proto unresolved (comments ignored), got %v", disc.StillUnresolved)
	}
}

func TestDiscoverProtoImportRoots_SymlinkEscapeBlocked(t *testing.T) {
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "escaped.proto")
	writeProtoFile(t, outsideFile, `syntax = "proto3"; package secret; message S {}`)

	repoDir := filepath.Join(t.TempDir(), "sym-proj")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o700); err != nil {
		t.Fatalf("mkdir .git: %v", err)
	}
	vendorDir := filepath.Join(repoDir, "vendor.pb")
	if err := os.MkdirAll(vendorDir, 0o700); err != nil {
		t.Fatalf("mkdir vendor.pb: %v", err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(vendorDir, "escaped.proto")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	svcFile := filepath.Join(repoDir, "api", "svc.proto")
	writeProtoFile(t, svcFile, `syntax = "proto3";
package svc;
import "escaped.proto";
message M {}
`)

	disc, err := importer.DiscoverProtoImportRoots([]string{svcFile}, nil)
	if err != nil {
		t.Fatalf("DiscoverProtoImportRoots: %v", err)
	}
	if len(disc.Candidates) != 0 {
		t.Fatalf("expected symlink escape candidate to be blocked, got %+v", disc.Candidates)
	}
	if len(disc.StillUnresolved) != 1 || disc.StillUnresolved[0] != "escaped.proto" {
		t.Fatalf("expected escaped.proto to remain unresolved, got %v", disc.StillUnresolved)
	}
}
