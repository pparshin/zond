package desktop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/wailsapp/wails/v3/pkg/application"

	"github.com/zond-app/zond/internal/app"
	"github.com/zond-app/zond/internal/buildinfo"
	"github.com/zond-app/zond/internal/config"
	"github.com/zond-app/zond/internal/domain"
	"github.com/zond-app/zond/internal/storage"
	"github.com/zond-app/zond/internal/transfer"
	"github.com/zond-app/zond/internal/updater"
)

// FileSelection holds an opaque binding ID and display filename returned to the UI.
// Raw absolute paths are kept on the Go side (§3, §7).
type FileSelection struct {
	BindingID   string `json:"bindingId"`
	DisplayName string `json:"displayName"`
	Canceled    bool   `json:"canceled,omitempty"`
}

// ImportPickResult holds an ephemeral token representing a user-picked import file so raw
// filesystem paths never round-trip through the WebView.
type ImportPickResult struct {
	Token       string              `json:"token,omitempty"`
	DisplayName string              `json:"displayName,omitempty"`
	Report      domain.ImportReport `json:"report"`
	Canceled    bool                `json:"canceled,omitempty"`
}

// DirSelection holds an ephemeral token representing a user-picked directory so raw
// filesystem paths never round-trip through the WebView.
type DirSelection struct {
	Token       string `json:"token,omitempty"`
	DisplayPath string `json:"displayPath,omitempty"`
	Canceled    bool   `json:"canceled,omitempty"`
}

// Bridge exposes strictly scoped user-action methods to the Wails frontend (§3, §7).
// It never exposes generic filesystem reads/writes, shell execution, or bulk secret dumps.
type Bridge struct {
	svc   *app.Service
	dirty *atomic.Bool

	mu            sync.Mutex
	wailsApp      *application.App
	win           *application.WebviewWindow
	importTokens  map[string]string
	dirTokens     map[string]string
	protoSessions map[string]*protoSetupSession
}

// NewBridge creates a Bridge wrapping svc, validating required dependencies.
func NewBridge(svc *app.Service, dirty *atomic.Bool) (*Bridge, error) {
	if svc == nil {
		return nil, errors.New("desktop bridge: nil app service")
	}
	return &Bridge{
		svc:           svc,
		dirty:         dirty,
		importTokens:  make(map[string]string),
		dirTokens:     make(map[string]string),
		protoSessions: make(map[string]*protoSetupSession),
	}, nil
}

// --- Workspace & App Lifecycle ---

func (b *Bridge) GetState() (app.WorkspaceState, error) {
	return b.svc.GetState()
}

func (b *Bridge) GetBuildInfo() buildinfo.Info {
	return buildinfo.Current()
}

func (b *Bridge) SetDirty(isDirty bool) {
	if b.dirty != nil {
		b.dirty.Store(isDirty)
	}
}

func (b *Bridge) ConfirmForceClose() {
	if b.dirty != nil {
		b.dirty.Store(false)
	}
	b.mu.Lock()
	a := b.wailsApp
	b.mu.Unlock()
	if a != nil {
		a.Quit()
	}
}

func (b *Bridge) PickAndOpenWorkspace() (app.WorkspaceState, error) {
	a, win, err := b.dialogApp()
	if err != nil {
		return app.WorkspaceState{}, err
	}
	dlg := a.Dialog.OpenFile().
		SetTitle(b.strings().dlgOpenWorkspace).
		CanChooseDirectories(true).
		CanChooseFiles(false).
		CanCreateDirectories(true)
	if win != nil {
		dlg.AttachToWindow(win)
	}
	dir, err := dlg.PromptForSingleSelection()
	if err != nil {
		return app.WorkspaceState{}, err
	}
	if dir == "" {
		// Dialog canceled: preserve current state (§3).
		return b.svc.GetState()
	}
	return b.svc.OpenWorkspace(dir)
}

