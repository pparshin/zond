package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/zond-app/zond/internal/domain"
)

type fileFingerprint struct {
	size      int64
	modUnixNS int64
	sha256    string
}

// Workspace manages a single open Zond workspace directory on disk.
type Workspace struct {
	mu           sync.RWMutex
	dir          string
	configDir    string
	meta         domain.WorkspaceMeta
	readOnly     bool
	lock         *FileLock
	fingerprints map[string]fileFingerprint
}

// OpenWorkspace opens or initializes a workspace directory.
// If another process holds the flock, the workspace opens in read-only mode.
func OpenWorkspace(dir, configDir string) (*Workspace, error) {
	return openWorkspace(dir, "", configDir)
}

// CreateWorkspace initializes a brand-new workspace in dir with the given display name.
// It fails with ErrAlreadyExists if dir already contains zond.json.
func CreateWorkspace(dir, name, configDir string) (*Workspace, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("workspace name is empty")
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace path: %w", err)
	}
	if _, err := os.Stat(filepath.Join(absDir, "zond.json")); err == nil {
		return nil, fmt.Errorf("%w: workspace already exists in %s", ErrAlreadyExists, absDir)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("check workspace dir: %w", err)
	}
	return openWorkspace(absDir, name, configDir)
}

// ReadWorkspaceMeta reads zond.json from dir without acquiring a lock or creating files.
func ReadWorkspaceMeta(dir string) (domain.WorkspaceMeta, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return domain.WorkspaceMeta{}, fmt.Errorf("resolve workspace path: %w", err)
	}
	var meta domain.WorkspaceMeta
	if _, err := ReadJSONFile(filepath.Join(absDir, "zond.json"), &meta); err != nil {
		return domain.WorkspaceMeta{}, err
	}
	if meta.SchemaVersion > domain.SchemaVersion {
		return domain.WorkspaceMeta{}, fmt.Errorf("unsupported workspace schemaVersion %d", meta.SchemaVersion)
	}
	if meta.Name == "" {
		meta.Name = filepath.Base(absDir)
	}
	return meta, nil
}

func openWorkspace(dir, initialName, configDir string) (*Workspace, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace path: %w", err)
	}
	if err := os.MkdirAll(absDir, 0o700); err != nil {
		return nil, fmt.Errorf("ensure workspace dir: %w", err)
	}
	lock, readOnly, err := AcquireWorkspaceLock(absDir)
	if err != nil {
		return nil, err
	}

	ws := &Workspace{
		dir:          absDir,
		configDir:    configDir,
		readOnly:     readOnly,
		lock:         lock,
		fingerprints: make(map[string]fileFingerprint),
	}

	metaPath := filepath.Join(absDir, "zond.json")
	var meta domain.WorkspaceMeta
	data, err := ReadJSONFile(metaPath, &meta)
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			_ = lock.Release()
			return nil, err
		}
		wsName := strings.TrimSpace(initialName)
		if wsName == "" {
			wsName = filepath.Base(absDir)
		}
		meta = domain.WorkspaceMeta{
			SchemaVersion: domain.SchemaVersion,
			ID:            NewID("ws"),
			Name:          wsName,
			Collections:   []domain.CollectionRef{},
		}
		if !readOnly {
			if err := os.MkdirAll(filepath.Join(absDir, "collections"), 0o700); err != nil {
				_ = lock.Release()
				return nil, fmt.Errorf("create collections dir: %w", err)
			}
			if err := os.MkdirAll(filepath.Join(absDir, "environments"), 0o700); err != nil {
				_ = lock.Release()
				return nil, fmt.Errorf("create environments dir: %w", err)
			}
			if err := WriteJSONAtomic(metaPath, meta); err != nil {
				_ = lock.Release()
				return nil, fmt.Errorf("write zond.json: %w", err)
			}
			if raw, rErr := os.ReadFile(metaPath); rErr == nil {
				ws.recordFingerprintLocked(metaPath, raw)
			}
		}
	} else {
		if meta.SchemaVersion > domain.SchemaVersion {
			_ = lock.Release()
			return nil, fmt.Errorf("unsupported workspace schemaVersion %d", meta.SchemaVersion)
		}
		if meta.ID == "" {
			meta.ID = NewID("ws")
		}
		ws.recordFingerprintLocked(metaPath, data)
	}

	ws.meta = meta
	return ws, nil
}

