package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode"

	"github.com/zond-app/zond/internal/config"
	"github.com/zond-app/zond/internal/storage"
)

const defaultWorkspaceName = "Default"

// WorkspaceInfo describes a registered workspace for the UI switcher and management dialogs.
type WorkspaceInfo struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Path    string `json:"path"`
	Managed bool   `json:"managed"` // true if located inside the default ~/.zond directory
	Active  bool   `json:"active"`
	Missing bool   `json:"missing,omitempty"`
}

// EnsureInitialWorkspace reconciles the workspace registry, reopens the last workspace
// (or another existing registered workspace), or creates and opens a default workspace
// inside ~/.zond on first launch.
func (s *Service) EnsureInitialWorkspace() (WorkspaceState, error) {
	s.syncWorkspaceRegistry()

	s.mu.RLock()
	settings := s.settings
	s.mu.RUnlock()

	// 1. Prefer last workspace by ID.
	if settings.LastWorkspaceID != "" {
		for _, entry := range settings.Workspaces {
			if entry.ID == settings.LastWorkspaceID && dirExists(entry.Path) {
				return s.OpenWorkspace(entry.Path)
			}
		}
	}

	// 2. Fall back to any remaining existing registered workspace.
	for _, entry := range settings.Workspaces {
		if dirExists(entry.Path) {
			return s.OpenWorkspace(entry.Path)
		}
	}

	// 3. First launch (or all workspaces gone): create Default in ~/.zond.
	if s.paths.WorkspacesDir != "" {
		return s.CreateWorkspace(defaultWorkspaceName, "")
	}
	return s.GetState()
}

// CreateWorkspace creates a new workspace with name in customDir (or in ~/.zond when customDir is empty),
// registers it, switches to it, and returns the updated WorkspaceState.
func (s *Service) CreateWorkspace(name, customDir string) (WorkspaceState, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return WorkspaceState{}, errors.New(s.tr("enter a workspace name", "укажите название workspace"))
	}

	var targetDir string
	if strings.TrimSpace(customDir) == "" {
		if s.paths.WorkspacesDir == "" {
			return WorkspaceState{}, errors.New(s.tr(
				"default workspaces directory is not configured",
				"директория workspaces по умолчанию не настроена",
			))
		}
		dir, err := allocateWorkspaceDir(s.paths.WorkspacesDir, name)
		if err != nil {
			return WorkspaceState{}, err
		}
		targetDir = dir
	} else {
		absDir, err := filepath.Abs(customDir)
		if err != nil {
			return WorkspaceState{}, fmt.Errorf("resolve workspace path: %w", err)
		}
		if s.paths.WorkspacesDir != "" {
			if samePath(absDir, s.paths.WorkspacesDir) {
				return WorkspaceState{}, errors.New(s.tr(
					"cannot create a workspace in the root ~/.zond directory; pick a subfolder or leave the default location",
					"нельзя создать workspace в корне ~/.zond; выберите подпапку или оставьте расположение по умолчанию",
				))
			}
		}
		targetDir = absDir
	}

	ws, err := storage.CreateWorkspace(targetDir, name, s.paths.ConfigDir)
	if err != nil {
		if errors.Is(err, storage.ErrAlreadyExists) {
			return WorkspaceState{}, errors.New(s.tr(
				"a workspace already exists in the selected folder; use \"Open existing folder\"",
				"в выбранной папке уже существует workspace; используйте «Открыть существующую папку»",
			))
		}
		return WorkspaceState{}, err
	}

	return s.activateWorkspace(ws)
}

// SwitchWorkspace activates a registered workspace by its ID.
func (s *Service) SwitchWorkspace(id string) (WorkspaceState, error) {
	s.syncWorkspaceRegistry()

	entry, ok := s.findWorkspaceEntry(id)
	if !ok {
		return WorkspaceState{}, fmt.Errorf("%w: workspace %s", storage.ErrNotFound, id)
	}

	s.mu.RLock()
	active := s.ws != nil && s.ws.Meta().ID == entry.ID && samePath(s.ws.Dir(), entry.Path)
	s.mu.RUnlock()
	if active {
		return s.GetState()
	}

	if !dirExists(entry.Path) {
		return WorkspaceState{}, fmt.Errorf(s.tr(
			"workspace folder not found on disk: %s",
			"папка workspace не найдена на диске: %s",
		), entry.Path)
	}
	return s.OpenWorkspace(entry.Path)
}

