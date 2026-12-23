package transfer

import (
	"encoding/base64"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/zond-app/zond/internal/domain"
	"github.com/zond-app/zond/internal/secrets"
	"github.com/zond-app/zond/internal/storage"
)

func TestExportAndImportCleanWorkspace(t *testing.T) {
	// Build a descriptor set with SourceCodeInfo comments to verify stripping on export.
	fds := &descriptorpb.FileDescriptorSet{
		File: []*descriptorpb.FileDescriptorProto{
			{
				Name:    new("/abs/path/orders.proto"),
				Package: new("orders.v1"),
				SourceCodeInfo: &descriptorpb.SourceCodeInfo{
					Location: []*descriptorpb.SourceCodeInfo_Location{
						{LeadingComments: new("INTERNAL_COMMENT_MUST_BE_STRIPPED")},
					},
				},
			},
		},
	}
	fdsRaw, err := proto.Marshal(fds)
	if err != nil {
		t.Fatalf("marshal fds: %v", err)
	}

	col := domain.Collection{
		ID:   "col_orders",
		Name: "Orders API",
		Variables: []domain.Variable{
			{Name: "colSecret", Value: "COL_SECRET_LEAK", Secret: true},
		},
		Sources: []domain.Source{
			{
				ID:    "src_proto",
				Kind:  domain.SourceKindProto,
				Name:  "orders.proto",
				Files: []string{"bind:file_abs_123"},
			},
		},
		Operations: []domain.Operation{
			{Key: "src_proto:/orders.v1.OrderService/GetOrder", SourceID: "src_proto", Protocol: domain.ProtocolGRPC, Name: "GetOrder"},
		},
		Variants: []domain.Variant{
			{
				ID:              "var_1",
				OperationKey:    "src_proto:/orders.v1.OrderService/GetOrder",
				Name:            "existing order",
				BinaryBindingID: "bind:file_bin_1",
				Variables:       []domain.Variable{{Name: "vSec", Value: "VAR_SECRET_LEAK", Secret: true}},
			},
		},
		DescriptorSetB64: base64.StdEncoding.EncodeToString(fdsRaw),
	}

	envs := []domain.Environment{
		{
			Name: "dev",
			Variables: []domain.Variable{
				{Name: "baseURL", Value: "https://dev.api"},
				{Name: "password", Value: "ENV_SECRET_LEAK", Secret: true},
			},
			AuthProfiles: []domain.AuthProfile{
				{ID: "p1", Name: "Bearer", Mode: domain.AuthModeBearer, BearerSecret: "api_token"},
			},
			TLSProfile: domain.TLSProfileRef{
				Mode:             domain.TLSModeInsecure, // must reset to system on export (§7)
				CABindingID:      "bind:ca_1",
				ClientCertBindID: "bind:cert_1",
			},
		},
	}

	bundle, err := BuildExportBundle(col, envs)
	if err != nil {
		t.Fatalf("BuildExportBundle: %v", err)
	}
	rawJSON, err := MarshalExportJSON(bundle)
	if err != nil {
		t.Fatalf("MarshalExportJSON: %v", err)
	}
	text := string(rawJSON)

	// Verify NO secrets, NO local bindings, NO comments, NO insecure TLS mode in export!
	for _, forbidden := range []string{
		"COL_SECRET_LEAK", "VAR_SECRET_LEAK", "ENV_SECRET_LEAK",
		"bind:file_abs_123", "bind:file_bin_1", "bind:ca_1", "bind:cert_1",
		"insecure",
	} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("exported JSON must not contain %q", forbidden)
		}
	}

	// Verify stripped FileDescriptorSet has no SourceCodeInfo comments or leading slash.
	decRaw, _ := base64.StdEncoding.DecodeString(bundle.Collection.DescriptorSetB64)
	var decFDS descriptorpb.FileDescriptorSet
	if err := proto.Unmarshal(decRaw, &decFDS); err != nil {
		t.Fatalf("unmarshal exported fds: %v", err)
	}
	if decFDS.File[0].SourceCodeInfo != nil {
		t.Fatal("SourceCodeInfo comments were not stripped on export")
	}
	if strings.HasPrefix(decFDS.File[0].GetName(), "/") {
		t.Fatalf("leading slash not stripped from descriptor name: %q", decFDS.File[0].GetName())
	}

	// Import into a completely clean workspace without original sources (§6).
	wsDir := t.TempDir()
	cfgDir := t.TempDir()
	ws, err := storage.OpenWorkspace(wsDir, cfgDir)
	if err != nil {
		t.Fatalf("open clean ws: %v", err)
	}
	defer func() { _ = ws.Close() }()

	secStore := secrets.NewMemoryStore()
	parsed, err := ParseExportBundle(rawJSON)
	if err != nil {
		t.Fatalf("ParseExportBundle: %v", err)
	}
	report, err := ImportBundle(ws, secStore, parsed, ConflictAsk)
	if err != nil {
		t.Fatalf("ImportBundle: %v", err)
	}
	if report.ConflictExists {
		t.Fatal("unexpected conflict in clean workspace")
	}
	if len(report.MissingSecrets) != 2 {
		t.Fatalf("expected 2 missing secrets (password, api_token), got %+v", report.MissingSecrets)
	}
	if len(report.SourcesToRebind) != 1 {
		t.Fatalf("expected 1 source to rebind, got %+v", report.SourcesToRebind)
	}

	// Verify TLS verification is enabled after import (§7).
	importedEnv, err := ws.LoadEnvironment("dev")
	if err != nil {
		t.Fatalf("load imported env: %v", err)
	}
	if importedEnv.TLSProfile.Mode != domain.TLSModeSystem {
		t.Fatalf("expected TLSModeSystem after import, got %s", importedEnv.TLSProfile.Mode)
	}

	// Re-importing same collection triggers conflict -> test replace (with backup) and copy.
	repAsk, err := ImportBundle(ws, secStore, parsed, ConflictAsk)
	if err != nil || !repAsk.ConflictExists {
		t.Fatalf("expected conflict on duplicate ID, got err=%v report=%+v", err, repAsk)
	}
	repReplace, err := ImportBundle(ws, secStore, parsed, ConflictReplace)
	if err != nil || repReplace.BackupPath == "" {
		t.Fatalf("expected backup on replace, got err=%v report=%+v", err, repReplace)
	}
	repCopy, err := ImportBundle(ws, secStore, parsed, ConflictCopy)
	if err != nil || repCopy.CollectionID == col.ID {
		t.Fatalf("expected new ID on copy, got err=%v report=%+v", err, repCopy)
	}

	// Unknown schemaVersion must be rejected without modifying workspace.
	if _, err := ParseExportBundle([]byte(`{"format":"zond-export","schemaVersion":999}`)); err == nil {
		t.Fatal("expected error for unknown schemaVersion")
	}
}