// Close releases the workspace flock.
func (w *Workspace) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.lock == nil {
		return nil
	}
	err := w.lock.Release()
	w.lock = nil
	return err
}

// Dir returns the absolute path of the workspace directory.
func (w *Workspace) Dir() string {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.dir
}

// Meta returns a copy of WorkspaceMeta.
func (w *Workspace) Meta() domain.WorkspaceMeta {
	w.mu.RLock()
	defer w.mu.RUnlock()
	cp := w.meta
	cp.Collections = slices.Clone(w.meta.Collections)
	return cp
}

// ReadOnly reports whether the workspace was opened without the exclusive lock.
func (w *Workspace) ReadOnly() bool {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.readOnly
}

// Rename updates the workspace display name in zond.json.
func (w *Workspace) Rename(newName string) (domain.WorkspaceMeta, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.readOnly {
		return domain.WorkspaceMeta{}, ErrReadOnly
	}
	newName = strings.TrimSpace(newName)
	if newName == "" {
		return domain.WorkspaceMeta{}, errors.New("workspace name is empty")
	}
	w.meta.Name = newName
	if err := w.saveMetaLocked(); err != nil {
		return domain.WorkspaceMeta{}, err
	}
	cp := w.meta
	cp.Collections = slices.Clone(w.meta.Collections)
	return cp, nil
}

// DeleteLocalBindings removes the machine-local bindings file for workspaceID.
func DeleteLocalBindings(configDir, workspaceID string) error {
	if err := ValidateID(workspaceID); err != nil {
		return err
	}
	path := filepath.Join(configDir, "bindings", workspaceID+".json")
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove local bindings: %w", err)
	}
	return nil
}

