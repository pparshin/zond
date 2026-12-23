package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/zond-app/zond/internal/domain"
	"github.com/zond-app/zond/internal/importer"
	"github.com/zond-app/zond/internal/netguard"
	"github.com/zond-app/zond/internal/storage"
)

// AddProtoSource adds a local .proto source (files or directories + import roots) and runs initial sync.
func (s *Service) AddProtoSource(ctx context.Context, colID, name string, filePaths, importRoots []string) (domain.Collection, domain.SyncResult, error) {
	ws, err := s.currentWorkspace()
	if err != nil {
		return domain.Collection{}, domain.SyncResult{}, err
	}
	col, err := ws.LoadCollection(colID)
	if err != nil {
		return domain.Collection{}, domain.SyncResult{}, err
	}
	lb, err := ws.LoadLocalBindings()
	if err != nil {
		return domain.Collection{}, domain.SyncResult{}, err
	}

	src := domain.Source{
		ID:   storage.NewID("src"),
		Kind: domain.SourceKindProto,
		Name: name,
	}
	if src.Name == "" && len(filePaths) > 0 {
		src.Name = filepath.Base(filePaths[0])
	}

	for _, p := range filePaths {
		ref, isExt, bErr := ws.BindOrRelativizePath(p, &lb)
		if bErr != nil {
			return domain.Collection{}, domain.SyncResult{}, bErr
		}
		src.Files = append(src.Files, ref)
		src.HasExternalRef = src.HasExternalRef || isExt
	}
	for _, r := range importRoots {
		ref, isExt, bErr := ws.BindOrRelativizePath(r, &lb)
		if bErr != nil {
			return domain.Collection{}, domain.SyncResult{}, bErr
		}
		src.ImportRoots = append(src.ImportRoots, ref)
		src.HasExternalRef = src.HasExternalRef || isExt
	}
	if err := ws.SaveLocalBindings(lb); err != nil {
		return domain.Collection{}, domain.SyncResult{}, err
	}

	col.Sources = append(col.Sources, src)
	if _, err := ws.SaveCollection(col, col.Revision); err != nil {
		return domain.Collection{}, domain.SyncResult{}, err
	}
	return s.SyncSource(ctx, colID, src.ID, "", false, false)
}

// AddOpenAPIFileSource adds a local Swagger/OpenAPI file source and runs initial sync.
func (s *Service) AddOpenAPIFileSource(ctx context.Context, colID, name, filePath string) (domain.Collection, domain.SyncResult, error) {
	ws, err := s.currentWorkspace()
	if err != nil {
		return domain.Collection{}, domain.SyncResult{}, err
	}
	col, err := ws.LoadCollection(colID)
	if err != nil {
		return domain.Collection{}, domain.SyncResult{}, err
	}
	lb, err := ws.LoadLocalBindings()
	if err != nil {
		return domain.Collection{}, domain.SyncResult{}, err
	}

	ref, isExt, err := ws.BindOrRelativizePath(filePath, &lb)
	if err != nil {
		return domain.Collection{}, domain.SyncResult{}, err
	}
	if err := ws.SaveLocalBindings(lb); err != nil {
		return domain.Collection{}, domain.SyncResult{}, err
	}
	if name == "" {
		name = filepath.Base(filePath)
	}
	src := domain.Source{
		ID:             storage.NewID("src"),
		Kind:           domain.SourceKindOpenAPI,
		Name:           name,
		Files:          []string{ref},
		HasExternalRef: isExt,
	}
	col.Sources = append(col.Sources, src)
	if _, err := ws.SaveCollection(col, col.Revision); err != nil {
		return domain.Collection{}, domain.SyncResult{}, err
	}
	return s.SyncSource(ctx, colID, src.ID, "", false, false)
}

// AddOpenAPIURLSource adds a Swagger/OpenAPI URL source and runs initial sync with envName.
func (s *Service) AddOpenAPIURLSource(ctx context.Context, colID, name, urlTmpl, authProfileID, envName string, allowLinkLocal, allowExternalHost bool) (domain.Collection, domain.SyncResult, error) {
	ws, err := s.currentWorkspace()
	if err != nil {
		return domain.Collection{}, domain.SyncResult{}, err
	}
	col, err := ws.LoadCollection(colID)
	if err != nil {
		return domain.Collection{}, domain.SyncResult{}, err
	}
	if name == "" {
		name = urlTmpl
	}
	src := domain.Source{
		ID:            storage.NewID("src"),
		Kind:          domain.SourceKindOpenAPI,
		Name:          name,
		URL:           urlTmpl,
		AuthProfileID: authProfileID,
	}
	col.Sources = append(col.Sources, src)
	if _, err := ws.SaveCollection(col, col.Revision); err != nil {
		return domain.Collection{}, domain.SyncResult{}, err
	}
	return s.SyncSource(ctx, colID, src.ID, envName, allowLinkLocal, allowExternalHost)
}

