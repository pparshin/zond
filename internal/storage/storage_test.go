package storage

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zond-app/zond/internal/domain"
)

func TestWorkspaceLockAndReadOnly(t *testing.T) {
	wsDir := t.TempDir()
	cfgDir := t.TempDir()

	ws1, err := OpenWorkspace(wsDir, cfgDir)
	if err != nil {
		t.Fatalf("open ws1: %v", err)
	}
	defer func() { _ = ws1.Close() }()

	if ws1.ReadOnly() {
		t.Fatal("first workspace open should be writable")
	}

	ws2, err := OpenWorkspace(wsDir, cfgDir)
	if err != nil {
		t.Fatalf("open ws2: %v", err)
	}
	defer func() { _ = ws2.Close() }()

	if !ws2.ReadOnly() {
		t.Fatal("second concurrent workspace open should be read-only")
	}

	if _, err := ws2.SaveCollection(domain.Collection{Name: "Blocked"}, -1); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("expected ErrReadOnly on second instance write, got %v", err)
	}
}

func TestWorkspaceRevisionAndSecretStripping(t *testing.T) {
	wsDir := t.TempDir()
	cfgDir := t.TempDir()

	ws, err := OpenWorkspace(wsDir, cfgDir)
	if err != nil {
		t.Fatalf("open ws: %v", err)
	}
	defer func() { _ = ws.Close() }()

	saved, err := ws.SaveCollection(domain.Collection{
		Name: "Orders",
		Variables: []domain.Variable{
			{Name: "apiKey", Value: "TOP_SECRET_VALUE", Secret: true},
			{Name: "plain", Value: "visible", Secret: false},
		},
	}, -1)
	if err != nil {
		t.Fatalf("save collection: %v", err)
	}
	if saved.Revision != 1 {
		t.Fatalf("expected revision 1, got %d", saved.Revision)
	}

	// Verify secret value was NEVER written to disk.
	raw, err := os.ReadFile(filepath.Join(wsDir, "collections", saved.ID+".json"))
	if err != nil {
		t.Fatalf("read collection file: %v", err)
	}
	if strings.Contains(string(raw), "TOP_SECRET_VALUE") {
		t.Fatal("secret value leaked into collection JSON on disk")
	}

	// Revision mismatch must be rejected.
	if _, err := ws.SaveCollection(saved, 999); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("expected ErrRevisionConflict, got %v", err)
	}

	// External file edit (simulating git pull) must be detected.
	env := domain.Environment{
		Name: "dev",
		Variables: []domain.Variable{
			{Name: "baseURL", Value: "https://dev.example"},
			{Name: "pass", Value: "NEVER_WRITE", Secret: true},
		},
		CollectionVars: map[string][]domain.Variable{
			"col_admin": {
				{Name: " baseURL ", Value: "https://admin.dev.example"},
				{Name: "   ", Value: "ignored"},
				{Name: "colPass", Value: "NEVER_WRITE_COL", Secret: true},
			},
			"col_empty": {
				{Name: "", Value: "ignored"},
			},
			"../bad": {
				{Name: "baseURL", Value: "https://evil.example"},
			},
		},
		AuthProfiles: []domain.AuthProfile{
			{ID: "prof_admin", Name: "Admin", Mode: domain.AuthModeBearer, BearerSecret: "pass"},
		},
		CollectionAuth: map[string]string{
			"col_admin":   " prof_admin ",
			"col_public":  "none",
			"col_stale":   "deleted_profile",
			"col_empty":   "   ",
			"../bad_auth": "prof_admin",
		},
	}
	if err := ws.SaveEnvironment(env); err != nil {
		t.Fatalf("save env: %v", err)
	}
	envPath := filepath.Join(wsDir, "environments", "dev.json")
	envRaw, _ := os.ReadFile(envPath)
	if strings.Contains(string(envRaw), "NEVER_WRITE") {
		t.Fatal("secret value leaked into environment JSON")
	}
	loadedEnv, err := ws.LoadEnvironment("dev")
	if err != nil {
		t.Fatalf("load env: %v", err)
	}
	if len(loadedEnv.CollectionVars) != 1 {
		t.Fatalf("expected 1 sanitized collection override entry, got %+v", loadedEnv.CollectionVars)
	}
	adminVars := loadedEnv.CollectionVars["col_admin"]
	if len(adminVars) != 2 || adminVars[0].Name != "baseURL" || adminVars[0].Value != "https://admin.dev.example" || !adminVars[1].Secret || adminVars[1].Value != "" {
		t.Fatalf("unexpected sanitized admin vars: %+v", adminVars)
	}
	if len(loadedEnv.CollectionAuth) != 2 || loadedEnv.CollectionAuth["col_admin"] != "prof_admin" || loadedEnv.CollectionAuth["col_public"] != "none" {
		t.Fatalf("unexpected sanitized collection auth map: %+v", loadedEnv.CollectionAuth)
	}
	if changed, _ := ws.DetectExternalChanges(); len(changed) != 0 {
		t.Fatalf("expected no external changes, got %v", changed)
	}
	// Modify file externally.
	updated := strings.ReplaceAll(string(envRaw), "dev.example", "dev2.example")
	if err := os.WriteFile(envPath, []byte(updated), 0o600); err != nil {
		t.Fatalf("modify env externally: %v", err)
	}
	changed, err := ws.DetectExternalChanges()
	if err != nil {
		t.Fatalf("detect changes: %v", err)
	}
	if len(changed) != 1 {
		t.Fatalf("expected 1 external change, got %v", changed)
	}
}