// RenameWorkspace renames a registered workspace (active or inactive) in both zond.json and the registry.
func (s *Service) RenameWorkspace(id, newName string) (WorkspaceState, error) {
	newName = strings.TrimSpace(newName)
	if newName == "" {
		return WorkspaceState{}, errors.New(s.tr("enter a workspace name", "укажите название workspace"))
	}

	s.syncWorkspaceRegistry()
	entry, ok := s.findWorkspaceEntry(id)
	if !ok {
		return WorkspaceState{}, fmt.Errorf("%w: workspace %s", storage.ErrNotFound, id)
	}

	s.mu.RLock()
	activeWS := s.ws
	isActive := activeWS != nil && activeWS.Meta().ID == entry.ID
	s.mu.RUnlock()

	if isActive {
		if _, err := activeWS.Rename(newName); err != nil {
			return WorkspaceState{}, err
		}
	} else {
		if !dirExists(entry.Path) {
			return WorkspaceState{}, fmt.Errorf(s.tr(
				"workspace folder not found on disk: %s",
				"папка workspace не найдена на диске: %s",
			), entry.Path)
		}
		ws, err := storage.OpenWorkspace(entry.Path, s.paths.ConfigDir)
		if err != nil {
			return WorkspaceState{}, err
		}
		_, renameErr := ws.Rename(newName)
		_ = ws.Close()
		if renameErr != nil {
			return WorkspaceState{}, renameErr
		}
	}

	s.mu.Lock()
	for i := range s.settings.Workspaces {
		if s.settings.Workspaces[i].ID == entry.ID {
			s.settings.Workspaces[i].Name = newName
			break
		}
	}
	settingsCopy := s.settings
	s.mu.Unlock()

	if err := config.SaveSettings(s.paths.ConfigDir, settingsCopy); err != nil {
		return WorkspaceState{}, err
	}
	return s.GetState()
}

// DeleteWorkspace removes a workspace from the registry and optionally deletes its files on disk.
// Workspaces managed inside ~/.zond are always deleted from disk.
// For external workspaces, files on disk are deleted only when deleteFiles is true.
func (s *Service) DeleteWorkspace(id string, deleteFiles bool) (WorkspaceState, error) {
	s.syncWorkspaceRegistry()
	entry, ok := s.findWorkspaceEntry(id)
	if !ok {
		return WorkspaceState{}, fmt.Errorf("%w: workspace %s", storage.ErrNotFound, id)
	}

	managed := s.isManagedWorkspacePath(entry.Path)
	if managed {
		deleteFiles = true
	}

	s.mu.RLock()
	isActive := s.ws != nil && (s.ws.Meta().ID == entry.ID || samePath(s.ws.Dir(), entry.Path))
	s.mu.RUnlock()

	if isActive {
		s.stopPolling()
		s.engine.CancelAll()
		s.mu.Lock()
		if s.ws != nil {
			_ = s.ws.Close()
			s.ws = nil
		}
		s.reflectionLoadedKey = make(map[string]string)
		s.mu.Unlock()
	}

	if deleteFiles {
		if dirExists(entry.Path) {
			if err := storage.RemoveWorkspaceFiles(entry.Path, managed); err != nil {
				return WorkspaceState{}, err
			}
		}
		_ = storage.DeleteLocalBindings(s.paths.ConfigDir, entry.ID)
		_ = s.cache.DeleteWorkspaceData(entry.ID)
	}

	s.mu.Lock()
	s.settings.Workspaces = slices.DeleteFunc(s.settings.Workspaces, func(w config.WorkspaceEntry) bool {
		return w.ID == entry.ID || samePath(w.Path, entry.Path)
	})
	if s.settings.LastWorkspaceID == entry.ID {
		s.settings.LastWorkspaceID = ""
	}
	remaining := slices.Clone(s.settings.Workspaces)
	settingsCopy := s.settings
	s.mu.Unlock()

	if err := config.SaveSettings(s.paths.ConfigDir, settingsCopy); err != nil {
		return WorkspaceState{}, err
	}

	if isActive {
		for _, next := range remaining {
			if dirExists(next.Path) {
				return s.OpenWorkspace(next.Path)
			}
		}
	}
	return s.GetState()
}

// ListWorkspaces returns all registered workspaces (including any discovered in ~/.zond).
func (s *Service) ListWorkspaces() []WorkspaceInfo {
	s.syncWorkspaceRegistry()

	s.mu.RLock()
	entries := slices.Clone(s.settings.Workspaces)
	var activeID, activeDir string
	if s.ws != nil {
		activeID = s.ws.Meta().ID
		activeDir = s.ws.Dir()
	}
	s.mu.RUnlock()

	out := make([]WorkspaceInfo, 0, len(entries))
	for _, e := range entries {
		name := e.Name
		missing := !dirExists(e.Path)
		if !missing {
			if meta, err := storage.ReadWorkspaceMeta(e.Path); err == nil && meta.Name != "" {
				name = meta.Name
			}
		}
		if name == "" {
			name = filepath.Base(e.Path)
		}
		out = append(out, WorkspaceInfo{
			ID:      e.ID,
			Name:    name,
			Path:    e.Path,
			Managed: s.isManagedWorkspacePath(e.Path),
			Active:  activeID != "" && (e.ID == activeID || samePath(e.Path, activeDir)),
			Missing: missing,
		})
	}
	return out
}

func (s *Service) activateWorkspace(ws *storage.Workspace) (WorkspaceState, error) {
	s.stopPolling()

	meta := ws.Meta()
	wsDir := ws.Dir()

	s.mu.Lock()
	if s.ws != nil {
		_ = s.ws.Close()
		s.ws = nil
	}
	s.ws = ws
	s.reflectionLoadedKey = make(map[string]string)
	s.settings.LastWorkspaceID = meta.ID
	s.upsertWorkspaceEntryLocked(config.WorkspaceEntry{
		ID:   meta.ID,
		Name: meta.Name,
		Path: wsDir,
	})
	settingsCopy := s.settings
	s.mu.Unlock()

	_ = config.SaveSettings(s.paths.ConfigDir, settingsCopy)
	s.startPolling()

	return s.GetState()
}