// AddReflectionSource adds a gRPC Server Reflection source and optionally syncs immediately if envName is provided.
func (s *Service) AddReflectionSource(ctx context.Context, colID, name, targetTmpl, authProfileID, envName string, allowLinkLocal bool) (domain.Collection, domain.SyncResult, error) {
	ws, err := s.currentWorkspace()
	if err != nil {
		return domain.Collection{}, domain.SyncResult{}, err
	}
	col, err := ws.LoadCollection(colID)
	if err != nil {
		return domain.Collection{}, domain.SyncResult{}, err
	}
	if name == "" {
		name = targetTmpl
	}
	src := domain.Source{
		ID:            storage.NewID("src"),
		Kind:          domain.SourceKindReflection,
		Name:          name,
		Target:        targetTmpl,
		AuthProfileID: authProfileID,
	}
	col.Sources = append(col.Sources, src)
	saved, err := ws.SaveCollection(col, col.Revision)
	if err != nil {
		return domain.Collection{}, domain.SyncResult{}, err
	}
	if envName != "" {
		return s.SyncSource(ctx, colID, src.ID, envName, allowLinkLocal, false)
	}
	return saved, domain.SyncResult{SourceID: src.ID}, nil
}

// ProtoSourceConfig holds resolved host-side configuration of an existing proto source.
// Callers in desktop.Bridge must never forward raw paths directly to the WebView.
type ProtoSourceConfig struct {
	CollectionID string
	SourceID     string
	Name         string
	Files        []string
	ImportRoots  []string
	MissingFiles int
}

// InspectProtoSource loads an existing proto source's resolved file paths and import roots.
// Missing or unresolvable local bindings (e.g. after portable import) are skipped and counted
// in MissingFiles so the user can rebind them interactively.
func (s *Service) InspectProtoSource(colID, sourceID string) (ProtoSourceConfig, error) {
	ws, err := s.currentWorkspace()
	if err != nil {
		return ProtoSourceConfig{}, err
	}
	col, err := ws.LoadCollection(colID)
	if err != nil {
		return ProtoSourceConfig{}, err
	}
	lb, err := ws.LoadLocalBindings()
	if err != nil {
		return ProtoSourceConfig{}, err
	}

	var src *domain.Source
	for i := range col.Sources {
		if col.Sources[i].ID == sourceID {
			cp := col.Sources[i]
			src = &cp
			break
		}
	}
	if src == nil {
		return ProtoSourceConfig{}, fmt.Errorf("source %q not found", sourceID)
	}
	if src.Kind != domain.SourceKindProto {
		return ProtoSourceConfig{}, fmt.Errorf("source %q is %q, not proto", sourceID, src.Kind)
	}

	cfg := ProtoSourceConfig{
		CollectionID: colID,
		SourceID:     src.ID,
		Name:         src.Name,
	}
	for _, f := range src.Files {
		abs, rErr := ws.ResolvePath(f, lb)
		if rErr != nil {
			cfg.MissingFiles++
			continue
		}
		if _, statErr := os.Stat(abs); statErr != nil {
			cfg.MissingFiles++
			continue
		}
		cfg.Files = append(cfg.Files, abs)
	}
	for _, r := range src.ImportRoots {
		abs, rErr := ws.ResolvePath(r, lb)
		if rErr != nil {
			continue
		}
		if info, statErr := os.Stat(abs); statErr != nil || !info.IsDir() {
			continue
		}
		cfg.ImportRoots = append(cfg.ImportRoots, abs)
	}
	return cfg, nil
}

// UpdateProtoSource updates the name, local file paths, and import roots of an existing proto source and syncs it.
func (s *Service) UpdateProtoSource(ctx context.Context, colID, sourceID, name string, filePaths, importRoots []string) (domain.Collection, domain.SyncResult, error) {
	return s.updateSourceFiles(ctx, colID, sourceID, strings.TrimSpace(name), filePaths, importRoots)
}