func TestCreateRenameAndRemoveWorkspace(t *testing.T) {
	cfgDir := t.TempDir()
	cacheDir := t.TempDir()
	wsDir := filepath.Join(t.TempDir(), "billing")

	ws, err := CreateWorkspace(wsDir, "Billing API", cfgDir)
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	if ws.Meta().Name != "Billing API" {
		t.Fatalf("expected name Billing API, got %q", ws.Meta().Name)
	}

	// Creating again in the same dir must fail with ErrAlreadyExists.
	if _, err := CreateWorkspace(wsDir, "Duplicate", cfgDir); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("expected ErrAlreadyExists, got %v", err)
	}

	// ReadWorkspaceMeta works without taking the lock.
	meta, err := ReadWorkspaceMeta(wsDir)
	if err != nil || meta.Name != "Billing API" || meta.ID != ws.Meta().ID {
		t.Fatalf("ReadWorkspaceMeta: meta=%+v err=%v", meta, err)
	}

	// Rename persists to zond.json.
	renamed, err := ws.Rename("Payments API")
	if err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if renamed.Name != "Payments API" {
		t.Fatalf("expected Payments API, got %q", renamed.Name)
	}
	if _, err := ws.Rename("   "); err == nil {
		t.Fatal("expected error on empty rename")
	}

	// Save bindings & cache, then delete them.
	if err := ws.SaveLocalBindings(domain.LocalBindings{FilePaths: map[string]string{"f1": "/tmp/a"}}); err != nil {
		t.Fatalf("SaveLocalBindings: %v", err)
	}
	cs := NewCacheStore(cacheDir, 1024*1024)
	if err := cs.SaveDraft(domain.Draft{WorkspaceID: ws.Meta().ID, Key: "k1"}); err != nil {
		t.Fatalf("SaveDraft: %v", err)
	}
	wsID := ws.Meta().ID
	_ = ws.Close()

	if err := DeleteLocalBindings(cfgDir, wsID); err != nil {
		t.Fatalf("DeleteLocalBindings: %v", err)
	}
	if err := cs.DeleteWorkspaceData(wsID); err != nil {
		t.Fatalf("DeleteWorkspaceData: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cfgDir, "bindings", wsID+".json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected bindings file deleted, err=%v", err)
	}
	if drafts, _ := cs.LoadDrafts(wsID); len(drafts) != 0 {
		t.Fatalf("expected drafts deleted, got %d", len(drafts))
	}

	// Managed workspace removal deletes the whole directory.
	if err := RemoveWorkspaceFiles(wsDir, true); err != nil {
		t.Fatalf("RemoveWorkspaceFiles(managed): %v", err)
	}
	if _, err := os.Stat(wsDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected managed workspace dir deleted, err=%v", err)
	}

	// External workspace with unrelated files must preserve those files.
	extDir := t.TempDir()
	extWS, err := CreateWorkspace(extDir, "Repo WS", cfgDir)
	if err != nil {
		t.Fatalf("CreateWorkspace external: %v", err)
	}
	_ = extWS.Close()
	keepFile := filepath.Join(extDir, "README.md")
	if err := os.WriteFile(keepFile, []byte("keep me"), 0o600); err != nil {
		t.Fatalf("write keepFile: %v", err)
	}
	if err := RemoveWorkspaceFiles(extDir, false); err != nil {
		t.Fatalf("RemoveWorkspaceFiles(external mixed): %v", err)
	}
	if _, err := os.Stat(filepath.Join(extDir, "zond.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected zond.json deleted, err=%v", err)
	}
	if _, err := os.Stat(keepFile); err != nil {
		t.Fatalf("expected unrelated file preserved, err=%v", err)
	}

	// External workspace with only Zond files removes the whole folder.
	pureExtDir := filepath.Join(t.TempDir(), "pure-ws")
	pureWS, err := CreateWorkspace(pureExtDir, "Pure WS", cfgDir)
	if err != nil {
		t.Fatalf("CreateWorkspace pure external: %v", err)
	}
	_ = pureWS.Close()
	if err := RemoveWorkspaceFiles(pureExtDir, false); err != nil {
		t.Fatalf("RemoveWorkspaceFiles(external pure): %v", err)
	}
	if _, err := os.Stat(pureExtDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected pure external workspace dir deleted, err=%v", err)
	}
}