func (b *Bridge) PickCustomWorkspaceDir() (DirSelection, error) {
	a, win, err := b.dialogApp()
	if err != nil {
		return DirSelection{}, err
	}
	dlg := a.Dialog.OpenFile().
		SetTitle(b.strings().dlgPickWorkspaceDir).
		CanChooseDirectories(true).
		CanChooseFiles(false).
		CanCreateDirectories(true)
	if win != nil {
		dlg.AttachToWindow(win)
	}
	dir, err := dlg.PromptForSingleSelection()
	if err != nil {
		return DirSelection{}, err
	}
	if dir == "" {
		return DirSelection{Canceled: true}, nil
	}
	tok := storage.NewID("dir")
	b.mu.Lock()
	b.dirTokens[tok] = dir
	b.mu.Unlock()
	return DirSelection{Token: tok, DisplayPath: dir}, nil
}

func (b *Bridge) CreateWorkspace(name, dirToken string) (app.WorkspaceState, error) {
	var customDir string
	if dirToken != "" {
		b.mu.Lock()
		dir, ok := b.dirTokens[dirToken]
		b.mu.Unlock()
		if !ok {
			return app.WorkspaceState{}, errors.New(b.strings().errDirTokenExpired)
		}
		customDir = dir
	}
	state, err := b.svc.CreateWorkspace(name, customDir)
	if err != nil {
		return app.WorkspaceState{}, err
	}
	if dirToken != "" {
		b.mu.Lock()
		delete(b.dirTokens, dirToken)
		b.mu.Unlock()
	}
	return state, nil
}

func (b *Bridge) SwitchWorkspace(id string) (app.WorkspaceState, error) {
	return b.svc.SwitchWorkspace(id)
}

func (b *Bridge) RenameWorkspace(id, newName string) (app.WorkspaceState, error) {
	return b.svc.RenameWorkspace(id, newName)
}

func (b *Bridge) DeleteWorkspace(id string, deleteFiles bool) (app.WorkspaceState, error) {
	return b.svc.DeleteWorkspace(id, deleteFiles)
}

func (b *Bridge) SaveSettings(settings config.Settings) error {
	if err := b.svc.SaveSettings(settings); err != nil {
		return err
	}
	b.refreshAppMenu()
	return nil
}

func (b *Bridge) SetTheme(theme string) error {
	return b.svc.SetTheme(theme)
}

func (b *Bridge) SetLanguage(lang string) error {
	if err := b.svc.SetLanguage(lang); err != nil {
		return err
	}
	b.refreshAppMenu()
	return nil
}

func (b *Bridge) SetAutoCheckUpdates(enabled bool) error {
	return b.svc.SetAutoCheckUpdates(enabled)
}

func (b *Bridge) GetUpdateStatus() updater.Status {
	return b.svc.UpdateStatus()
}

func (b *Bridge) CheckForUpdates(ctx context.Context) (updater.Status, error) {
	return b.svc.CheckForUpdates(ctx, true)
}

func (b *Bridge) InstallUpdate(ctx context.Context) error {
	if err := b.svc.InstallUpdate(ctx); err != nil {
		return err
	}
	if b.dirty != nil {
		b.dirty.Store(false)
	}
	b.mu.Lock()
	a := b.wailsApp
	b.mu.Unlock()
	if a != nil {
		a.Quit()
	}
	return nil
}

func (b *Bridge) OpenUpdateReleaseURL() error {
	st := b.svc.UpdateStatus()
	target := st.ReleaseURL
	if target == "" {
		target = "https://github.com/" + updater.DefaultRepo() + "/releases/latest"
	}
	return openExternalReleaseURL(target)
}

func (b *Bridge) OpenLogDir() error {
	return openInOSFileManager(b.svc.Paths().LogDir)
}

func (b *Bridge) OpenConfigDir() error {
	return openInOSFileManager(b.svc.Paths().ConfigDir)
}

func (b *Bridge) OpenWorkspacesDir() error {
	return openInOSFileManager(b.svc.Paths().WorkspacesDir)
}