// RebindSourceFiles updates local file paths & import roots for an imported source and syncs it.
func (s *Service) RebindSourceFiles(ctx context.Context, colID, sourceID string, filePaths, importRoots []string) (domain.Collection, domain.SyncResult, error) {
	return s.updateSourceFiles(ctx, colID, sourceID, "", filePaths, importRoots)
}

func (s *Service) updateSourceFiles(ctx context.Context, colID, sourceID, name string, filePaths, importRoots []string) (domain.Collection, domain.SyncResult, error) {
	ws, err := s.currentWorkspace()
	if err != nil {
		return domain.Collection{}, domain.SyncResult{}, err
	}
	col, err := ws.LoadCollection(colID)
	if err != nil {
		return domain.Collection{}, domain.SyncResult{}, err
	}
	lb, err := ws.LoadLocalBindings()
	if err != nil {
		return domain.Collection{}, domain.SyncResult{}, err
	}

	found := false
	for i := range col.Sources {
		if col.Sources[i].ID != sourceID {
			continue
		}
		found = true
		if name != "" {
			col.Sources[i].Name = name
		}
		col.Sources[i].Files = nil
		col.Sources[i].ImportRoots = nil
		col.Sources[i].HasExternalRef = false
		for _, p := range filePaths {
			ref, isExt, bErr := ws.BindOrRelativizePath(p, &lb)
			if bErr != nil {
				return domain.Collection{}, domain.SyncResult{}, bErr
			}
			col.Sources[i].Files = append(col.Sources[i].Files, ref)
			col.Sources[i].HasExternalRef = col.Sources[i].HasExternalRef || isExt
		}
		for _, r := range importRoots {
			ref, isExt, bErr := ws.BindOrRelativizePath(r, &lb)
			if bErr != nil {
				return domain.Collection{}, domain.SyncResult{}, bErr
			}
			col.Sources[i].ImportRoots = append(col.Sources[i].ImportRoots, ref)
			col.Sources[i].HasExternalRef = col.Sources[i].HasExternalRef || isExt
		}
		break
	}
	if !found {
		return domain.Collection{}, domain.SyncResult{}, fmt.Errorf("source %q not found", sourceID)
	}
	if err := ws.SaveLocalBindings(lb); err != nil {
		return domain.Collection{}, domain.SyncResult{}, err
	}
	if _, err := ws.SaveCollection(col, col.Revision); err != nil {
		return domain.Collection{}, domain.SyncResult{}, err
	}
	return s.SyncSource(ctx, colID, sourceID, "", false, false)
}

// DeleteSource removes a connected source together with its operations, associated variants,
// archived entries, and stale protobuf descriptors from a collection.
func (s *Service) DeleteSource(colID, sourceID string) (domain.Collection, error) {
	ws, err := s.currentWorkspace()
	if err != nil {
		return domain.Collection{}, err
	}
	wsID := ws.Meta().ID

	for range 3 {
		col, loadErr := ws.LoadCollection(colID)
		if loadErr != nil {
			return domain.Collection{}, loadErr
		}
		updated, removedDraftKeys, found := importer.RemoveSource(col, sourceID)
		if !found {
			return domain.Collection{}, fmt.Errorf("source %q not found", sourceID)
		}
		saved, saveErr := ws.SaveCollection(updated, col.Revision)
		if saveErr == nil {
			for _, key := range removedDraftKeys {
				_ = s.cache.DeleteDraft(wsID, key)
			}
			prefix := colID + "|" + sourceID + "|"
			s.mu.Lock()
			for k := range s.reflectionLoadedKey {
				if strings.HasPrefix(k, prefix) {
					delete(s.reflectionLoadedKey, k)
				}
			}
			s.mu.Unlock()
			return saved, nil
		}
		if !errors.Is(saveErr, storage.ErrRevisionConflict) {
			return domain.Collection{}, saveErr
		}
	}

	return domain.Collection{}, storage.ErrRevisionConflict
}

// RebindArchivedVariant moves an archived variant onto a live operation.
func (s *Service) RebindArchivedVariant(colID, archivedOpKey, variantID, targetOpKey string) (domain.Collection, error) {
	ws, err := s.currentWorkspace()
	if err != nil {
		return domain.Collection{}, err
	}
	col, err := ws.LoadCollection(colID)
	if err != nil {
		return domain.Collection{}, err
	}
	updated, err := importer.RebindArchivedVariant(col, archivedOpKey, variantID, targetOpKey)
	if err != nil {
		return domain.Collection{}, err
	}
	return ws.SaveCollection(updated, col.Revision)
}

