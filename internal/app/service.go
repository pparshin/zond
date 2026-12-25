package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zond-app/zond/internal/auth"
	"github.com/zond-app/zond/internal/buildinfo"
	"github.com/zond-app/zond/internal/config"
	"github.com/zond-app/zond/internal/domain"
	"github.com/zond-app/zond/internal/importer"
	"github.com/zond-app/zond/internal/netguard"
	"github.com/zond-app/zond/internal/runner"
	"github.com/zond-app/zond/internal/secrets"
	"github.com/zond-app/zond/internal/storage"
	"github.com/zond-app/zond/internal/template"
	"github.com/zond-app/zond/internal/transfer"
	"github.com/zond-app/zond/internal/updater"
)

// EventHandler receives backend notifications (source sync updates, external workspace changes).
type EventHandler func(eventName string, payload any)

// WorkspaceState is the complete view sent to the UI after opening or refreshing a workspace.
type WorkspaceState struct {
	WorkspaceDir    string               `json:"workspaceDir"`
	Meta            domain.WorkspaceMeta `json:"meta"`
	ReadOnly        bool                 `json:"readOnly"`
	Collections     []domain.Collection  `json:"collections"`
	Environments    []domain.Environment `json:"environments"`
	LocalBindings   domain.LocalBindings `json:"localBindings"`
	Drafts          []domain.Draft       `json:"drafts"`
	Settings        config.Settings      `json:"settings"`
	SystemLanguage  string               `json:"systemLanguage,omitempty"`
	Workspaces      []WorkspaceInfo      `json:"workspaces"`
	WorkspacesDir   string               `json:"workspacesDir"`
	KeyringFallback bool                 `json:"keyringFallback"`
	SecretStatus    map[string][]string  `json:"secretStatus"` // envName -> list of secret names that have values set
	ConfigDir       string               `json:"configDir"`
	LogDir          string               `json:"logDir"`
}

// Service is the headless core coordinator for Zond.
type Service struct {
	paths       config.Paths
	logger      *slog.Logger
	secretStore secrets.Store
	clientPool  *netguard.ClientPool
	authMgr     *auth.Manager
	engine      *runner.Engine
	cache       *storage.CacheStore
	updater     *updater.Manager
	systemLang  string

	mu                  sync.RWMutex
	settings            config.Settings
	ws                  *storage.Workspace
	onEvent             EventHandler
	pollCancel          context.CancelFunc
	pollWG              sync.WaitGroup
	reflectionLoadedKey map[string]string // colID+sourceID+envName -> contentHash loaded this session
}

// Option configures a headless app Service.
type Option func(*serviceOptions)

type serviceOptions struct {
	logger       *slog.Logger
	secretStore  secrets.Store
	eventHandler EventHandler
	systemLang   string
	updater      *updater.Manager
}

// WithLogger sets the structured logger for Service and its subsystems.
func WithLogger(logger *slog.Logger) Option {
	return func(o *serviceOptions) {
		if logger != nil {
			o.logger = logger
		}
	}
}

// WithSecretStore overrides the OS keyring secret store (e.g., MemoryStore in tests).
func WithSecretStore(store secrets.Store) Option {
	return func(o *serviceOptions) {
		if store != nil {
			o.secretStore = store
		}
	}
}

// WithEventHandler sets the backend notification callback.
func WithEventHandler(fn EventHandler) Option {
	return func(o *serviceOptions) {
		o.eventHandler = fn
	}
}

// WithSystemLanguage overrides automatic OS locale detection (useful in tests).
func WithSystemLanguage(lang string) Option {
	return func(o *serviceOptions) {
		o.systemLang = config.MatchSupportedLanguage(lang)
	}
}

// WithUpdater overrides the application update manager (useful in tests).
func WithUpdater(m *updater.Manager) Option {
	return func(o *serviceOptions) {
		o.updater = m
	}
}