func (b *Bridge) OpenActiveWorkspaceDir() error {
	st, err := b.svc.GetState()
	if err != nil {
		return err
	}
	if st.WorkspaceDir == "" {
		return errors.New(b.strings().errNoWorkspaceOpen)
	}
	return openInOSFileManager(st.WorkspaceDir)
}

// --- Collections, Variants & Manual Requests ---

func (b *Bridge) CreateCollection(name string) (domain.Collection, error) {
	return b.svc.CreateCollection(name)
}

func (b *Bridge) RenameCollection(id, newName string) (domain.Collection, error) {
	return b.svc.RenameCollection(id, newName)
}

func (b *Bridge) DeleteCollection(id string) error {
	return b.svc.DeleteCollection(id)
}

func (b *Bridge) SaveVariant(colID string, variant domain.Variant) (domain.Collection, error) {
	return b.svc.SaveVariant(colID, variant)
}

func (b *Bridge) DeleteVariant(colID, variantID string) (domain.Collection, error) {
	return b.svc.DeleteVariant(colID, variantID)
}

func (b *Bridge) SaveManualRequest(colID string, req domain.ManualRequest) (domain.Collection, error) {
	return b.svc.SaveManualRequest(colID, req)
}

func (b *Bridge) RenameManualRequest(colID, reqID, newName string) (domain.Collection, error) {
	return b.svc.RenameManualRequest(colID, reqID, newName)
}

func (b *Bridge) DeleteManualRequest(colID, reqID string) (domain.Collection, error) {
	return b.svc.DeleteManualRequest(colID, reqID)
}

func (b *Bridge) RebindArchivedVariant(colID, archivedOpKey, variantID, targetOpKey string) (domain.Collection, error) {
	return b.svc.RebindArchivedVariant(colID, archivedOpKey, variantID, targetOpKey)
}

func (b *Bridge) GenerateOperationBody(colID, opKey string, includeDeprecated bool) (string, error) {
	return b.svc.GenerateOperationBody(colID, opKey, includeDeprecated)
}

// --- Sources & Synchronization ---

func (b *Bridge) AddProtoSourceWithDialog(ctx context.Context, colID, name string, pickDirs bool) (domain.SyncResult, error) {
	a, win, err := b.dialogApp()
	if err != nil {
		return domain.SyncResult{}, err
	}
	s := b.strings()
	dlg := a.Dialog.OpenFile().
		SetTitle(s.dlgPickProtoFiles).
		CanChooseFiles(!pickDirs).
		CanChooseDirectories(pickDirs)
	if !pickDirs {
		dlg.AddFilter("Protobuf (*.proto)", "*.proto")
	}
	if win != nil {
		dlg.AttachToWindow(win)
	}
	files, err := dlg.PromptForMultipleSelection()
	if err != nil {
		return domain.SyncResult{}, err
	}
	if len(files) == 0 {
		return domain.SyncResult{}, nil
	}

	// Ask optionally for import roots.
	rootDlg := a.Dialog.OpenFile().
		SetTitle(s.dlgPickProtoRootsOpt).
		CanChooseDirectories(true).
		CanChooseFiles(false)
	if win != nil {
		rootDlg.AttachToWindow(win)
	}
	roots, _ := rootDlg.PromptForMultipleSelection()

	_, res, syncErr := b.svc.AddProtoSource(ctx, colID, name, files, roots)
	return res, syncErr
}

func (b *Bridge) AddOpenAPIFileSourceWithDialog(ctx context.Context, colID, name string) (domain.SyncResult, error) {
	a, win, err := b.dialogApp()
	if err != nil {
		return domain.SyncResult{}, err
	}
	dlg := a.Dialog.OpenFile().
		SetTitle(b.strings().dlgPickOpenAPI).
		CanChooseFiles(true).
		CanChooseDirectories(false).
		AddFilter("OpenAPI / Swagger (*.json;*.yaml;*.yml)", "*.json;*.yaml;*.yml")
	if win != nil {
		dlg.AttachToWindow(win)
	}
	file, err := dlg.PromptForSingleSelection()
	if err != nil || file == "" {
		return domain.SyncResult{}, err
	}
	_, res, syncErr := b.svc.AddOpenAPIFileSource(ctx, colID, name, file)
	return res, syncErr
}