func TestExportAndImportCollectionVarsIsolationAndRemap(t *testing.T) {
	col := domain.Collection{
		ID:   "col_admin",
		Name: "Admin API",
	}
	envs := []domain.Environment{
		{
			Name: "dev",
			Variables: []domain.Variable{
				{Name: "baseURL", Value: "https://default.dev"},
			},
			CollectionVars: map[string][]domain.Variable{
				"col_admin": {
					{Name: "baseURL", Value: "https://admin.dev"},
					{Name: "colSecret", Value: "COL_ENV_SECRET_LEAK", Secret: true},
				},
				"col_other": {
					{Name: "baseURL", Value: "https://OTHER_SERVICE_MUST_NOT_EXPORT.dev"},
				},
			},
			AuthProfiles: []domain.AuthProfile{
				{ID: "prof_admin", Name: "Admin", Mode: domain.AuthModeBearer, BearerSecret: "admin_tok"},
				{ID: "prof_other", Name: "Other", Mode: domain.AuthModeBearer, BearerSecret: "other_tok"},
			},
			CollectionAuth: map[string]string{
				"col_admin": "prof_admin",
				"col_other": "prof_other",
			},
		},
	}

	bundle, err := BuildExportBundle(col, envs)
	if err != nil {
		t.Fatalf("BuildExportBundle: %v", err)
	}
	rawJSON, err := MarshalExportJSON(bundle)
	if err != nil {
		t.Fatalf("MarshalExportJSON: %v", err)
	}
	text := string(rawJSON)
	if strings.Contains(text, "COL_ENV_SECRET_LEAK") {
		t.Fatal("secret in CollectionVars leaked into export JSON")
	}
	if strings.Contains(text, "OTHER_SERVICE_MUST_NOT_EXPORT") || strings.Contains(text, "col_other") {
		t.Fatal("other collection overrides leaked into export JSON")
	}
	if !strings.Contains(text, "https://admin.dev") {
		t.Fatal("expected exported collection baseURL override in export JSON")
	}

	// Target workspace already has dev env with an existing collection override and a secret.
	ws, err := storage.OpenWorkspace(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatalf("OpenWorkspace: %v", err)
	}
	defer func() { _ = ws.Close() }()

	if err := ws.SaveEnvironment(domain.Environment{
		Name: "dev",
		Variables: []domain.Variable{
			{Name: "baseURL", Value: "https://existing.dev"},
			{Name: "existingSecret", Secret: true},
		},
		CollectionVars: map[string][]domain.Variable{
			"col_existing": {
				{Name: "baseURL", Value: "https://existing-service.dev"},
			},
		},
		CollectionAuth: map[string]string{
			"col_existing": "none",
		},
	}); err != nil {
		t.Fatalf("SaveEnvironment: %v", err)
	}

	parsed, err := ParseExportBundle(rawJSON)
	if err != nil {
		t.Fatalf("ParseExportBundle: %v", err)
	}
	secStore := secrets.NewMemoryStore()

	// First import preserves col_existing overrides and adds col_admin overrides.
	rep, err := ImportBundle(ws, secStore, parsed, ConflictAsk)
	if err != nil {
		t.Fatalf("ImportBundle: %v", err)
	}
	devEnv, err := ws.LoadEnvironment("dev")
	if err != nil {
		t.Fatalf("LoadEnvironment dev: %v", err)
	}
	if got := devEnv.CollectionVars["col_existing"]; len(got) != 1 || got[0].Value != "https://existing-service.dev" {
		t.Fatalf("existing collection overrides were lost on import: %+v", devEnv.CollectionVars)
	}
	if got := devEnv.CollectionVars[rep.CollectionID]; len(got) != 2 || got[0].Value != "https://admin.dev" {
		t.Fatalf("imported collection overrides missing: %+v", devEnv.CollectionVars)
	}
	if got := devEnv.CollectionAuth["col_existing"]; got != "none" {
		t.Fatalf("existing collection auth override lost on import: %+v", devEnv.CollectionAuth)
	}
	if got := devEnv.CollectionAuth[rep.CollectionID]; got != "prof_admin" {
		t.Fatalf("imported collection auth override missing: %+v", devEnv.CollectionAuth)
	}

	// Second import with ConflictCopy must remap overrides to the new collection ID.
	repCopy, err := ImportBundle(ws, secStore, parsed, ConflictCopy)
	if err != nil {
		t.Fatalf("ImportBundle copy: %v", err)
	}
	if repCopy.CollectionID == col.ID {
		t.Fatalf("expected new collection ID on copy, got %s", repCopy.CollectionID)
	}
	devEnvAfterCopy, err := ws.LoadEnvironment("dev")
	if err != nil {
		t.Fatalf("LoadEnvironment dev after copy: %v", err)
	}
	if got := devEnvAfterCopy.CollectionVars[repCopy.CollectionID]; len(got) != 2 || got[0].Value != "https://admin.dev" {
		t.Fatalf("expected overrides remapped to copied collection ID %s, got %+v", repCopy.CollectionID, devEnvAfterCopy.CollectionVars)
	}
	if got := devEnvAfterCopy.CollectionVars["col_existing"]; len(got) != 1 || got[0].Value != "https://existing-service.dev" {
		t.Fatalf("existing collection overrides lost after copy import: %+v", devEnvAfterCopy.CollectionVars)
	}
	if got := devEnvAfterCopy.CollectionAuth[repCopy.CollectionID]; got != "prof_admin" {
		t.Fatalf("expected auth override remapped to copied collection ID %s, got %+v", repCopy.CollectionID, devEnvAfterCopy.CollectionAuth)
	}
	if got := devEnvAfterCopy.CollectionAuth["col_existing"]; got != "none" {
		t.Fatalf("existing collection auth override lost after copy import: %+v", devEnvAfterCopy.CollectionAuth)
	}
}