func TestWorkspaceRenameEnvironment(t *testing.T) {
	ws, err := OpenWorkspace(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatalf("OpenWorkspace: %v", err)
	}
	defer func() { _ = ws.Close() }()

	if err := ws.SaveEnvironment(domain.Environment{
		Name:      "dev",
		Variables: []domain.Variable{{Name: "baseURL", Value: "https://dev.example"}},
	}); err != nil {
		t.Fatalf("SaveEnvironment dev: %v", err)
	}
	if err := ws.SaveEnvironment(domain.Environment{
		Name:      "prod",
		Variables: []domain.Variable{{Name: "baseURL", Value: "https://prod.example"}},
	}); err != nil {
		t.Fatalf("SaveEnvironment prod: %v", err)
	}

	// Colliding with an existing environment (exact or case-insensitive) must fail without clobbering.
	if _, err := ws.RenameEnvironment("dev", "prod"); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("expected ErrAlreadyExists on exact collision, got %v", err)
	}
	if _, err := ws.RenameEnvironment("dev", "PROD"); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("expected ErrAlreadyExists on case-insensitive collision, got %v", err)
	}

	// Normal rename moves file and updates Name inside JSON.
	renamed, err := ws.RenameEnvironment("dev", "staging")
	if err != nil {
		t.Fatalf("RenameEnvironment dev->staging: %v", err)
	}
	if renamed.Name != "staging" || len(renamed.Variables) != 1 || renamed.Variables[0].Value != "https://dev.example" {
		t.Fatalf("unexpected renamed env: %+v", renamed)
	}
	if _, err := ws.LoadEnvironment("dev"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected old env dev removed, got err=%v", err)
	}

	// Case-only rename must preserve file and update casing cleanly (important on case-insensitive filesystems).
	cased, err := ws.RenameEnvironment("staging", "STAGING")
	if err != nil {
		t.Fatalf("RenameEnvironment staging->STAGING: %v", err)
	}
	if cased.Name != "STAGING" {
		t.Fatalf("expected STAGING, got %q", cased.Name)
	}
	loadedCased, err := ws.LoadEnvironment("STAGING")
	if err != nil || loadedCased.Name != "STAGING" {
		t.Fatalf("LoadEnvironment(STAGING) after case-only rename: env=%+v err=%v", loadedCased, err)
	}

	// Same-name rename must be a safe no-op.
	same, err := ws.RenameEnvironment("STAGING", "STAGING")
	if err != nil || same.Name != "STAGING" {
		t.Fatalf("same-name RenameEnvironment: env=%+v err=%v", same, err)
	}
	if _, err := ws.LoadEnvironment("STAGING"); err != nil {
		t.Fatalf("expected STAGING to still exist after same-name rename: %v", err)
	}

	// Invalid name or missing source fails cleanly.
	if _, err := ws.RenameEnvironment("STAGING", "../escape"); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("expected ErrInvalidIdentifier, got %v", err)
	}
	if _, err := ws.RenameEnvironment("missing", "other"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}