// RemoveWorkspaceFiles safely deletes Zond workspace files from dir.
// For managed workspaces (under ~/.zond), the entire workspace directory is removed.
// For external directories, the directory itself is removed only if it contains exclusively
// Zond workspace entries; otherwise only Zond-owned files/folders are removed so unrelated
// files (such as Git repositories or source code) are never touched.
func RemoveWorkspaceFiles(dir string, managed bool) error {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("resolve workspace path: %w", err)
	}
	if filepath.Dir(absDir) == absDir {
		return errors.New("refusing to remove filesystem root")
	}
	if _, err := os.Stat(filepath.Join(absDir, "zond.json")); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat workspace zond.json: %w", err)
	}
	if managed {
		if err := os.RemoveAll(absDir); err != nil {
			return fmt.Errorf("remove workspace dir: %w", err)
		}
		return nil
	}

	entries, err := os.ReadDir(absDir)
	if err != nil {
		return fmt.Errorf("read workspace dir: %w", err)
	}
	onlyZond := true
	for _, e := range entries {
		switch e.Name() {
		case "zond.json", "collections", "environments", ".zond.lock", ".backups", ".DS_Store", "Thumbs.db", "desktop.ini":
		default:
			onlyZond = false
		}
	}
	if onlyZond {
		if err := os.RemoveAll(absDir); err != nil {
			return fmt.Errorf("remove workspace dir: %w", err)
		}
		return nil
	}

	var errs []error
	for _, name := range []string{"zond.json", "collections", "environments", ".zond.lock", ".backups"} {
		if err := os.RemoveAll(filepath.Join(absDir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("remove %s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

// ListCollections loads all collections referenced in zond.json or present in collections/.
func (w *Workspace) ListCollections() ([]domain.Collection, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	seen := make(map[string]struct{}, len(w.meta.Collections))
	ids := make([]string, 0, len(w.meta.Collections))
	for _, ref := range w.meta.Collections {
		if ValidateID(ref.ID) == nil {
			seen[ref.ID] = struct{}{}
			ids = append(ids, ref.ID)
		}
	}

	colDir := filepath.Join(w.dir, "collections")
	entries, err := os.ReadDir(colDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read collections dir: %w", err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".json")
		if ValidateID(id) != nil {
			continue
		}
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}

	cols := make([]domain.Collection, 0, len(ids))
	for _, id := range ids {
		c, err := w.loadCollectionLocked(id)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				continue
			}
			return nil, err
		}
		cols = append(cols, c)
	}
	return cols, nil
}

// LoadCollection loads a single collection by ID.
func (w *Workspace) LoadCollection(id string) (domain.Collection, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.loadCollectionLocked(id)
}

func (w *Workspace) loadCollectionLocked(id string) (domain.Collection, error) {
	if err := ValidateID(id); err != nil {
		return domain.Collection{}, err
	}
	path := filepath.Join(w.dir, "collections", id+".json")
	var col domain.Collection
	data, err := ReadJSONFile(path, &col)
	if err != nil {
		return domain.Collection{}, err
	}
	if col.SchemaVersion > domain.SchemaVersion {
		return domain.Collection{}, fmt.Errorf("unsupported collection schemaVersion %d", col.SchemaVersion)
	}
	if col.ID == "" {
		col.ID = id
	}
	w.recordFingerprintLocked(path, data)
	return col, nil
}

// SaveCollection atomically saves a collection, enforcing read-only mode, revision check,
// and stripping secret variable values before writing.
// If expectedRevision >= 0 and an existing collection has a different revision, ErrRevisionConflict is returned.
func (w *Workspace) SaveCollection(col domain.Collection, expectedRevision int64) (domain.Collection, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.readOnly {
		return domain.Collection{}, ErrReadOnly
	}
	if col.ID == "" {
		col.ID = NewID("col")
	}
	if err := ValidateID(col.ID); err != nil {
		return domain.Collection{}, err
	}

	path := filepath.Join(w.dir, "collections", col.ID+".json")
	if expectedRevision >= 0 {
		var existing domain.Collection
		if _, err := ReadJSONFile(path, &existing); err == nil {
			if existing.Revision != expectedRevision {
				return domain.Collection{}, fmt.Errorf("%w: expected %d, actual %d", ErrRevisionConflict, expectedRevision, existing.Revision)
			}
		}
	}

	col.SchemaVersion = domain.SchemaVersion
	col.Revision++
	sanitizeCollectionSecrets(&col)

	data, err := json.MarshalIndent(col, "", "  ")
	if err != nil {
		return domain.Collection{}, fmt.Errorf("marshal collection: %w", err)
	}
	data = append(data, '\n')
	if err := WriteBytesAtomic(path, data); err != nil {
		return domain.Collection{}, err
	}
	w.recordFingerprintLocked(path, data)

	updated := false
	for i := range w.meta.Collections {
		if w.meta.Collections[i].ID == col.ID {
			w.meta.Collections[i].Name = col.Name
			updated = true
			break
		}
	}
	if !updated {
		w.meta.Collections = append(w.meta.Collections, domain.CollectionRef{
			ID:   col.ID,
			Name: col.Name,
		})
	}
	if err := w.saveMetaLocked(); err != nil {
		return domain.Collection{}, err
	}
	return col, nil
}

// DeleteCollection removes a collection file and updates zond.json.
func (w *Workspace) DeleteCollection(id string) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.readOnly {
		return ErrReadOnly
	}
	if err := ValidateID(id); err != nil {
		return err
	}
	path := filepath.Join(w.dir, "collections", id+".json")
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove collection: %w", err)
	}
	delete(w.fingerprints, path)
	w.meta.Collections = slices.DeleteFunc(w.meta.Collections, func(r domain.CollectionRef) bool {
		return r.ID == id
	})
	return w.saveMetaLocked()
}

// BackupCollection copies an existing collection file to a backup file before replacement.
func (w *Workspace) BackupCollection(id string) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.readOnly {
		return "", ErrReadOnly
	}
	if err := ValidateID(id); err != nil {
		return "", err
	}
	src := filepath.Join(w.dir, "collections", id+".json")
	data, err := os.ReadFile(src)
	if err != nil {
		return "", fmt.Errorf("read collection for backup: %w", err)
	}
	backupDir := filepath.Join(w.dir, ".backups")
	backupPath := filepath.Join(backupDir, fmt.Sprintf("%s-%s.json", id, NewID("bak")))
	if err := WriteBytesAtomic(backupPath, data); err != nil {
		return "", err
	}
	return backupPath, nil
}

// ListEnvironments loads all environments from <workspace>/environments/*.json.
func (w *Workspace) ListEnvironments() ([]domain.Environment, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	envDir := filepath.Join(w.dir, "environments")
	entries, err := os.ReadDir(envDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read environments dir: %w", err)
	}

	envs := make([]domain.Environment, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		name := strings.TrimSuffix(e.Name(), ".json")
		if ValidateID(name) != nil {
			continue
		}
		env, err := w.loadEnvironmentLocked(name)
		if err != nil {
			return nil, err
		}
		envs = append(envs, env)
	}
	return envs, nil
}

