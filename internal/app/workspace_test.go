package app_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/zond-app/zond/internal/app"
	"github.com/zond-app/zond/internal/config"
	"github.com/zond-app/zond/internal/domain"
	"github.com/zond-app/zond/internal/secrets"
	"github.com/zond-app/zond/internal/storage"
)

func newTestWorkspaceService(t *testing.T) (*app.Service, config.Paths) {
	t.Helper()
	paths := config.Paths{
		ConfigDir:     t.TempDir(),
		CacheDir:      t.TempDir(),
		LogDir:        t.TempDir(),
		WorkspacesDir: t.TempDir(),
	}
	settings := config.DefaultSettings()
	settings.PollIntervalSeconds = 60

	svc, err := app.NewService(paths, settings, app.WithSecretStore(secrets.NewMemoryStore()))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t.Cleanup(svc.Shutdown)
	return svc, paths
}

func TestWorkspaceLifecycleDefaultCustomSwitchRenameDelete(t *testing.T) {
	svc, paths := newTestWorkspaceService(t)

	// 1. First launch auto-creates Default workspace inside WorkspacesDir (~/.zond).
	st, err := svc.EnsureInitialWorkspace()
	if err != nil {
		t.Fatalf("EnsureInitialWorkspace: %v", err)
	}
	if st.Meta.Name != "Default" {
		t.Fatalf("expected Default workspace, got %q", st.Meta.Name)
	}
	if st.WorkspaceDir != filepath.Join(paths.WorkspacesDir, "default") {
		t.Fatalf("expected workspace in default dir, got %q", st.WorkspaceDir)
	}
	if len(st.Workspaces) != 1 || !st.Workspaces[0].Managed || !st.Workspaces[0].Active {
		t.Fatalf("unexpected workspaces list: %+v", st.Workspaces)
	}
	defaultID := st.Meta.ID

	// Add a collection and environment to Default.
	if _, err := svc.CreateCollection("Default Col"); err != nil {
		t.Fatalf("CreateCollection: %v", err)
	}
	if err := svc.SaveEnvironment(domain.Environment{Name: "dev"}); err != nil {
		t.Fatalf("SaveEnvironment: %v", err)
	}

	// 2. Create a second workspace in default ~/.zond with Cyrillic name + collision test.
	st2, err := svc.CreateWorkspace("Платежи API", "")
	if err != nil {
		t.Fatalf("CreateWorkspace managed: %v", err)
	}
	if st2.WorkspaceDir != filepath.Join(paths.WorkspacesDir, "platezhi-api") {
		t.Fatalf("expected transliterated slug path, got %q", st2.WorkspaceDir)
	}
	if len(st2.Collections) != 0 || len(st2.Environments) != 0 {
		t.Fatalf("new workspace should have isolated collections/environments, got cols=%d envs=%d", len(st2.Collections), len(st2.Environments))
	}
	if _, err := svc.CreateCollection("Payments Col"); err != nil {
		t.Fatalf("CreateCollection in payments: %v", err)
	}
	paymentsID := st2.Meta.ID

	stDup, err := svc.CreateWorkspace("Платежи API", "")
	if err != nil {
		t.Fatalf("CreateWorkspace duplicate slug: %v", err)
	}
	if stDup.WorkspaceDir != filepath.Join(paths.WorkspacesDir, "platezhi-api-2") {
		t.Fatalf("expected collision-suffixed path, got %q", stDup.WorkspaceDir)
	}
	dupID := stDup.Meta.ID

	// 3. Create a workspace in a custom external directory.
	customDir := filepath.Join(t.TempDir(), "custom-repo-ws")
	if err := os.MkdirAll(customDir, 0o700); err != nil {
		t.Fatalf("mkdir customDir: %v", err)
	}
	keepFile := filepath.Join(customDir, "service.proto")
	if err := os.WriteFile(keepFile, []byte("syntax = \"proto3\";"), 0o600); err != nil {
		t.Fatalf("write keepFile: %v", err)
	}

	stCustom, err := svc.CreateWorkspace("Custom Service", customDir)
	if err != nil {
		t.Fatalf("CreateWorkspace customDir: %v", err)
	}
	if stCustom.WorkspaceDir != customDir {
		t.Fatalf("expected customDir %q, got %q", customDir, stCustom.WorkspaceDir)
	}
	customID := stCustom.Meta.ID

	// Creating again in customDir must fail without disrupting the active workspace.
	if _, err := svc.CreateWorkspace("Another", customDir); err == nil {
		t.Fatal("expected error creating workspace in already-initialized customDir")
	}

	// Opening WorkspacesDir root itself as a workspace must be rejected.
	if _, err := svc.OpenWorkspace(paths.WorkspacesDir); err == nil {
		t.Fatal("expected error opening WorkspacesDir root as workspace")
	}

	// 4. Switch between workspaces and verify collections/environments isolation.
	switched, err := svc.SwitchWorkspace(defaultID)
	if err != nil {
		t.Fatalf("SwitchWorkspace default: %v", err)
	}
	if len(switched.Collections) != 1 || switched.Collections[0].Name != "Default Col" {
		t.Fatalf("expected Default Col after switch, got %+v", switched.Collections)
	}
	if len(switched.Environments) != 1 || switched.Environments[0].Name != "dev" {
		t.Fatalf("expected dev env after switch, got %+v", switched.Environments)
	}

	// 5. Rename both active and inactive workspaces.
	renamedActive, err := svc.RenameWorkspace(defaultID, "Personal")
	if err != nil {
		t.Fatalf("RenameWorkspace active: %v", err)
	}
	if renamedActive.Meta.Name != "Personal" {
		t.Fatalf("expected active workspace renamed to Personal, got %q", renamedActive.Meta.Name)
	}

	renamedInactive, err := svc.RenameWorkspace(paymentsID, "Billing")
	if err != nil {
		t.Fatalf("RenameWorkspace inactive: %v", err)
	}
	foundBilling := false
	for _, w := range renamedInactive.Workspaces {
		if w.ID == paymentsID && w.Name == "Billing" {
			foundBilling = true
		}
	}
	if !foundBilling {
		t.Fatalf("expected inactive workspace renamed to Billing in list: %+v", renamedInactive.Workspaces)
	}

	// 6. Delete managed workspace: deletes files on disk even if deleteFiles=false is passed.
	if _, err := svc.DeleteWorkspace(dupID, false); err != nil {
		t.Fatalf("DeleteWorkspace managed: %v", err)
	}
	if _, err := os.Stat(stDup.WorkspaceDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected managed workspace directory removed from disk, err=%v", err)
	}

	// 7. Delete external workspace with deleteFiles=false: removes from registry, keeps files on disk.
	if _, err := svc.DeleteWorkspace(customID, false); err != nil {
		t.Fatalf("DeleteWorkspace external keep files: %v", err)
	}
	if _, err := os.Stat(filepath.Join(customDir, "zond.json")); err != nil {
		t.Fatalf("expected external workspace files preserved when deleteFiles=false, err=%v", err)
	}

	// Re-open external workspace and delete it with deleteFiles=true: Zond files removed, unrelated files preserved.
	if _, err := svc.OpenWorkspace(customDir); err != nil {
		t.Fatalf("re-open external workspace: %v", err)
	}
	afterDelExt, err := svc.DeleteWorkspace(customID, true)
	if err != nil {
		t.Fatalf("DeleteWorkspace external deleteFiles=true: %v", err)
	}
	if _, err := os.Stat(filepath.Join(customDir, "zond.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected external zond.json deleted, err=%v", err)
	}
	if _, err := os.Stat(keepFile); err != nil {
		t.Fatalf("expected unrelated file service.proto preserved, err=%v", err)
	}
	// Deleting the active workspace should automatically switch to a remaining workspace.
	if afterDelExt.WorkspaceDir == "" {
		t.Fatal("expected automatic switch to a remaining workspace")
	}

	// 8. Delete all remaining workspaces cleanly -> empty state.
	for _, w := range afterDelExt.Workspaces {
		afterDelExt, err = svc.DeleteWorkspace(w.ID, true)
		if err != nil {
			t.Fatalf("DeleteWorkspace %s: %v", w.ID, err)
		}
	}
	if afterDelExt.WorkspaceDir != "" || len(afterDelExt.Workspaces) != 0 {
		t.Fatalf("expected empty state after deleting all workspaces, got dir=%q list=%+v", afterDelExt.WorkspaceDir, afterDelExt.Workspaces)
	}
}