// SyncSource compiles/fetches a single source in isolation and atomically merges the new catalog.
// On parse/network error, the last working snapshot is preserved and the source is marked Stale (§4.5, §4.8).
func (s *Service) SyncSource(
	ctx context.Context,
	colID, sourceID, envName string,
	allowLinkLocal, allowExternalHost bool,
) (domain.Collection, domain.SyncResult, error) {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.Settings().RequestTimeout())
		defer cancel()
	}

	ws, err := s.currentWorkspace()
	if err != nil {
		return domain.Collection{}, domain.SyncResult{}, err
	}
	col, err := ws.LoadCollection(colID)
	if err != nil {
		return domain.Collection{}, domain.SyncResult{}, err
	}
	var src *domain.Source
	for i := range col.Sources {
		if col.Sources[i].ID == sourceID {
			cp := col.Sources[i]
			src = &cp
			break
		}
	}
	if src == nil {
		return domain.Collection{}, domain.SyncResult{}, fmt.Errorf("source %q not found", sourceID)
	}

	lb, err := ws.LoadLocalBindings()
	if err != nil {
		return domain.Collection{}, domain.SyncResult{}, err
	}

	var env domain.Environment
	if envName != "" {
		if loadedEnv, eErr := ws.LoadEnvironment(envName); eErr == nil {
			env = loadedEnv
		}
	}
	if env.TLSProfile.Mode == "" {
		env.TLSProfile = domain.TLSProfileRef{Mode: domain.TLSModeSystem}
	}

	wsID := ws.Meta().ID
	var snap importer.ImportSnapshot
	var schemaOrigin string
	var syncErr error

	switch src.Kind {
	case domain.SourceKindProto:
		files, roots, rErr := resolveSourcePaths(ws, *src, lb)
		if rErr != nil {
			syncErr = rErr
		} else {
			snap, syncErr = importer.ImportProtoFiles(ctx, src.ID, files, roots)
			schemaOrigin = s.tr("proto files, ", "proto файлы, ") + time.Now().Format("15:04")
		}

	case domain.SourceKindOpenAPI:
		switch {
		case src.URL != "":
			baseVars, vErr := s.buildBaseVars(wsID, col, env, nil)
			if vErr != nil {
				syncErr = vErr
			} else {
				authProfileID := effectiveAuthProfileID(env, col.ID, src.AuthProfileID)
				snap, syncErr = importer.ImportOpenAPIURL(ctx, importer.OpenAPIURLInput{
					WorkspaceID:       wsID,
					SourceID:          src.ID,
					URLTemplate:       src.URL,
					Environment:       env,
					AuthProfileID:     authProfileID,
					Bindings:          lb,
					BaseVars:          baseVars,
					AllowLinkLocal:    allowLinkLocal,
					AllowExternalHost: allowExternalHost,
					PrevETag:          src.ETag,
					PrevLastModified:  src.LastModified,
					SecretStore:       s.secretStore,
					ClientPool:        s.clientPool,
					AuthManager:       s.authMgr,
				})
				originLabel := envName
				if originLabel == "" {
					originLabel = "URL"
				}
				schemaOrigin = fmt.Sprintf(s.tr("fetched from %s, %s", "получена с %s, %s"), originLabel, time.Now().Format("15:04"))
			}
		case len(src.Files) > 0:
			absFile, rErr := ws.ResolvePath(src.Files[0], lb)
			if rErr != nil {
				syncErr = rErr
			} else {
				snap, syncErr = importer.ImportOpenAPIFile(ctx, src.ID, absFile, ws.Dir())
				schemaOrigin = s.tr("OpenAPI file, ", "OpenAPI файл, ") + time.Now().Format("15:04")
			}
		default:
			syncErr = errors.New("OpenAPI source has neither file nor URL")
		}

	case domain.SourceKindReflection:
		baseVars, vErr := s.buildBaseVars(wsID, col, env, nil)
		if vErr != nil {
			syncErr = vErr
		} else {
			authProfileID := effectiveAuthProfileID(env, col.ID, src.AuthProfileID)
			snap, syncErr = importer.ImportGRPCReflection(ctx, importer.ReflectionInput{
				WorkspaceID:    wsID,
				SourceID:       src.ID,
				TargetTemplate: src.Target,
				Environment:    env,
				AuthProfileID:  authProfileID,
				Bindings:       lb,
				BaseVars:       baseVars,
				AllowLinkLocal: allowLinkLocal,
				SecretStore:    s.secretStore,
				AuthManager:    s.authMgr,
			})
			originLabel := envName
			if originLabel == "" {
				originLabel = src.Target
			}
			schemaOrigin = fmt.Sprintf(s.tr("fetched from %s, %s", "получена с %s, %s"), originLabel, time.Now().Format("15:04"))
			if syncErr == nil {
				_ = s.cache.SaveReflectionCache(wsID, storage.ReflectionCacheEntry{
					Target:           colID + "|" + src.Target,
					Environment:      envName,
					AuthProfileID:    authProfileID,
					ContentHash:      snap.ContentHash,
					DescriptorSetB64: snap.DescriptorSetB64,
					FetchedAt:        time.Now().UTC(),
				})
				s.mu.Lock()
				s.reflectionLoadedKey[colID+"|"+src.ID+"|"+envName] = snap.ContentHash
				s.mu.Unlock()
			}
		}

	default:
		syncErr = fmt.Errorf("unsupported source kind %q", src.Kind)
	}

	if syncErr != nil {
		// Preserve last working snapshot, mark source Stale and store error (§4.5).
		updated, _ := s.markSourceStale(ws, colID, sourceID, syncErr.Error())
		res := domain.SyncResult{
			SourceID: sourceID,
			Error:    syncErr.Error(),
		}
		if trustErr, ok := errors.AsType[*netguard.TrustRequiredError](syncErr); ok {
			p := trustErr.Prompt
			res.TrustPrompt = &p
		}
		return updated, res, syncErr
	}

	// Atomically merge with revision retry in case user saved a variant while compiling (§4.8).
	for range 3 {
		latest, loadErr := ws.LoadCollection(colID)
		if loadErr != nil {
			return domain.Collection{}, domain.SyncResult{}, loadErr
		}
		if !hasSource(latest.Sources, sourceID) {
			return latest, domain.SyncResult{SourceID: sourceID}, fmt.Errorf("source %q not found", sourceID)
		}
		merged, syncRes := importer.MergeCatalog(latest, sourceID, snap, schemaOrigin)
		if !syncRes.Changed && !src.Stale {
			return latest, syncRes, nil
		}
		saved, saveErr := ws.SaveCollection(merged, latest.Revision)
		if saveErr == nil {
			return saved, syncRes, nil
		}
		if !errors.Is(saveErr, storage.ErrRevisionConflict) {
			return domain.Collection{}, domain.SyncResult{}, saveErr
		}
	}

	return domain.Collection{}, domain.SyncResult{}, storage.ErrRevisionConflict
}