// LoadEnvironment loads an environment by name.
func (w *Workspace) LoadEnvironment(name string) (domain.Environment, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.loadEnvironmentLocked(name)
}

func (w *Workspace) loadEnvironmentLocked(name string) (domain.Environment, error) {
	if err := ValidateID(name); err != nil {
		return domain.Environment{}, err
	}
	path := filepath.Join(w.dir, "environments", name+".json")
	var env domain.Environment
	data, err := ReadJSONFile(path, &env)
	if err != nil {
		return domain.Environment{}, err
	}
	if env.SchemaVersion > domain.SchemaVersion {
		return domain.Environment{}, fmt.Errorf("unsupported environment schemaVersion %d", env.SchemaVersion)
	}
	if env.Name == "" {
		env.Name = name
	}
	if env.TLSProfile.Mode == "" {
		env.TLSProfile.Mode = domain.TLSModeSystem
	}
	w.recordFingerprintLocked(path, data)
	return env, nil
}

// SaveEnvironment saves an environment to <workspace>/environments/<name>.json,
// stripping secret variable values.
func (w *Workspace) SaveEnvironment(env domain.Environment) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.readOnly {
		return ErrReadOnly
	}
	if err := ValidateID(env.Name); err != nil {
		return err
	}
	env.SchemaVersion = domain.SchemaVersion
	if env.TLSProfile.Mode == "" {
		env.TLSProfile.Mode = domain.TLSModeSystem
	}
	env.Variables = stripSecretValues(env.Variables)
	env.CollectionVars = sanitizeCollectionVars(env.CollectionVars)
	env.CollectionAuth = sanitizeCollectionAuth(env.CollectionAuth, env.AuthProfiles)

	path := filepath.Join(w.dir, "environments", env.Name+".json")
	data, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal environment: %w", err)
	}
	data = append(data, '\n')
	if err := WriteBytesAtomic(path, data); err != nil {
		return err
	}
	w.recordFingerprintLocked(path, data)
	return nil
}

// DeleteEnvironment removes an environment JSON file.
func (w *Workspace) DeleteEnvironment(name string) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.readOnly {
		return ErrReadOnly
	}
	if err := ValidateID(name); err != nil {
		return err
	}
	path := filepath.Join(w.dir, "environments", name+".json")
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove environment: %w", err)
	}
	delete(w.fingerprints, path)
	return nil
}

// RenameEnvironment atomically renames an environment JSON file, supporting
// case-only renames on case-insensitive filesystems and rejecting collisions.
func (w *Workspace) RenameEnvironment(oldName, newName string) (domain.Environment, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.readOnly {
		return domain.Environment{}, ErrReadOnly
	}
	if err := ValidateID(oldName); err != nil {
		return domain.Environment{}, err
	}
	if err := ValidateID(newName); err != nil {
		return domain.Environment{}, err
	}

	env, err := w.loadEnvironmentLocked(oldName)
	if err != nil {
		return domain.Environment{}, err
	}
	if oldName == newName {
		return env, nil
	}

	envDir := filepath.Join(w.dir, "environments")
	entries, err := os.ReadDir(envDir)
	if err != nil {
		return domain.Environment{}, fmt.Errorf("read environments dir: %w", err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		existing := strings.TrimSuffix(e.Name(), ".json")
		if existing == oldName {
			continue
		}
		if strings.EqualFold(existing, newName) {
			return domain.Environment{}, fmt.Errorf("%w: environment %q", ErrAlreadyExists, newName)
		}
	}

	env.Name = newName
	env.SchemaVersion = domain.SchemaVersion
	if env.TLSProfile.Mode == "" {
		env.TLSProfile.Mode = domain.TLSModeSystem
	}
	env.Variables = stripSecretValues(env.Variables)
	env.CollectionVars = sanitizeCollectionVars(env.CollectionVars)
	env.CollectionAuth = sanitizeCollectionAuth(env.CollectionAuth, env.AuthProfiles)

	data, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return domain.Environment{}, fmt.Errorf("marshal environment: %w", err)
	}
	data = append(data, '\n')

	oldPath := filepath.Join(envDir, oldName+".json")
	newPath := filepath.Join(envDir, newName+".json")

	if strings.EqualFold(oldName, newName) {
		if err := os.Rename(oldPath, newPath); err != nil {
			return domain.Environment{}, fmt.Errorf("rename environment file: %w", err)
		}
		if err := WriteBytesAtomic(newPath, data); err != nil {
			return domain.Environment{}, err
		}
	} else {
		if err := WriteBytesAtomic(newPath, data); err != nil {
			return domain.Environment{}, err
		}
		if err := os.Remove(oldPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return domain.Environment{}, fmt.Errorf("remove old environment: %w", err)
		}
	}

	delete(w.fingerprints, oldPath)
	w.recordFingerprintLocked(newPath, data)
	return env, nil
}