// syncWorkspaceRegistry discovers workspace subdirectories inside ~/.zond and registers them.
func (s *Service) syncWorkspaceRegistry() {
	if s.paths.WorkspacesDir == "" {
		return
	}

	entries, err := os.ReadDir(s.paths.WorkspacesDir)
	if err != nil {
		return
	}

	s.mu.Lock()
	changed := false
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		subDir := filepath.Join(s.paths.WorkspacesDir, e.Name())
		meta, err := storage.ReadWorkspaceMeta(subDir)
		if err != nil || meta.ID == "" {
			continue
		}
		if s.upsertWorkspaceEntryLocked(config.WorkspaceEntry{
			ID:   meta.ID,
			Name: meta.Name,
			Path: subDir,
		}) {
			changed = true
		}
	}

	settingsCopy := s.settings
	s.mu.Unlock()

	if changed {
		_ = config.SaveSettings(s.paths.ConfigDir, settingsCopy)
	}
}

func (s *Service) upsertWorkspaceEntryLocked(entry config.WorkspaceEntry) bool {
	if entry.ID == "" || entry.Path == "" {
		return false
	}
	entry.Path = filepath.Clean(entry.Path)
	if entry.Name == "" {
		entry.Name = filepath.Base(entry.Path)
	}
	for i := range s.settings.Workspaces {
		if s.settings.Workspaces[i].ID == entry.ID || samePath(s.settings.Workspaces[i].Path, entry.Path) {
			if s.settings.Workspaces[i] == entry {
				return false
			}
			s.settings.Workspaces[i] = entry
			return true
		}
	}
	s.settings.Workspaces = append(s.settings.Workspaces, entry)
	return true
}

func (s *Service) findWorkspaceEntry(id string) (config.WorkspaceEntry, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, w := range s.settings.Workspaces {
		if w.ID == id {
			return w, true
		}
	}
	return config.WorkspaceEntry{}, false
}

func (s *Service) isManagedWorkspacePath(dir string) bool {
	if s.paths.WorkspacesDir == "" || dir == "" {
		return false
	}
	rootAbs, err := filepath.Abs(s.paths.WorkspacesDir)
	if err != nil {
		return false
	}
	dirAbs, err := filepath.Abs(dir)
	if err != nil {
		return false
	}
	rootReal, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		rootReal = rootAbs
	}
	dirReal, err := filepath.EvalSymlinks(dirAbs)
	if err != nil {
		dirReal = dirAbs
	}
	rel, err := filepath.Rel(rootReal, dirReal)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func allocateWorkspaceDir(baseDir, name string) (string, error) {
	if err := os.MkdirAll(baseDir, 0o700); err != nil {
		return "", fmt.Errorf("create workspaces dir: %w", err)
	}
	slug := workspaceSlug(name)
	candidate := filepath.Join(baseDir, slug)
	if _, err := os.Stat(candidate); errors.Is(err, os.ErrNotExist) {
		return candidate, nil
	}
	for i := 2; i < 1000; i++ {
		candidate = filepath.Join(baseDir, fmt.Sprintf("%s-%d", slug, i))
		if _, err := os.Stat(candidate); errors.Is(err, os.ErrNotExist) {
			return candidate, nil
		}
	}
	return filepath.Join(baseDir, storage.NewID(slug)), nil
}

var cyrillicTranslit = map[rune]string{
	'а': "a", 'б': "b", 'в': "v", 'г': "g", 'д': "d", 'е': "e", 'ё': "e",
	'ж': "zh", 'з': "z", 'и': "i", 'й': "y", 'к': "k", 'л': "l", 'м': "m",
	'н': "n", 'о': "o", 'п': "p", 'р': "r", 'с': "s", 'т': "t", 'у': "u",
	'ф': "f", 'х': "h", 'ц': "ts", 'ч': "ch", 'ш': "sh", 'щ': "sch",
	'ъ': "", 'ы': "y", 'ь': "", 'э': "e", 'ю': "yu", 'я': "ya",
}

func workspaceSlug(name string) string {
	var b strings.Builder
	lastDash := true
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		if tr, ok := cyrillicTranslit[r]; ok {
			if tr != "" {
				b.WriteString(tr)
				lastDash = false
			}
			continue
		}
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
			continue
		}
		if unicode.IsSpace(r) || r == '-' || r == '_' || r == '.' || r == '/' {
			if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	slug := strings.Trim(b.String(), "-")
	if len(slug) > 48 {
		slug = strings.TrimRight(slug[:48], "-")
	}
	if slug == "" {
		return "workspace"
	}
	return slug
}

func dirExists(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		if runtime.GOOS == "windows" {
			return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
		}
		return filepath.Clean(a) == filepath.Clean(b)
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(absA, absB)
	}
	return absA == absB
}