func (b *Bridge) AddOpenAPIURLSource(
	ctx context.Context,
	colID, name, urlTmpl, authProfileID, envName string,
	allowLinkLocal, allowExternalHost bool,
) (domain.SyncResult, error) {
	_, res, err := b.svc.AddOpenAPIURLSource(ctx, colID, name, urlTmpl, authProfileID, envName, allowLinkLocal, allowExternalHost)
	if res.TrustPrompt != nil {
		return res, nil
	}
	return res, err
}

func (b *Bridge) AddReflectionSource(
	ctx context.Context,
	colID, name, targetTmpl, authProfileID, envName string,
	allowLinkLocal bool,
) (domain.SyncResult, error) {
	_, res, err := b.svc.AddReflectionSource(ctx, colID, name, targetTmpl, authProfileID, envName, allowLinkLocal)
	if res.TrustPrompt != nil {
		return res, nil
	}
	return res, err
}

func (b *Bridge) RebindSourceWithDialog(ctx context.Context, colID, sourceID string, kind domain.SourceKind) (domain.SyncResult, error) {
	a, win, err := b.dialogApp()
	if err != nil {
		return domain.SyncResult{}, err
	}
	s := b.strings()
	dlg := a.Dialog.OpenFile().SetTitle(s.dlgRebindSource).CanChooseFiles(true)
	if kind == domain.SourceKindProto {
		dlg.CanChooseDirectories(true).AddFilter("Protobuf (*.proto)", "*.proto")
	} else {
		dlg.AddFilter("OpenAPI / Swagger (*.json;*.yaml;*.yml)", "*.json;*.yaml;*.yml")
	}
	if win != nil {
		dlg.AttachToWindow(win)
	}
	files, err := dlg.PromptForMultipleSelection()
	if err != nil || len(files) == 0 {
		return domain.SyncResult{}, err
	}
	var roots []string
	if kind == domain.SourceKindProto {
		rootDlg := a.Dialog.OpenFile().
			SetTitle(s.dlgPickProtoRoots).
			CanChooseDirectories(true).
			CanChooseFiles(false)
		if win != nil {
			rootDlg.AttachToWindow(win)
		}
		roots, _ = rootDlg.PromptForMultipleSelection()
	}
	_, res, syncErr := b.svc.RebindSourceFiles(ctx, colID, sourceID, files, roots)
	return res, syncErr
}

func (b *Bridge) SyncSource(
	ctx context.Context,
	colID, sourceID, envName string,
	allowLinkLocal, allowExternalHost bool,
) (domain.SyncResult, error) {
	_, res, err := b.svc.SyncSource(ctx, colID, sourceID, envName, allowLinkLocal, allowExternalHost)
	if res.TrustPrompt != nil {
		return res, nil
	}
	return res, err
}

func (b *Bridge) DeleteSource(colID, sourceID string) (domain.Collection, error) {
	return b.svc.DeleteSource(colID, sourceID)
}

func (b *Bridge) EnsureReflectionForEnv(ctx context.Context, colID, envName string) ([]domain.SyncResult, error) {
	return b.svc.EnsureReflectionForEnv(ctx, colID, envName)
}

// --- Environments, Secrets, TLS, Proxy, Trusted Recipients ---

func (b *Bridge) SaveEnvironment(env domain.Environment) error {
	return b.svc.SaveEnvironment(env)
}

func (b *Bridge) SaveEnvironmentWithSecrets(env domain.Environment, changes []app.SecretChange) error {
	return b.svc.SaveEnvironmentWithSecrets(env, changes)
}

func (b *Bridge) SaveCollectionEnvVars(colID, envName string, vars []domain.Variable) error {
	return b.svc.SaveCollectionEnvVars(colID, envName, vars)
}