// LoadLocalBindings reads machine-local bindings from os.UserConfigDir()/zond/bindings/<wsID>.json.
func (w *Workspace) LoadLocalBindings() (domain.LocalBindings, error) {
	w.mu.RLock()
	wsID := w.meta.ID
	cfgDir := w.configDir
	w.mu.RUnlock()

	lb := domain.LocalBindings{
		SchemaVersion: domain.SchemaVersion,
		WorkspaceID:   wsID,
		FilePaths:     make(map[string]string),
		EnvProxies:    make(map[string]domain.ProxyConfig),
	}
	path := filepath.Join(cfgDir, "bindings", wsID+".json")
	if _, err := ReadJSONFile(path, &lb); err != nil {
		if errors.Is(err, ErrNotFound) {
			return lb, nil
		}
		return lb, err
	}
	if lb.FilePaths == nil {
		lb.FilePaths = make(map[string]string)
	}
	if lb.EnvProxies == nil {
		lb.EnvProxies = make(map[string]domain.ProxyConfig)
	}
	lb.WorkspaceID = wsID
	return lb, nil
}

// SaveLocalBindings atomically saves local bindings with 0600 permissions.
func (w *Workspace) SaveLocalBindings(lb domain.LocalBindings) error {
	w.mu.RLock()
	wsID := w.meta.ID
	cfgDir := w.configDir
	w.mu.RUnlock()

	lb.SchemaVersion = domain.SchemaVersion
	lb.WorkspaceID = wsID
	path := filepath.Join(cfgDir, "bindings", wsID+".json")
	return WriteJSONAtomic(path, lb)
}

// ResolvePath converts a workspace-relative path or local binding ID into an absolute path.
// If ref starts with "bind:", it looks up LocalBindings.FilePaths.
// Otherwise it validates that the relative path stays within the workspace directory.
func (w *Workspace) ResolvePath(ref string, lb domain.LocalBindings) (string, error) {
	if after, ok := strings.CutPrefix(ref, "bind:"); ok {
		id := after
		abs, ok := lb.FilePaths[id]
		if !ok || abs == "" {
			return "", fmt.Errorf("%w: local binding %s", ErrNotFound, id)
		}
		return filepath.Clean(abs), nil
	}
	if filepath.IsAbs(ref) {
		return "", fmt.Errorf("unexpected absolute path %q without local binding", ref)
	}
	rel := filepath.Clean(ref)
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path escapes workspace root: %q", ref)
	}
	return filepath.Join(w.Dir(), rel), nil
}

// BindOrRelativizePath returns a workspace-relative path if absPath resides inside the workspace
// (without symlink escape); otherwise it registers a local binding and returns "bind:<id>".
func (w *Workspace) BindOrRelativizePath(absPath string, lb *domain.LocalBindings) (string, bool, error) {
	cleanAbs, err := filepath.Abs(absPath)
	if err != nil {
		return "", false, fmt.Errorf("abs path: %w", err)
	}
	wsDir := w.Dir()
	wsReal, err := filepath.EvalSymlinks(wsDir)
	if err != nil {
		wsReal = wsDir
	}
	targetReal, err := filepath.EvalSymlinks(cleanAbs)
	if err != nil {
		targetReal = cleanAbs
	}
	rel, err := filepath.Rel(wsReal, targetReal)
	insideWorkspace := err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	if insideWorkspace {
		return filepath.ToSlash(rel), false, nil
	}

	if lb.FilePaths == nil {
		lb.FilePaths = make(map[string]string)
	}
	// Reuse existing binding deterministically if already registered.
	for _, id := range slices.Sorted(maps.Keys(lb.FilePaths)) {
		if lb.FilePaths[id] == cleanAbs {
			return "bind:" + id, true, nil
		}
	}
	id := NewID("file")
	lb.FilePaths[id] = cleanAbs
	return "bind:" + id, true, nil
}