// EnsureReflectionForEnv implements §4.3: auto-loads gRPC Reflection schema when selecting
// an environment if no cache exists or the collection has not been refreshed this session.
// Returns any schema mismatch alerts or sync results.
func (s *Service) EnsureReflectionForEnv(ctx context.Context, colID, envName string) ([]domain.SyncResult, error) {
	ws, err := s.currentWorkspace()
	if err != nil {
		return nil, err
	}
	col, err := ws.LoadCollection(colID)
	if err != nil {
		return nil, err
	}
	var env domain.Environment
	if envName != "" {
		if loadedEnv, eErr := ws.LoadEnvironment(envName); eErr == nil {
			env = loadedEnv
		}
	}
	wsID := ws.Meta().ID

	var results []domain.SyncResult
	for _, src := range col.Sources {
		if src.Kind != domain.SourceKindReflection {
			continue
		}
		sessKey := colID + "|" + src.ID + "|" + envName
		s.mu.RLock()
		_, alreadyLoaded := s.reflectionLoadedKey[sessKey]
		s.mu.RUnlock()

		authProfileID := effectiveAuthProfileID(env, col.ID, src.AuthProfileID)
		cached, _ := s.cache.LoadReflectionCache(wsID, colID+"|"+src.Target, envName, authProfileID)
		if cached != nil && alreadyLoaded {
			// Check if cached env schema differs from current collection schema.
			if src.ContentHash != "" && cached.ContentHash != src.ContentHash {
				results = append(results, domain.SyncResult{
					SourceID: src.ID,
					Changed:  true,
					SchemaOrigin: fmt.Sprintf(s.tr(
						"schema on %s differs from current — click Refresh",
						"схема на %s отличается от текущей — нажмите Обновить",
					), envName),
				})
			}
			continue
		}

		// Auto-load on first selection in session or missing cache.
		_, res, syncErr := s.SyncSource(ctx, colID, src.ID, envName, false, false)
		if syncErr != nil {
			res.Error = syncErr.Error()
		}
		results = append(results, res)
	}
	return results, nil
}