func TestWorkspaceAutoDiscoveryAndReopenLast(t *testing.T) {
	paths := config.Paths{
		ConfigDir:     t.TempDir(),
		CacheDir:      t.TempDir(),
		LogDir:        t.TempDir(),
		WorkspacesDir: t.TempDir(),
	}

	// Pre-populate a registered external workspace and an unregistered workspace inside ~/.zond.
	extDir := filepath.Join(t.TempDir(), "ext-ws")
	extWS, err := storage.CreateWorkspace(extDir, "External WS", paths.ConfigDir)
	if err != nil {
		t.Fatalf("CreateWorkspace external: %v", err)
	}
	extID := extWS.Meta().ID
	_ = extWS.Close()

	discoveredDir := filepath.Join(paths.WorkspacesDir, "discovered")
	discWS, err := storage.CreateWorkspace(discoveredDir, "Discovered WS", paths.ConfigDir)
	if err != nil {
		t.Fatalf("CreateWorkspace discovered: %v", err)
	}
	_ = discWS.Close()

	settings := config.DefaultSettings()
	settings.PollIntervalSeconds = 60
	settings.LastWorkspaceID = extID
	settings.Workspaces = []config.WorkspaceEntry{
		{ID: extID, Name: "External WS", Path: extDir},
	}

	svc, err := app.NewService(paths, settings, app.WithSecretStore(secrets.NewMemoryStore()))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer svc.Shutdown()

	st, err := svc.EnsureInitialWorkspace()
	if err != nil {
		t.Fatalf("EnsureInitialWorkspace: %v", err)
	}
	if st.WorkspaceDir != extDir {
		t.Fatalf("expected last workspace reopened, got %q", st.WorkspaceDir)
	}
	if len(st.Workspaces) != 2 {
		t.Fatalf("expected 2 workspaces (external + discovered), got %+v", st.Workspaces)
	}
}