func (b *Bridge) SaveCollectionEnvOverrides(colID, envName string, vars []domain.Variable, authProfileID string) error {
	return b.svc.SaveCollectionEnvOverrides(colID, envName, vars, authProfileID)
}

func (b *Bridge) CopyEnvironment(srcName, newName string) (domain.Environment, error) {
	return b.svc.CopyEnvironment(srcName, newName)
}

func (b *Bridge) RenameEnvironment(oldName, newName string) (domain.Environment, error) {
	return b.svc.RenameEnvironment(oldName, newName)
}

func (b *Bridge) DeleteEnvironment(name string) error {
	return b.svc.DeleteEnvironment(name)
}

func (b *Bridge) RevealSecret(envName, secretName string) (string, error) {
	return b.svc.GetSecret(envName, secretName)
}

func (b *Bridge) SetSecret(envName, secretName, value string) error {
	return b.svc.SetSecret(envName, secretName, value)
}

func (b *Bridge) DeleteSecret(envName, secretName string) error {
	return b.svc.DeleteSecret(envName, secretName)
}

func (b *Bridge) PickFileBinding(title string) (FileSelection, error) {
	a, win, err := b.dialogApp()
	if err != nil {
		return FileSelection{}, err
	}
	if title == "" {
		title = b.strings().dlgPickFile
	}
	dlg := a.Dialog.OpenFile().SetTitle(title).CanChooseFiles(true).CanChooseDirectories(false)
	if win != nil {
		dlg.AttachToWindow(win)
	}
	path, err := dlg.PromptForSingleSelection()
	if err != nil {
		return FileSelection{}, err
	}
	if path == "" {
		return FileSelection{Canceled: true}, nil
	}
	id, name, err := b.svc.RegisterFileBinding(path)
	if err != nil {
		return FileSelection{}, err
	}
	return FileSelection{BindingID: id, DisplayName: name}, nil
}

func (b *Bridge) AddTrustedRecipient(envName, hostPort string, allowPlaintext bool, resolvedIP string) error {
	return b.svc.AddTrustedRecipient(envName, hostPort, allowPlaintext, resolvedIP)
}

func (b *Bridge) RemoveTrustedRecipient(envName, hostPort string) error {
	return b.svc.RemoveTrustedRecipient(envName, hostPort)
}

func (b *Bridge) SaveProxyConfig(proxy domain.ProxyConfig, envProxies map[string]domain.ProxyConfig) error {
	return b.svc.SaveProxyConfig(proxy, envProxies)
}

// --- Request Execution, Drafts & Response Cache ---

func (b *Bridge) SendRequest(ctx context.Context, req domain.ExecutionRequest) domain.ExecutionResponse {
	return b.svc.SendRequest(ctx, req)
}

func (b *Bridge) CancelRequest(callID string) bool {
	return b.svc.CancelRequest(callID)
}

func (b *Bridge) RefreshAuthToken(ctx context.Context, envName, colID, profileID string, allowLinkLocal bool) (*domain.TrustPrompt, error) {
	prompt, err := b.svc.RefreshAuthToken(ctx, envName, colID, profileID, allowLinkLocal)
	if prompt != nil {
		return prompt, nil
	}
	return nil, err
}

func (b *Bridge) SaveDraft(draft domain.Draft) error {
	return b.svc.SaveDraft(draft)
}

func (b *Bridge) DeleteDraft(key string) error {
	return b.svc.DeleteDraft(key)
}

func (b *Bridge) LoadLastResponse(itemKey string) (*domain.ExecutionResponse, error) {
	return b.svc.LoadLastResponse(itemKey)
}

func (b *Bridge) SaveResponseBodyWithDialog(suggestedName, content string) (bool, error) {
	a, win, err := b.dialogApp()
	if err != nil {
		return false, err
	}
	if suggestedName == "" {
		suggestedName = "response.txt"
	}
	dlg := a.Dialog.SaveFile().SetFilename(suggestedName).CanCreateDirectories(true)
	if win != nil {
		dlg.AttachToWindow(win)
	}
	dest, err := dlg.PromptForSingleSelection()
	if err != nil || dest == "" {
		return false, err
	}
	if err := storage.WriteBytesAtomic(dest, []byte(content)); err != nil {
		return false, err
	}
	return true, nil
}