// DetectExternalChanges checks tracked workspace JSON files (zond.json, collections/*.json,
// environments/*.json) for external modifications (e.g., git pull) using mtime+size first,
// then SHA-256 verification.
func (w *Workspace) DetectExternalChanges() ([]string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	var changed []string
	checkFile := func(path string) {
		info, err := os.Stat(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				if _, tracked := w.fingerprints[path]; tracked {
					changed = append(changed, path)
				}
			}
			return
		}
		fp, tracked := w.fingerprints[path]
		if tracked && fp.size == info.Size() && fp.modUnixNS == info.ModTime().UnixNano() {
			return
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return
		}
		sum := HashBytes(data)
		if !tracked || fp.sha256 != sum {
			changed = append(changed, path)
		}
		w.fingerprints[path] = fileFingerprint{
			size:      info.Size(),
			modUnixNS: info.ModTime().UnixNano(),
			sha256:    sum,
		}
	}

	checkFile(filepath.Join(w.dir, "zond.json"))
	for _, sub := range []string{"collections", "environments"} {
		dir := filepath.Join(w.dir, sub)
		entries, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("scan %s: %w", sub, err)
		}
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
				checkFile(filepath.Join(dir, e.Name()))
			}
		}
	}
	return changed, nil
}

func (w *Workspace) saveMetaLocked() error {
	w.meta.SchemaVersion = domain.SchemaVersion
	path := filepath.Join(w.dir, "zond.json")
	data, err := json.MarshalIndent(w.meta, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal zond.json: %w", err)
	}
	data = append(data, '\n')
	if err := WriteBytesAtomic(path, data); err != nil {
		return err
	}
	w.recordFingerprintLocked(path, data)
	return nil
}

func (w *Workspace) recordFingerprintLocked(path string, data []byte) {
	info, err := os.Stat(path)
	if err != nil {
		return
	}
	w.fingerprints[path] = fileFingerprint{
		size:      info.Size(),
		modUnixNS: info.ModTime().UnixNano(),
		sha256:    HashBytes(data),
	}
}

func sanitizeCollectionSecrets(col *domain.Collection) {
	col.Variables = stripSecretValues(col.Variables)
	for i := range col.Variants {
		col.Variants[i].Variables = stripSecretValues(col.Variants[i].Variables)
	}
	for i := range col.ManualRequests {
		col.ManualRequests[i].Variables = stripSecretValues(col.ManualRequests[i].Variables)
	}
	for i := range col.Archive {
		for j := range col.Archive[i].Variants {
			col.Archive[i].Variants[j].Variables = stripSecretValues(col.Archive[i].Variants[j].Variables)
		}
	}
}

func stripSecretValues(vars []domain.Variable) []domain.Variable {
	if len(vars) == 0 {
		return nil
	}
	out := make([]domain.Variable, len(vars))
	for i, v := range vars {
		if v.Secret {
			v.Value = ""
		}
		out[i] = v
	}
	return out
}

func sanitizeCollectionVars(raw map[string][]domain.Variable) map[string][]domain.Variable {
	if len(raw) == 0 {
		return nil
	}
	cleaned := make(map[string][]domain.Variable, len(raw))
	for colID, vars := range raw {
		if ValidateID(colID) != nil {
			continue
		}
		var filtered []domain.Variable
		for _, v := range stripSecretValues(vars) {
			v.Name = strings.TrimSpace(v.Name)
			if v.Name == "" {
				continue
			}
			filtered = append(filtered, v)
		}
		if len(filtered) > 0 {
			cleaned[colID] = filtered
		}
	}
	if len(cleaned) == 0 {
		return nil
	}
	return cleaned
}

func sanitizeCollectionAuth(raw map[string]string, profiles []domain.AuthProfile) map[string]string {
	if len(raw) == 0 {
		return nil
	}
	validProfiles := make(map[string]struct{}, len(profiles))
	for _, p := range profiles {
		if id := strings.TrimSpace(p.ID); id != "" {
			validProfiles[id] = struct{}{}
		}
	}
	cleaned := make(map[string]string, len(raw))
	for colID, profileID := range raw {
		if ValidateID(colID) != nil {
			continue
		}
		profileID = strings.TrimSpace(profileID)
		if profileID == "" {
			continue
		}
		if profileID != "none" {
			if _, ok := validProfiles[profileID]; !ok {
				continue
			}
		}
		cleaned[colID] = profileID
	}
	if len(cleaned) == 0 {
		return nil
	}
	return cleaned
}