func (s *Service) markSourceStale(ws *storage.Workspace, colID, sourceID, errMsg string) (domain.Collection, error) {
	if ws.ReadOnly() {
		return ws.LoadCollection(colID)
	}
	col, err := ws.LoadCollection(colID)
	if err != nil {
		return domain.Collection{}, err
	}
	found := false
	for i := range col.Sources {
		if col.Sources[i].ID == sourceID {
			col.Sources[i].Stale = true
			col.Sources[i].LastSyncError = errMsg
			found = true
			break
		}
	}
	if !found {
		return col, nil
	}
	return ws.SaveCollection(col, col.Revision)
}

func hasSource(sources []domain.Source, sourceID string) bool {
	for i := range sources {
		if sources[i].ID == sourceID {
			return true
		}
	}
	return false
}

func effectiveAuthProfileID(env domain.Environment, colID, overrideID string) string {
	if id := strings.TrimSpace(overrideID); id != "" {
		return id
	}
	if colID != "" {
		return strings.TrimSpace(env.CollectionAuth[colID])
	}
	return ""
}

func resolveSourcePaths(ws *storage.Workspace, src domain.Source, lb domain.LocalBindings) (files, roots []string, err error) {
	files = make([]string, 0, len(src.Files))
	for _, f := range src.Files {
		abs, rErr := ws.ResolvePath(f, lb)
		if rErr != nil {
			return nil, nil, rErr
		}
		files = append(files, abs)
	}
	roots = make([]string, 0, len(src.ImportRoots))
	for _, r := range src.ImportRoots {
		abs, rErr := ws.ResolvePath(r, lb)
		if rErr != nil {
			return nil, nil, rErr
		}
		roots = append(roots, abs)
	}
	return files, roots, nil
}

// startPolling starts the background file-watcher poller (§4.1 & §6).
// Only local files and workspace JSON files are polled; URL and Reflection sources are NEVER polled.
func (s *Service) startPolling() {
	s.mu.Lock()
	interval := time.Duration(s.settings.PollIntervalSeconds) * time.Second
	if interval <= 0 {
		interval = 5 * time.Second
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.pollCancel = cancel
	s.pollWG.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.pollWG.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.pollOnce(ctx)
			}
		}
	}()
}

func (s *Service) stopPolling() {
	s.mu.Lock()
	cancel := s.pollCancel
	s.pollCancel = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
		s.pollWG.Wait()
	}
}

func (s *Service) pollOnce(ctx context.Context) {
	ws, err := s.currentWorkspace()
	if err != nil {
		return
	}

	// 1. Check external workspace file changes (e.g. git pull).
	if changedFiles, err := ws.DetectExternalChanges(); err == nil && len(changedFiles) > 0 {
		s.emit("workspace:external-change", map[string]any{
			"files": changedFiles,
		})
	}

	if ws.ReadOnly() {
		return
	}

	// 2. Check local file sources (proto & OpenAPI files only; never URL/Reflection!).
	cols, err := ws.ListCollections()
	if err != nil {
		return
	}
	lb, err := ws.LoadLocalBindings()
	if err != nil {
		return
	}

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(2)

	for _, col := range cols {
		for _, src := range col.Sources {
			if src.Kind == domain.SourceKindReflection || (src.Kind == domain.SourceKindOpenAPI && src.URL != "") {
				continue
			}
			colID := col.ID
			srcCopy := src
			g.Go(func() error {
				dirPaths := make([]string, 0, len(srcCopy.Files))
				for _, f := range srcCopy.Files {
					if abs, rErr := ws.ResolvePath(f, lb); rErr == nil {
						dirPaths = append(dirPaths, abs)
					}
				}
				changed, _ := importer.SourceFilesChanged(srcCopy.TrackedFiles, dirPaths)
				if !changed && !srcCopy.Stale {
					return nil
				}
				_, syncRes, syncErr := s.SyncSource(gctx, colID, srcCopy.ID, "", false, false)
				if syncErr != nil {
					s.emit("source:sync-error", map[string]any{
						"collectionId": colID,
						"sourceId":     srcCopy.ID,
						"error":        syncErr.Error(),
					})
					return nil //nolint:nilerr // emit sync error without canceling sibling sources
				}
				if syncRes.Changed {
					s.emit("source:synced", map[string]any{
						"collectionId": colID,
						"result":       syncRes,
					})
				}
				return nil
			})
		}
	}
	_ = g.Wait()
}