// NewService wires all non-UI subsystems using explicit constructor injection and functional options.
func NewService(paths config.Paths, settings config.Settings, opts ...Option) (*Service, error) {
	cfg := serviceOptions{
		logger:      slog.Default(),
		secretStore: secrets.NewKeyringStore(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	pool := netguard.NewClientPool()
	authMgr, err := auth.NewManager(cfg.secretStore, pool, auth.WithLogger(cfg.logger))
	if err != nil {
		return nil, fmt.Errorf("init auth manager: %w", err)
	}
	eng, err := runner.NewEngine(
		cfg.secretStore,
		pool,
		authMgr,
		runner.WithLogger(cfg.logger),
		runner.WithLimits(runner.Limits{
			DefaultTimeout:   settings.RequestTimeout(),
			MaxResponseBytes: settings.MaxResponseBytes,
			MaxDisplayBytes:  settings.MaxDisplayBytes,
		}),
	)
	if err != nil {
		return nil, fmt.Errorf("init runner engine: %w", err)
	}
	cache := storage.NewCacheStore(paths.CacheDir, settings.MaxCacheResponseBytes)
	sysLang := cfg.systemLang
	if sysLang == "" {
		sysLang = config.DetectSystemLanguage(os.Getenv)
	}

	upd := cfg.updater
	if upd == nil {
		upd = updater.NewManager(
			paths.CacheDir,
			buildinfo.Current().Version,
			updater.WithLogger(cfg.logger),
		)
	}

	svc := &Service{
		paths:               paths,
		logger:              cfg.logger,
		secretStore:         cfg.secretStore,
		clientPool:          pool,
		authMgr:             authMgr,
		engine:              eng,
		cache:               cache,
		updater:             upd,
		systemLang:          sysLang,
		settings:            settings,
		onEvent:             cfg.eventHandler,
		reflectionLoadedKey: make(map[string]string),
	}
	upd.SetOnStatus(func(st updater.Status) {
		svc.emit("update:status", st)
	})
	return svc, nil
}

// SetEventHandler registers a callback for backend push notifications (e.g., Wails events).
func (s *Service) SetEventHandler(fn EventHandler) {
	s.mu.Lock()
	s.onEvent = fn
	s.mu.Unlock()
}

// Paths returns resolved config, cache, and log directories.
func (s *Service) Paths() config.Paths {
	return s.paths
}

// Settings returns a copy of current application settings.
func (s *Service) Settings() config.Settings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.settings
}

// SaveSettings updates and persists application settings.
func (s *Service) SaveSettings(next config.Settings) error {
	if err := config.SaveSettings(s.paths.ConfigDir, next); err != nil {
		return err
	}
	s.mu.Lock()
	s.settings = next
	s.mu.Unlock()
	return nil
}

// SetTheme validates and persists the UI color theme ("system", "light", or "dark").
func (s *Service) SetTheme(theme string) error {
	normalized := strings.ToLower(strings.TrimSpace(theme))
	if normalized == "" {
		normalized = config.ThemeSystem
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	next := s.settings
	next.Workspaces = slices.Clone(s.settings.Workspaces)
	next.Theme = normalized
	if err := config.SaveSettings(s.paths.ConfigDir, next); err != nil {
		return err
	}
	s.settings.Theme = normalized
	return nil
}

// SetLanguage validates and persists the UI language ("system", "en", or "ru").
func (s *Service) SetLanguage(lang string) error {
	normalized := strings.ToLower(strings.TrimSpace(lang))
	if normalized == "" {
		normalized = config.LanguageSystem
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	next := s.settings
	next.Workspaces = slices.Clone(s.settings.Workspaces)
	next.Language = normalized
	if err := config.SaveSettings(s.paths.ConfigDir, next); err != nil {
		return err
	}
	s.settings.Language = normalized
	return nil
}

// ResolvedLanguage returns the active UI language ("en" or "ru"),
// resolving "system" against the detected OS locale with English fallback.
func (s *Service) ResolvedLanguage() string {
	s.mu.RLock()
	pref := s.settings.Language
	s.mu.RUnlock()
	return config.ResolveLanguage(pref, s.systemLang)
}

func (s *Service) tr(en, ru string) string {
	if s.ResolvedLanguage() == config.LanguageRu {
		return ru
	}
	return en
}

// OpenWorkspace opens dir, closes any previously open workspace, registers it,
// saves it as the last active workspace, and starts background polling.
func (s *Service) OpenWorkspace(dir string) (WorkspaceState, error) {
	if s.paths.WorkspacesDir != "" && samePath(dir, s.paths.WorkspacesDir) {
		return WorkspaceState{}, errors.New(s.tr(
			"select a specific workspace folder rather than the root ~/.zond directory",
			"выберите конкретную папку workspace, а не корневую папку ~/.zond",
		))
	}

	s.stopPolling()

	s.mu.Lock()
	if s.ws != nil {
		_ = s.ws.Close()
		s.ws = nil
	}
	s.mu.Unlock()

	ws, err := storage.OpenWorkspace(dir, s.paths.ConfigDir)
	if err != nil {
		return WorkspaceState{}, err
	}

	return s.activateWorkspace(ws)
}

// GetState returns the full current WorkspaceState.
func (s *Service) GetState() (WorkspaceState, error) {
	workspaces := s.ListWorkspaces()

	s.mu.RLock()
	ws := s.ws
	settings := s.settings
	s.mu.RUnlock()

	state := WorkspaceState{
		Collections:     []domain.Collection{},
		Environments:    []domain.Environment{},
		Drafts:          []domain.Draft{},
		Settings:        settings,
		SystemLanguage:  s.systemLang,
		Workspaces:      workspaces,
		WorkspacesDir:   s.paths.WorkspacesDir,
		KeyringFallback: s.secretStore.UsingSessionFallback(),
		SecretStatus:    make(map[string][]string),
		ConfigDir:       s.paths.ConfigDir,
		LogDir:          s.paths.LogDir,
	}
	if ws == nil {
		return state, nil
	}

	cols, err := ws.ListCollections()
	if err != nil {
		return WorkspaceState{}, err
	}
	envs, err := ws.ListEnvironments()
	if err != nil {
		return WorkspaceState{}, err
	}
	lb, err := ws.LoadLocalBindings()
	if err != nil {
		return WorkspaceState{}, err
	}
	meta := ws.Meta()
	drafts, _ := s.cache.LoadDrafts(meta.ID)
	if cols == nil {
		cols = []domain.Collection{}
	} else {
		for i := range cols {
			cols[i] = importer.EnrichCollectionFromDescriptors(cols[i])
		}
	}
	if envs == nil {
		envs = []domain.Environment{}
	}
	if drafts == nil {
		drafts = []domain.Draft{}
	}
	state.SecretStatus = make(map[string][]string, len(envs))

	for _, env := range envs {
		present := make([]string, 0, len(env.Variables)+len(env.AuthProfiles))
		for _, v := range env.Variables {
			if v.Secret {
				name := strings.TrimSpace(v.Name)
				if name != "" && !slices.Contains(present, name) {
					if _, err := s.secretStore.Get(meta.ID, env.Name, name); err == nil {
						present = append(present, name)
					}
				}
			}
		}
		for _, p := range env.AuthProfiles {
			name := strings.TrimSpace(p.BearerSecret)
			if name != "" && !slices.Contains(present, name) {
				if _, err := s.secretStore.Get(meta.ID, env.Name, name); err == nil {
					present = append(present, name)
				}
			}
		}
		state.SecretStatus[env.Name] = present
	}

	state.WorkspaceDir = ws.Dir()
	state.Meta = meta
	state.ReadOnly = ws.ReadOnly()
	state.Collections = cols
	state.Environments = envs
	state.LocalBindings = lb
	state.Drafts = drafts
	return state, nil
}

// Shutdown cancels background polling, cancels in-flight requests, closes HTTP pools,
// clears runtime auth tokens, and releases the workspace lock.
func (s *Service) Shutdown() {
	s.stopPolling()
	s.engine.CancelAll()
	s.clientPool.InvalidateAll()
	s.authMgr.Clear()

	s.mu.Lock()
	if s.ws != nil {
		_ = s.ws.Close()
		s.ws = nil
	}
	s.mu.Unlock()
}

// CreateCollection creates a new empty collection in the open workspace.
func (s *Service) CreateCollection(name string) (domain.Collection, error) {
	ws, err := s.currentWorkspace()
	if err != nil {
		return domain.Collection{}, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = "New Collection"
	}
	col := domain.Collection{
		ID:   storage.NewID("col"),
		Name: name,
	}
	return ws.SaveCollection(col, -1)
}

// RenameCollection updates a collection's display name in both its collection JSON file and zond.json.
func (s *Service) RenameCollection(id, newName string) (domain.Collection, error) {
	ws, err := s.currentWorkspace()
	if err != nil {
		return domain.Collection{}, err
	}
	if ws.ReadOnly() {
		return domain.Collection{}, storage.ErrReadOnly
	}
	newName = strings.TrimSpace(newName)
	if newName == "" {
		return domain.Collection{}, errors.New(s.tr("enter a collection name", "укажите название коллекции"))
	}

	for range 3 {
		col, loadErr := ws.LoadCollection(id)
		if loadErr != nil {
			return domain.Collection{}, loadErr
		}
		if col.Name == newName {
			return col, nil
		}
		col.Name = newName
		saved, saveErr := ws.SaveCollection(col, col.Revision)
		if saveErr == nil {
			return saved, nil
		}
		if !errors.Is(saveErr, storage.ErrRevisionConflict) {
			return domain.Collection{}, saveErr
		}
	}
	return domain.Collection{}, storage.ErrRevisionConflict
}

// DeleteCollection removes a collection from the workspace and cleans up
// any collection-scoped variable overrides in workspace environments.
func (s *Service) DeleteCollection(id string) error {
	ws, err := s.currentWorkspace()
	if err != nil {
		return err
	}
	if err := ws.DeleteCollection(id); err != nil {
		return err
	}
	if envs, lErr := ws.ListEnvironments(); lErr == nil {
		wsID := ws.Meta().ID
		for _, env := range envs {
			_, hasVars := env.CollectionVars[id]
			_, hasAuth := env.CollectionAuth[id]
			if !hasVars && !hasAuth {
				continue
			}
			delete(env.CollectionVars, id)
			delete(env.CollectionAuth, id)
			if sErr := ws.SaveEnvironment(env); sErr != nil {
				s.logger.Warn("failed to clean up collection overrides from environment", "collection_id", id, "env", env.Name, "error", sErr)
				continue
			}
			s.authMgr.InvalidateEnvironment(wsID, env.Name)
		}
	}
	return nil
}

// SaveVariant creates or updates a Variant inside a collection and clears its draft.
func (s *Service) SaveVariant(colID string, variant domain.Variant) (domain.Collection, error) {
	ws, err := s.currentWorkspace()
	if err != nil {
		return domain.Collection{}, err
	}
	col, err := ws.LoadCollection(colID)
	if err != nil {
		return domain.Collection{}, err
	}
	if variant.ID == "" {
		variant.ID = storage.NewID("var")
	}
	variant.UpdatedAt = time.Now().UTC()

	replaced := false
	for i := range col.Variants {
		if col.Variants[i].ID == variant.ID {
			col.Variants[i] = variant
			replaced = true
			break
		}
	}
	if !replaced {
		col.Variants = append(col.Variants, variant)
	}
	saved, err := ws.SaveCollection(col, col.Revision)
	if err != nil {
		return domain.Collection{}, err
	}
	_ = s.cache.DeleteDraft(ws.Meta().ID, variant.ID)
	return saved, nil
}

// DeleteVariant deletes a variant from a collection.
func (s *Service) DeleteVariant(colID, variantID string) (domain.Collection, error) {
	ws, err := s.currentWorkspace()
	if err != nil {
		return domain.Collection{}, err
	}
	col, err := ws.LoadCollection(colID)
	if err != nil {
		return domain.Collection{}, err
	}
	col.Variants = slices.DeleteFunc(col.Variants, func(v domain.Variant) bool {
		return v.ID == variantID
	})
	saved, err := ws.SaveCollection(col, col.Revision)
	if err != nil {
		return domain.Collection{}, err
	}
	_ = s.cache.DeleteDraft(ws.Meta().ID, variantID)
	return saved, nil
}

// SaveManualRequest creates or updates a manual HTTP request in a collection.
func (s *Service) SaveManualRequest(colID string, req domain.ManualRequest) (domain.Collection, error) {
	ws, err := s.currentWorkspace()
	if err != nil {
		return domain.Collection{}, err
	}
	col, err := ws.LoadCollection(colID)
	if err != nil {
		return domain.Collection{}, err
	}
	if req.ID == "" {
		req.ID = storage.NewID("req")
	}
	if strings.TrimSpace(req.Method) == "" {
		req.Method = "GET"
	}
	req.UpdatedAt = time.Now().UTC()

	replaced := false
	for i := range col.ManualRequests {
		if col.ManualRequests[i].ID == req.ID {
			col.ManualRequests[i] = req
			replaced = true
			break
		}
	}
	if !replaced {
		col.ManualRequests = append(col.ManualRequests, req)
	}
	saved, err := ws.SaveCollection(col, col.Revision)
	if err != nil {
		return domain.Collection{}, err
	}
	_ = s.cache.DeleteDraft(ws.Meta().ID, req.ID)
	return saved, nil
}

// RenameManualRequest updates the display name of an existing manual HTTP request
// without modifying or discarding any unsaved request draft.
func (s *Service) RenameManualRequest(colID, reqID, newName string) (domain.Collection, error) {
	ws, err := s.currentWorkspace()
	if err != nil {
		return domain.Collection{}, err
	}
	if ws.ReadOnly() {
		return domain.Collection{}, storage.ErrReadOnly
	}
	newName = strings.TrimSpace(newName)
	if newName == "" {
		return domain.Collection{}, errors.New(s.tr("enter a request name", "укажите название запроса"))
	}

	for range 3 {
		col, loadErr := ws.LoadCollection(colID)
		if loadErr != nil {
			return domain.Collection{}, loadErr
		}
		idx := -1
		for i := range col.ManualRequests {
			if col.ManualRequests[i].ID == reqID {
				idx = i
				break
			}
		}
		if idx < 0 {
			return domain.Collection{}, fmt.Errorf("%w: manual request %s", storage.ErrNotFound, reqID)
		}
		if col.ManualRequests[idx].Name == newName {
			return col, nil
		}
		col.ManualRequests[idx].Name = newName
		col.ManualRequests[idx].UpdatedAt = time.Now().UTC()
		saved, saveErr := ws.SaveCollection(col, col.Revision)
		if saveErr == nil {
			return saved, nil
		}
		if !errors.Is(saveErr, storage.ErrRevisionConflict) {
			return domain.Collection{}, saveErr
		}
	}
	return domain.Collection{}, storage.ErrRevisionConflict
}

// DeleteManualRequest deletes a manual HTTP request from a collection.
func (s *Service) DeleteManualRequest(colID, reqID string) (domain.Collection, error) {
	ws, err := s.currentWorkspace()
	if err != nil {
		return domain.Collection{}, err
	}
	col, err := ws.LoadCollection(colID)
	if err != nil {
		return domain.Collection{}, err
	}
	col.ManualRequests = slices.DeleteFunc(col.ManualRequests, func(r domain.ManualRequest) bool {
		return r.ID == reqID
	})
	saved, err := ws.SaveCollection(col, col.Revision)
	if err != nil {
		return domain.Collection{}, err
	}
	_ = s.cache.DeleteDraft(ws.Meta().ID, reqID)
	return saved, nil
}

// GenerateOperationBody builds a formatted JSON request body for opKey from its contract schema.
// Deprecated fields are excluded by default unless includeDeprecated is true.
func (s *Service) GenerateOperationBody(colID, opKey string, includeDeprecated bool) (string, error) {
	ws, err := s.currentWorkspace()
	if err != nil {
		return "", err
	}
	col, err := ws.LoadCollection(colID)
	if err != nil {
		return "", err
	}
	col = importer.EnrichCollectionFromDescriptors(col)
	return importer.GenerateOperationBody(col, opKey, includeDeprecated)
}

// SecretChange describes a secret value update, migration (rename), or removal
// applied alongside SaveEnvironmentWithSecrets.
type SecretChange struct {
	OldName  string `json:"oldName,omitempty"`
	NewName  string `json:"newName,omitempty"`
	Value    string `json:"value,omitempty"`
	HasValue bool   `json:"hasValue,omitempty"`
	Delete   bool   `json:"delete,omitempty"`
}

// SaveEnvironment saves an environment and invalidates cached auth tokens and HTTP clients for it.
func (s *Service) SaveEnvironment(env domain.Environment) error {
	ws, err := s.currentWorkspace()
	if err != nil {
		return err
	}
	if err := ws.SaveEnvironment(env); err != nil {
		return err
	}
	s.authMgr.InvalidateEnvironment(ws.Meta().ID, env.Name)
	s.clientPool.InvalidateAll()
	return nil
}

// SaveEnvironmentWithSecrets saves an environment while atomically migrating renamed secrets,
// storing updated secret values, and cleaning up cleared or orphaned secret entries.
func (s *Service) SaveEnvironmentWithSecrets(env domain.Environment, changes []SecretChange) error {
	ws, err := s.currentWorkspace()
	if err != nil {
		return err
	}
	if ws.ReadOnly() {
		return storage.ErrReadOnly
	}
	if err := storage.ValidateID(env.Name); err != nil {
		return err
	}

	cleanedVars := make([]domain.Variable, 0, len(env.Variables))
	seenVars := make(map[string]struct{}, len(env.Variables))
	for _, v := range env.Variables {
		v.Name = strings.TrimSpace(v.Name)
		if v.Name == "" {
			if v.Value != "" {
				return errors.New("variable name is empty")
			}
			continue
		}
		if _, dup := seenVars[v.Name]; dup {
			return fmt.Errorf("duplicate variable name %q", v.Name)
		}
		seenVars[v.Name] = struct{}{}
		cleanedVars = append(cleanedVars, v)
	}
	env.Variables = cleanedVars

	normalizedChanges := make([]SecretChange, 0, len(changes))
	for _, c := range changes {
		c.OldName = strings.TrimSpace(c.OldName)
		c.NewName = strings.TrimSpace(c.NewName)
		if c.HasValue && c.Delete {
			return errors.New("secret change cannot both set and delete a value")
		}
		if c.HasValue && c.NewName == "" {
			return errors.New("secret name is empty")
		}
		normalizedChanges = append(normalizedChanges, c)
	}

	prevEnv, prevErr := ws.LoadEnvironment(env.Name)
	wsID := ws.Meta().ID

	// Phase 1: Snapshot-read values for renamed secrets before mutating the store
	// so swapping two secret names (a <-> b) never clobbers either value.
	migratedValues := make(map[string]string)
	for _, c := range normalizedChanges {
		if !c.HasValue && !c.Delete && c.OldName != "" && c.NewName != "" && c.OldName != c.NewName {
			if _, loaded := migratedValues[c.OldName]; !loaded {
				if val, gErr := s.secretStore.Get(wsID, env.Name, c.OldName); gErr == nil {
					migratedValues[c.OldName] = val
				}
			}
		}
	}

	// Phase 2: Write updated and migrated secret values under their target names.
	writtenNames := make(map[string]bool)
	explicitDeletes := make(map[string]bool)
	orphanCandidates := make(map[string]bool)
	for _, c := range normalizedChanges {
		if c.OldName != "" && (c.OldName != c.NewName || c.Delete) {
			orphanCandidates[c.OldName] = true
		}
		switch {
		case c.Delete:
			if c.NewName != "" {
				explicitDeletes[c.NewName] = true
			}
		case c.HasValue:
			if err := s.secretStore.Set(wsID, env.Name, c.NewName, c.Value); err != nil {
				return fmt.Errorf("store secret %q: %w", c.NewName, err)
			}
			writtenNames[c.NewName] = true
		case c.OldName != "" && c.NewName != "" && c.OldName != c.NewName:
			if val, ok := migratedValues[c.OldName]; ok {
				if err := s.secretStore.Set(wsID, env.Name, c.NewName, val); err != nil {
					return fmt.Errorf("migrate secret %q: %w", c.NewName, err)
				}
				writtenNames[c.NewName] = true
			}
		}
	}

	// Phase 3: Persist environment JSON before deleting old secret keys.
	if err := ws.SaveEnvironment(env); err != nil {
		return err
	}

	// Phase 4: Clean up explicitly cleared secrets and unreferenced orphaned keys.
	if prevErr == nil {
		for _, v := range prevEnv.Variables {
			if v.Secret {
				if name := strings.TrimSpace(v.Name); name != "" {
					orphanCandidates[name] = true
				}
			}
		}
	}
	for name := range explicitDeletes {
		if writtenNames[name] {
			continue
		}
		if err := s.secretStore.Delete(wsID, env.Name, name); err != nil {
			s.logger.Warn("failed to delete cleared secret", "env", env.Name, "error", err)
		}
	}
	for name := range orphanCandidates {
		if writtenNames[name] || explicitDeletes[name] || envDeclaresSecret(env, name) {
			continue
		}
		if err := s.secretStore.Delete(wsID, env.Name, name); err != nil {
			s.logger.Warn("failed to delete orphaned secret", "env", env.Name, "error", err)
		}
	}

	s.authMgr.InvalidateEnvironment(wsID, env.Name)
	s.clientPool.InvalidateAll()
	return nil
}

// SaveCollectionEnvVars updates collection-scoped variable overrides inside an environment.
func (s *Service) SaveCollectionEnvVars(colID, envName string, vars []domain.Variable) error {
	ws, err := s.currentWorkspace()
	if err != nil {
		return err
	}
	if err := storage.ValidateID(colID); err != nil {
		return err
	}
	env, err := ws.LoadEnvironment(envName)
	if err != nil {
		return err
	}
	if env.CollectionVars == nil {
		env.CollectionVars = make(map[string][]domain.Variable)
	}
	if len(vars) == 0 {
		delete(env.CollectionVars, colID)
	} else {
		env.CollectionVars[colID] = vars
	}
	if err := ws.SaveEnvironment(env); err != nil {
		return err
	}
	s.authMgr.InvalidateEnvironment(ws.Meta().ID, env.Name)
	s.clientPool.InvalidateAll()
	return nil
}

// SaveCollectionEnvOverrides updates collection-scoped variable and auth profile overrides inside an environment.
func (s *Service) SaveCollectionEnvOverrides(colID, envName string, vars []domain.Variable, authProfileID string) error {
	ws, err := s.currentWorkspace()
	if err != nil {
		return err
	}
	if err := storage.ValidateID(colID); err != nil {
		return err
	}
	env, err := ws.LoadEnvironment(envName)
	if err != nil {
		return err
	}
	authProfileID = strings.TrimSpace(authProfileID)
	if authProfileID != "" && authProfileID != "none" {
		found := false
		for _, p := range env.AuthProfiles {
			if p.ID == authProfileID {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("auth profile %q not found in environment %q", authProfileID, envName)
		}
	}
	if env.CollectionVars == nil {
		env.CollectionVars = make(map[string][]domain.Variable)
	}
	if len(vars) == 0 {
		delete(env.CollectionVars, colID)
	} else {
		env.CollectionVars[colID] = vars
	}
	if env.CollectionAuth == nil {
		env.CollectionAuth = make(map[string]string)
	}
	if authProfileID == "" {
		delete(env.CollectionAuth, colID)
	} else {
		env.CollectionAuth[colID] = authProfileID
	}
	if err := ws.SaveEnvironment(env); err != nil {
		return err
	}
	s.authMgr.InvalidateEnvironment(ws.Meta().ID, env.Name)
	s.clientPool.InvalidateAll()
	return nil
}

// CopyEnvironment clones an environment under newName (without copying secret values automatically unless copied in store).
func (s *Service) CopyEnvironment(srcName, newName string) (domain.Environment, error) {
	ws, err := s.currentWorkspace()
	if err != nil {
		return domain.Environment{}, err
	}
	if err := storage.ValidateID(newName); err != nil {
		return domain.Environment{}, err
	}
	env, err := ws.LoadEnvironment(srcName)
	if err != nil {
		return domain.Environment{}, err
	}
	env.Name = newName
	if err := ws.SaveEnvironment(env); err != nil {
		return domain.Environment{}, err
	}
	return env, nil
}

// RenameEnvironment renames an environment file and migrates its secrets, local bindings, and cached state.
func (s *Service) RenameEnvironment(oldName, newName string) (domain.Environment, error) {
	ws, err := s.currentWorkspace()
	if err != nil {
		return domain.Environment{}, err
	}
	oldName = strings.TrimSpace(oldName)
	newName = strings.TrimSpace(newName)
	if newName == "" {
		return domain.Environment{}, errors.New(s.tr("enter an environment name", "укажите название окружения"))
	}
	if err := storage.ValidateID(newName); err != nil {
		return domain.Environment{}, fmt.Errorf("%w: %s", err, s.tr(
			"use Latin letters, digits, '.', '_', or '-'",
			"используйте латинские буквы, цифры, '.', '_' или '-'",
		))
	}

	env, err := ws.RenameEnvironment(oldName, newName)
	if err != nil {
		if errors.Is(err, storage.ErrAlreadyExists) {
			return domain.Environment{}, fmt.Errorf("%w: %s", storage.ErrAlreadyExists, fmt.Sprintf(s.tr(
				"environment %q already exists",
				"окружение %q уже существует",
			), newName))
		}
		return domain.Environment{}, err
	}
	if oldName == newName {
		return env, nil
	}

	wsID := ws.Meta().ID
	for _, secName := range declaredSecretNames(env) {
		val, gErr := s.secretStore.Get(wsID, oldName, secName)
		if gErr != nil {
			continue
		}
		if setErr := s.secretStore.Set(wsID, newName, secName, val); setErr != nil {
			s.logger.Warn("failed to migrate secret on environment rename", "from", oldName, "to", newName, "error", setErr)
			continue
		}
		if delErr := s.secretStore.Delete(wsID, oldName, secName); delErr != nil {
			s.logger.Warn("failed to delete old secret on environment rename", "env", oldName, "error", delErr)
		}
	}

	if lb, lbErr := ws.LoadLocalBindings(); lbErr == nil {
		lbChanged := false
		for i := range lb.TrustedRecipients {
			if lb.TrustedRecipients[i].Environment == oldName {
				lb.TrustedRecipients[i].Environment = newName
				lbChanged = true
			}
		}
		if proxyCfg, ok := lb.EnvProxies[oldName]; ok {
			lb.EnvProxies[newName] = proxyCfg
			delete(lb.EnvProxies, oldName)
			lbChanged = true
		}
		if lbChanged {
			if saveErr := ws.SaveLocalBindings(lb); saveErr != nil {
				s.logger.Warn("failed to update local bindings on environment rename", "from", oldName, "to", newName, "error", saveErr)
			}
		}
	}

	s.mu.Lock()
	var updatedSettings *config.Settings
	if s.settings.LastEnvironmentName == oldName {
		s.settings.LastEnvironmentName = newName
		cp := s.settings
		cp.Workspaces = slices.Clone(s.settings.Workspaces)
		updatedSettings = &cp
	}
	oldSuffix := "|" + oldName
	for k := range s.reflectionLoadedKey {
		if strings.HasSuffix(k, oldSuffix) {
			delete(s.reflectionLoadedKey, k)
		}
	}
	s.mu.Unlock()

	if updatedSettings != nil {
		if saveErr := config.SaveSettings(s.paths.ConfigDir, *updatedSettings); saveErr != nil {
			s.logger.Warn("failed to update lastEnvironmentName on environment rename", "error", saveErr)
		}
	}

	s.authMgr.InvalidateEnvironment(wsID, oldName)
	s.authMgr.InvalidateEnvironment(wsID, newName)
	s.clientPool.InvalidateAll()
	return env, nil
}

// DeleteEnvironment removes an environment and invalidates its cached tokens.
func (s *Service) DeleteEnvironment(name string) error {
	ws, err := s.currentWorkspace()
	if err != nil {
		return err
	}
	if err := ws.DeleteEnvironment(name); err != nil {
		return err
	}
	s.authMgr.InvalidateEnvironment(ws.Meta().ID, name)
	return nil
}

// GetSecret retrieves a single secret value declared in envName.
// Intended for explicit user-triggered reveal actions in the UI.
func (s *Service) GetSecret(envName, secretName string) (string, error) {
	ws, err := s.currentWorkspace()
	if err != nil {
		return "", err
	}
	if err := storage.ValidateID(envName); err != nil {
		return "", err
	}
	secretName = strings.TrimSpace(secretName)
	if secretName == "" {
		return "", errors.New("secret name is empty")
	}
	env, err := ws.LoadEnvironment(envName)
	if err != nil {
		return "", err
	}
	if !envDeclaresSecret(env, secretName) {
		return "", fmt.Errorf("%w: %s", secrets.ErrNotFound, secretName)
	}
	return s.secretStore.Get(ws.Meta().ID, envName, secretName)
}

func declaredSecretNames(env domain.Environment) []string {
	var names []string
	add := func(raw string) {
		name := strings.TrimSpace(raw)
		if name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	for _, v := range env.Variables {
		if v.Secret {
			add(v.Name)
		}
	}
	for _, p := range env.AuthProfiles {
		add(p.BearerSecret)
	}
	add(env.TLSProfile.KeyPassSecretName)
	for _, override := range env.HostTLSOverrides {
		add(override.KeyPassSecretName)
	}
	return names
}

func envDeclaresSecret(env domain.Environment, name string) bool {
	return slices.Contains(declaredSecretNames(env), name)
}

// SetSecret stores a secret value in the OS Keychain / Secret Service (or session fallback)
// and invalidates any cached auth tokens for that environment (§5, §6).
func (s *Service) SetSecret(envName, secretName, value string) error {
	ws, err := s.currentWorkspace()
	if err != nil {
		return err
	}
	if err := storage.ValidateID(envName); err != nil {
		return err
	}
	if strings.TrimSpace(secretName) == "" {
		return errors.New("secret name is empty")
	}
	wsID := ws.Meta().ID
	if err := s.secretStore.Set(wsID, envName, secretName, value); err != nil {
		return err
	}
	s.authMgr.InvalidateEnvironment(wsID, envName)
	return nil
}

// DeleteSecret removes a secret from the store and invalidates related auth tokens.
func (s *Service) DeleteSecret(envName, secretName string) error {
	ws, err := s.currentWorkspace()
	if err != nil {
		return err
	}
	wsID := ws.Meta().ID
	if err := s.secretStore.Delete(wsID, envName, secretName); err != nil {
		return err
	}
	s.authMgr.InvalidateEnvironment(wsID, envName)
	return nil
}

// RegisterFileBinding registers an absolute local file path (CA, client cert/key, multipart/binary upload)
// in LocalBindings and returns its opaque binding ID without exposing raw paths in collection JSON.
func (s *Service) RegisterFileBinding(absPath string) (string, string, error) {
	ws, err := s.currentWorkspace()
	if err != nil {
		return "", "", err
	}
	cleanAbs, err := filepath.Abs(absPath)
	if err != nil {
		return "", "", err
	}
	lb, err := ws.LoadLocalBindings()
	if err != nil {
		return "", "", err
	}
	for _, id := range slices.Sorted(maps.Keys(lb.FilePaths)) {
		if lb.FilePaths[id] == cleanAbs {
			return id, filepath.Base(cleanAbs), nil
		}
	}
	id := storage.NewID("file")
	lb.FilePaths[id] = cleanAbs
	if err := ws.SaveLocalBindings(lb); err != nil {
		return "", "", err
	}
	return id, filepath.Base(cleanAbs), nil
}

// AddTrustedRecipient authorizes sending secrets of envName to hostPort.
func (s *Service) AddTrustedRecipient(envName, hostPort string, allowPlaintext bool, resolvedIP string) error {
	target, err := normalizeTrustedHostPort(hostPort)
	if err != nil {
		return err
	}
	if allowPlaintext && !netguard.IsLoopbackHost(target.Host()) {
		return netguard.ErrPlaintextSecrets
	}
	canonicalHostPort := target.HostPort()
	envName = strings.TrimSpace(envName)
	resolvedIP = strings.TrimSpace(resolvedIP)

	ws, err := s.currentWorkspace()
	if err != nil {
		return err
	}
	lb, err := ws.LoadLocalBindings()
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	updated := false
	for i := range lb.TrustedRecipients {
		if lb.TrustedRecipients[i].Environment == envName && strings.EqualFold(lb.TrustedRecipients[i].HostPort, canonicalHostPort) {
			lb.TrustedRecipients[i].HostPort = canonicalHostPort
			lb.TrustedRecipients[i].AllowPlaintext = allowPlaintext
			lb.TrustedRecipients[i].ResolvedIP = resolvedIP
			lb.TrustedRecipients[i].TrustedAt = now
			updated = true
			break
		}
	}
	if !updated {
		lb.TrustedRecipients = append(lb.TrustedRecipients, domain.TrustedRecipient{
			Environment:    envName,
			HostPort:       canonicalHostPort,
			AllowPlaintext: allowPlaintext,
			ResolvedIP:     resolvedIP,
			TrustedAt:      now,
		})
	}
	return ws.SaveLocalBindings(lb)
}

func normalizeTrustedHostPort(raw string) (netguard.Target, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return netguard.Target{}, errors.New("host:port is required")
	}
	lower := strings.ToLower(trimmed)
	var (
		target netguard.Target
		err    error
	)
	switch {
	case strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://"):
		target, err = netguard.ParseHTTPTarget(trimmed)
	case strings.Contains(trimmed, "://") && !strings.HasPrefix(lower, "dns:///") && !strings.HasPrefix(lower, "passthrough:///"):
		return netguard.Target{}, fmt.Errorf("unsupported target scheme in %q", trimmed)
	default:
		target, err = netguard.ParseGRPCTarget(trimmed)
	}
	if err != nil {
		return netguard.Target{}, err
	}
	if strings.ContainsAny(target.Host(), " \t\r\n/") {
		return netguard.Target{}, fmt.Errorf("invalid host %q", target.Host())
	}
	_, port, splitErr := net.SplitHostPort(target.HostPort())
	if splitErr != nil || port == "" {
		return netguard.Target{}, fmt.Errorf("invalid host:port %q", trimmed)
	}
	p, pErr := strconv.Atoi(port)
	if pErr != nil || p < 1 || p > 65535 {
		return netguard.Target{}, fmt.Errorf("invalid port %q", port)
	}
	return target, nil
}

// RemoveTrustedRecipient revokes trust for (envName, hostPort).
func (s *Service) RemoveTrustedRecipient(envName, hostPort string) error {
	ws, err := s.currentWorkspace()
	if err != nil {
		return err
	}
	lb, err := ws.LoadLocalBindings()
	if err != nil {
		return err
	}
	lb.TrustedRecipients = slices.DeleteFunc(lb.TrustedRecipients, func(r domain.TrustedRecipient) bool {
		return r.Environment == envName && strings.EqualFold(r.HostPort, hostPort)
	})
	return ws.SaveLocalBindings(lb)
}

// SaveProxyConfig updates workspace and per-environment proxy settings in LocalBindings.
func (s *Service) SaveProxyConfig(proxy domain.ProxyConfig, envProxies map[string]domain.ProxyConfig) error {
	ws, err := s.currentWorkspace()
	if err != nil {
		return err
	}
	lb, err := ws.LoadLocalBindings()
	if err != nil {
		return err
	}
	lb.Proxy = proxy
	lb.EnvProxies = maps.Clone(envProxies)
	if err := ws.SaveLocalBindings(lb); err != nil {
		return err
	}
	s.clientPool.InvalidateAll()
	return nil
}

// SendRequest freezes a snapshot of collection, environment, variables, and schema,
// then executes the HTTP or unary gRPC call.
func (s *Service) SendRequest(ctx context.Context, req domain.ExecutionRequest) domain.ExecutionResponse {
	ws, err := s.currentWorkspace()
	if err != nil {
		return domain.ExecutionResponse{
			CallID:       req.CallID,
			Protocol:     req.Protocol,
			ErrorKind:    domain.ErrorKindValidation,
			ErrorMessage: err.Error(),
		}
	}
	if req.CallID == "" {
		req.CallID = storage.NewID("call")
	}

	wsID := ws.Meta().ID
	var col domain.Collection
	if req.CollectionID != "" {
		if loaded, lErr := ws.LoadCollection(req.CollectionID); lErr == nil {
			col = loaded
		}
	}

	// Enforce "needs review" confirmation unless user clicked "Send anyway" (§4.7).
	if req.VariantID != "" && !req.SendAnyway {
		for _, v := range col.Variants {
			if v.ID == req.VariantID && v.NeedsReview {
				return domain.ExecutionResponse{
					CallID:    req.CallID,
					Protocol:  req.Protocol,
					ErrorKind: domain.ErrorKindValidation,
					ErrorMessage: s.tr(
						"Variant requires review after contract update: ",
						"Вариант требует проверки после обновления контракта: ",
					) + strings.Join(v.ReviewReasons, "; "),
				}
			}
		}
	}

	var env domain.Environment
	if req.EnvironmentName != "" {
		loadedEnv, eErr := ws.LoadEnvironment(req.EnvironmentName)
		if eErr != nil {
			return domain.ExecutionResponse{
				CallID:       req.CallID,
				Protocol:     req.Protocol,
				ErrorKind:    domain.ErrorKindValidation,
				ErrorMessage: fmt.Sprintf("load environment %q: %v", req.EnvironmentName, eErr),
			}
		}
		env = loadedEnv
	} else {
		env.TLSProfile = domain.TLSProfileRef{Mode: domain.TLSModeSystem}
	}

	lb, err := ws.LoadLocalBindings()
	if err != nil {
		return domain.ExecutionResponse{
			CallID:       req.CallID,
			Protocol:     req.Protocol,
			ErrorKind:    domain.ErrorKindValidation,
			ErrorMessage: fmt.Sprintf("load local bindings: %v", err),
		}
	}

	baseVars, err := s.buildBaseVars(wsID, col, env, req.Variables)
	if err != nil {
		return domain.ExecutionResponse{
			CallID:       req.CallID,
			Protocol:     req.Protocol,
			ErrorKind:    domain.ErrorKindValidation,
			ErrorMessage: err.Error(),
		}
	}

	resp := s.engine.Execute(ctx, runner.RunContext{
		WorkspaceID:      wsID,
		Environment:      env,
		Bindings:         lb,
		BaseVars:         baseVars,
		DescriptorSetB64: col.DescriptorSetB64,
		Request:          req,
	})

	// Cache last response if enabled in settings (never login responses, §5).
	s.mu.RLock()
	storeResp := s.settings.StoreLastResponse
	s.mu.RUnlock()
	if storeResp && resp.ErrorKind != domain.ErrorKindTrustRequired {
		itemKey := req.VariantID
		if itemKey == "" {
			itemKey = req.ManualRequestID
		}
		if itemKey == "" {
			itemKey = req.OperationKey
		}
		if itemKey != "" {
			_ = s.cache.SaveLastResponse(wsID, itemKey, resp)
		}
	}

	return resp
}

// CancelRequest aborts an in-flight call by CallID.
func (s *Service) CancelRequest(callID string) bool {
	return s.engine.Cancel(callID)
}

// RefreshAuthToken forces a fresh auto-login token fetch for the specified environment, collection, and profile (§5).
func (s *Service) RefreshAuthToken(ctx context.Context, envName, colID, profileID string, allowLinkLocal bool) (*domain.TrustPrompt, error) {
	ws, err := s.currentWorkspace()
	if err != nil {
		return nil, err
	}
	env, err := ws.LoadEnvironment(envName)
	if err != nil {
		return nil, err
	}
	var col domain.Collection
	if colID != "" {
		if loaded, lErr := ws.LoadCollection(colID); lErr == nil {
			col = loaded
		}
	}
	lb, err := ws.LoadLocalBindings()
	if err != nil {
		return nil, err
	}
	baseVars, err := s.buildBaseVars(ws.Meta().ID, col, env, nil)
	if err != nil {
		return nil, err
	}
	_, err = s.authMgr.Resolve(ctx, auth.ResolveInput{
		WorkspaceID:    ws.Meta().ID,
		Environment:    env,
		CollectionID:   colID,
		ProfileID:      profileID,
		Protocol:       domain.ProtocolHTTP,
		Bindings:       lb,
		BaseVars:       baseVars,
		AllowLinkLocal: allowLinkLocal,
		ForceRefresh:   true,
	})
	if trustErr, ok := errors.AsType[*netguard.TrustRequiredError](err); ok {
		p := trustErr.Prompt
		return &p, err
	}
	return nil, err
}

// SaveDraft stores an unsaved request draft in os.UserCacheDir().
func (s *Service) SaveDraft(draft domain.Draft) error {
	ws, err := s.currentWorkspace()
	if err != nil {
		return err
	}
	draft.WorkspaceID = ws.Meta().ID
	return s.cache.SaveDraft(draft)
}

// DeleteDraft deletes a draft once saved or discarded.
func (s *Service) DeleteDraft(key string) error {
	ws, err := s.currentWorkspace()
	if err != nil {
		return err
	}
	return s.cache.DeleteDraft(ws.Meta().ID, key)
}

// LoadLastResponse retrieves the cached last response for a variant/request key.
func (s *Service) LoadLastResponse(itemKey string) (*domain.ExecutionResponse, error) {
	ws, err := s.currentWorkspace()
	if err != nil {
		return nil, err
	}
	return s.cache.LoadLastResponse(ws.Meta().ID, itemKey)
}

// PreviewExport builds and returns the pretty JSON preview of a portable export bundle (§6).
func (s *Service) PreviewExport(colID string, envNames []string) (string, error) {
	bundle, err := s.buildExportBundle(colID, envNames)
	if err != nil {
		return "", err
	}
	data, err := transfer.MarshalExportJSON(bundle)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// ExportToFile writes a portable export bundle to destPath with 0600 permissions.
func (s *Service) ExportToFile(colID string, envNames []string, destPath string) error {
	bundle, err := s.buildExportBundle(colID, envNames)
	if err != nil {
		return err
	}
	data, err := transfer.MarshalExportJSON(bundle)
	if err != nil {
		return err
	}
	return storage.WriteBytesAtomic(destPath, data)
}

// ImportFromFile parses and imports a portable export bundle from srcPath with zero network calls.
func (s *Service) ImportFromFile(srcPath string, strategy transfer.ConflictStrategy) (domain.ImportReport, error) {
	ws, err := s.currentWorkspace()
	if err != nil {
		return domain.ImportReport{}, err
	}
	data, err := os.ReadFile(srcPath)
	if err != nil {
		return domain.ImportReport{}, fmt.Errorf("read import file: %w", err)
	}
	bundle, err := transfer.ParseExportBundle(data)
	if err != nil {
		return domain.ImportReport{}, err
	}
	return transfer.ImportBundle(ws, s.secretStore, bundle, strategy)
}

func (s *Service) emit(name string, payload any) {
	s.mu.RLock()
	fn := s.onEvent
	s.mu.RUnlock()
	if fn != nil {
		fn(name, payload)
	}
}

func (s *Service) currentWorkspace() (*storage.Workspace, error) {
	s.mu.RLock()
	ws := s.ws
	s.mu.RUnlock()
	if ws == nil {
		return nil, errors.New("no workspace is currently open")
	}
	return ws, nil
}

func (s *Service) buildExportBundle(colID string, envNames []string) (domain.ExportBundle, error) {
	ws, err := s.currentWorkspace()
	if err != nil {
		return domain.ExportBundle{}, err
	}
	col, err := ws.LoadCollection(colID)
	if err != nil {
		return domain.ExportBundle{}, err
	}
	envs := make([]domain.Environment, 0, len(envNames))
	for _, name := range envNames {
		e, err := ws.LoadEnvironment(name)
		if err != nil {
			return domain.ExportBundle{}, fmt.Errorf("load environment %q: %w", name, err)
		}
		envs = append(envs, e)
	}
	return transfer.BuildExportBundle(col, envs)
}

// buildBaseVars merges variables in exact priority order:
// collection < environment < environment collection overrides < variant (§5),
// resolving secret values from the OS secret store.
func (s *Service) buildBaseVars(
	wsID string,
	col domain.Collection,
	env domain.Environment,
	variantVars []domain.Variable,
) (map[string]template.VarValue, error) {
	var colEnvVars []domain.Variable
	if col.ID != "" {
		colEnvVars = env.CollectionVars[col.ID]
	}
	merged := make(map[string]template.VarValue, len(col.Variables)+len(env.Variables)+len(colEnvVars)+len(variantVars))
	addLayer := func(list []domain.Variable, envName string) error {
		for _, v := range list {
			name := strings.TrimSpace(v.Name)
			if name == "" {
				continue
			}
			if v.Secret {
				if envName == "" {
					continue
				}
				val, err := s.secretStore.Get(wsID, envName, name)
				if err != nil {
					// Keep unresolved secret absent so referencing {{secret}} fails cleanly before network.
					continue
				}
				merged[name] = template.VarValue{Value: val, Secret: true}
			} else {
				// Sticky secret protection: don't let plain var downgrade an existing secret.
				if prev, ok := merged[name]; ok && prev.Secret {
					continue
				}
				merged[name] = template.VarValue{Value: v.Value, Secret: false}
			}
		}
		return nil
	}

	if err := addLayer(col.Variables, env.Name); err != nil {
		return nil, err
	}
	if err := addLayer(env.Variables, env.Name); err != nil {
		return nil, err
	}
	if err := addLayer(colEnvVars, env.Name); err != nil {
		return nil, err
	}
	if err := addLayer(variantVars, env.Name); err != nil {
		return nil, err
	}
	return merged, nil
}