// --- Portable Export & Import ---

func (b *Bridge) PreviewExport(colID string, envNames []string) (string, error) {
	return b.svc.PreviewExport(colID, envNames)
}

func (b *Bridge) ExportWithDialog(colID string, envNames []string, suggestedName string) (bool, error) {
	a, win, err := b.dialogApp()
	if err != nil {
		return false, err
	}
	if suggestedName == "" {
		suggestedName = "collection.zond.json"
	}
	dlg := a.Dialog.SaveFile().
		SetFilename(suggestedName).
		AddFilter("Zond Export JSON (*.json)", "*.json").
		CanCreateDirectories(true)
	if win != nil {
		dlg.AttachToWindow(win)
	}
	dest, err := dlg.PromptForSingleSelection()
	if err != nil || dest == "" {
		return false, err
	}
	if err := b.svc.ExportToFile(colID, envNames, dest); err != nil {
		return false, err
	}
	return true, nil
}

func (b *Bridge) PickAndImportJSON(strategy string) (ImportPickResult, error) {
	a, win, err := b.dialogApp()
	if err != nil {
		return ImportPickResult{}, err
	}
	dlg := a.Dialog.OpenFile().
		SetTitle(b.strings().dlgImportJSON).
		CanChooseFiles(true).
		CanChooseDirectories(false).
		AddFilter("JSON (*.json)", "*.json")
	if win != nil {
		dlg.AttachToWindow(win)
	}
	src, err := dlg.PromptForSingleSelection()
	if err != nil {
		return ImportPickResult{}, err
	}
	if src == "" {
		return ImportPickResult{Canceled: true}, nil
	}

	conflictMode := transfer.ConflictStrategy(strategy)
	if conflictMode == "" {
		conflictMode = transfer.ConflictAsk
	}
	report, err := b.svc.ImportFromFile(src, conflictMode)
	if err != nil {
		return ImportPickResult{}, err
	}
	res := ImportPickResult{
		DisplayName: filepath.Base(src),
		Report:      report,
	}
	if report.ConflictExists {
		tok := storage.NewID("imp")
		b.mu.Lock()
		b.importTokens[tok] = src
		b.mu.Unlock()
		res.Token = tok
	}
	return res, nil
}

func (b *Bridge) ResolveImportConflict(token, strategy string) (domain.ImportReport, error) {
	b.mu.Lock()
	src, ok := b.importTokens[token]
	delete(b.importTokens, token)
	b.mu.Unlock()
	if !ok {
		return domain.ImportReport{}, errors.New(b.strings().errImportExpired)
	}
	if _, err := os.Stat(src); err != nil {
		return domain.ImportReport{}, err
	}
	return b.svc.ImportFromFile(src, transfer.ConflictStrategy(strategy))
}

func (b *Bridge) attachApp(a *application.App) {
	b.mu.Lock()
	b.wailsApp = a
	b.mu.Unlock()
}

func (b *Bridge) attachWindow(w *application.WebviewWindow) {
	b.mu.Lock()
	b.win = w
	b.mu.Unlock()
}

func (b *Bridge) dialogApp() (*application.App, *application.WebviewWindow, error) {
	b.mu.Lock()
	a, w := b.wailsApp, b.win
	b.mu.Unlock()
	if a == nil {
		return nil, nil, errors.New("desktop application not initialized")
	}
	return a, w, nil
}

func (b *Bridge) strings() desktopStrings {
	return stringsForLang(b.svc.ResolvedLanguage())
}

func (b *Bridge) refreshAppMenu() {
	b.mu.Lock()
	a := b.wailsApp
	b.mu.Unlock()
	if a == nil {
		return
	}
	menu := buildAppMenu(a, b.svc, b, b.svc.ResolvedLanguage())
	a.Menu.SetApplicationMenu(menu)
}
