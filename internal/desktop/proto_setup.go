package desktop

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/zond-app/zond/internal/domain"
	"github.com/zond-app/zond/internal/importer"
	"github.com/zond-app/zond/internal/storage"
)

// ProtoPathItem describes a selected .proto file or directory in a setup session.
// Raw absolute paths never cross into the WebView; only opaque tokens and relative display labels are returned.
type ProtoPathItem struct {
	Token       string `json:"token"`
	DisplayName string `json:"displayName"`
	IsDir       bool   `json:"isDir"`
}

// ProtoRootItem describes an import root (existing, manually added, or auto-discovered candidate)
// inside a proto source setup session.
type ProtoRootItem struct {
	Token           string   `json:"token"`
	DisplayName     string   `json:"displayName"`
	Origin          string   `json:"origin"` // "existing", "manual", "discovered"
	Reason          string   `json:"reason,omitempty"`
	ResolvedImports []string `json:"resolvedImports,omitempty"`
	Selected        bool     `json:"selected"`
}

// ProtoSetupState is the sanitized snapshot returned to the UI proto source configuration modal.
type ProtoSetupState struct {
	SessionID         string          `json:"sessionId"`
	CollectionID      string          `json:"collectionId"`
	SourceID          string          `json:"sourceId,omitempty"`
	Name              string          `json:"name"`
	ProjectLabel      string          `json:"projectLabel,omitempty"`
	FileCount         int             `json:"fileCount"`
	MissingFiles      int             `json:"missingFiles,omitempty"`
	Files             []ProtoPathItem `json:"files"`
	Roots             []ProtoRootItem `json:"roots"`
	UnresolvedImports []string        `json:"unresolvedImports,omitempty"`
	Canceled          bool            `json:"canceled,omitempty"`
}

type protoSetupEntry struct {
	token   string
	absPath string
	isDir   bool
}

type protoSetupRoot struct {
	token           string
	absPath         string
	origin          string // "existing", "manual", "discovered"
	reason          string
	resolvedImports []string
	selected        bool
}

type protoSetupSession struct {
	mu           sync.Mutex
	id           string
	colID        string
	sourceID     string
	name         string
	missingFiles int
	files        []protoSetupEntry
	roots        []protoSetupRoot
	projectRoot  string
	projectLabel string
	fileCount    int
	unresolved   []string
}

// StartProtoSourceSetup opens the native file/folder picker for .proto contracts,
// runs project-scoped import root discovery, and returns an ephemeral setup session for confirmation in UI.
func (b *Bridge) StartProtoSourceSetup(colID string, pickDirs bool) (ProtoSetupState, error) {
	paths, err := b.pickProtoFilesOrDirs(pickDirs)
	if err != nil {
		return ProtoSetupState{}, err
	}
	if len(paths) == 0 {
		return ProtoSetupState{Canceled: true}, nil
	}

	defaultName := filepath.Base(paths[0])
	sess, err := b.createProtoSetupSession(colID, "", defaultName, paths, nil, 0)
	if err != nil {
		return ProtoSetupState{}, err
	}
	return sess.snapshot(), nil
}

// OpenProtoSourceSetup opens a setup session for an existing proto source so the user can
// review/edit files and import roots and confirm newly discovered candidate roots.
func (b *Bridge) OpenProtoSourceSetup(colID, sourceID string) (ProtoSetupState, error) {
	cfg, err := b.svc.InspectProtoSource(colID, sourceID)
	if err != nil {
		return ProtoSetupState{}, err
	}
	sess, err := b.createProtoSetupSession(cfg.CollectionID, cfg.SourceID, cfg.Name, cfg.Files, cfg.ImportRoots, cfg.MissingFiles)
	if err != nil {
		return ProtoSetupState{}, err
	}
	return sess.snapshot(), nil
}

// AddProtoSetupFiles appends additional .proto files or directories picked via native dialog to a session.
func (b *Bridge) AddProtoSetupFiles(sessionID string, pickDirs bool) (ProtoSetupState, error) {
	sess, err := b.getProtoSession(sessionID)
	if err != nil {
		return ProtoSetupState{}, err
	}
	paths, err := b.pickProtoFilesOrDirs(pickDirs)
	if err != nil {
		return ProtoSetupState{}, err
	}
	if len(paths) == 0 {
		return sess.snapshot(), nil
	}

	sess.mu.Lock()
	defer sess.mu.Unlock()
	for _, p := range paths {
		if err := sess.appendFileLocked(p); err != nil {
			return ProtoSetupState{}, err
		}
	}
	if sess.name == "" && len(sess.files) > 0 {
		sess.name = filepath.Base(sess.files[0].absPath)
	}
	if err := sess.refreshLocked(true); err != nil {
		return ProtoSetupState{}, err
	}
	return sess.snapshotLocked(), nil
}

// RemoveProtoSetupFile removes a file/directory entry from the setup session and refreshes import discovery.
func (b *Bridge) RemoveProtoSetupFile(sessionID, fileToken string) (ProtoSetupState, error) {
	sess, err := b.getProtoSession(sessionID)
	if err != nil {
		return ProtoSetupState{}, err
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	sess.files = slices.DeleteFunc(sess.files, func(e protoSetupEntry) bool {
		return e.token == fileToken
	})
	if err := sess.refreshLocked(false); err != nil {
		return ProtoSetupState{}, err
	}
	return sess.snapshotLocked(), nil
}

// PickProtoSetupImportRoot opens a native directory picker to add an explicit import root to the session.
func (b *Bridge) PickProtoSetupImportRoot(sessionID string) (ProtoSetupState, error) {
	sess, err := b.getProtoSession(sessionID)
	if err != nil {
		return ProtoSetupState{}, err
	}
	dirs, err := b.pickProtoRootDirs()
	if err != nil {
		return ProtoSetupState{}, err
	}
	if len(dirs) == 0 {
		return sess.snapshot(), nil
	}

	sess.mu.Lock()
	defer sess.mu.Unlock()
	for _, d := range dirs {
		sess.upsertRootLocked(d, "manual", "added manually", true)
	}
	if err := sess.refreshLocked(false); err != nil {
		return ProtoSetupState{}, err
	}
	return sess.snapshotLocked(), nil
}

// ToggleProtoSetupImportRoot toggles whether a candidate/existing/manual root is enabled in the session.
func (b *Bridge) ToggleProtoSetupImportRoot(sessionID, rootToken string, selected bool) (ProtoSetupState, error) {
	sess, err := b.getProtoSession(sessionID)
	if err != nil {
		return ProtoSetupState{}, err
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	for i := range sess.roots {
		if sess.roots[i].token == rootToken {
			sess.roots[i].selected = selected
			break
		}
	}
	if err := sess.refreshLocked(false); err != nil {
		return ProtoSetupState{}, err
	}
	return sess.snapshotLocked(), nil
}

// RemoveProtoSetupImportRoot removes an import root from the session and refreshes import analysis.
func (b *Bridge) RemoveProtoSetupImportRoot(sessionID, rootToken string) (ProtoSetupState, error) {
	sess, err := b.getProtoSession(sessionID)
	if err != nil {
		return ProtoSetupState{}, err
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	sess.roots = slices.DeleteFunc(sess.roots, func(r protoSetupRoot) bool {
		return r.token == rootToken
	})
	if err := sess.refreshLocked(false); err != nil {
		return ProtoSetupState{}, err
	}
	return sess.snapshotLocked(), nil
}

// CommitProtoSourceSetup persists the confirmed files and selected import roots and syncs the source.
func (b *Bridge) CommitProtoSourceSetup(ctx context.Context, sessionID, name string) (domain.SyncResult, error) {
	sess, err := b.getProtoSession(sessionID)
	if err != nil {
		return domain.SyncResult{}, err
	}

	sess.mu.Lock()
	colID := sess.colID
	sourceID := sess.sourceID
	finalName := strings.TrimSpace(name)
	if finalName == "" {
		finalName = sess.name
	}
	files := make([]string, 0, len(sess.files))
	for _, f := range sess.files {
		files = append(files, f.absPath)
	}
	roots := make([]string, 0, len(sess.roots))
	for _, r := range sess.roots {
		if r.selected {
			roots = append(roots, r.absPath)
		}
	}
	sess.mu.Unlock()

	if len(files) == 0 {
		return domain.SyncResult{}, errors.New(b.strings().errProtoSelectOne)
	}

	var res domain.SyncResult
	var syncErr error
	if sourceID == "" {
		_, res, syncErr = b.svc.AddProtoSource(ctx, colID, finalName, files, roots)
		if res.SourceID != "" {
			// Record created source ID so a retry from the same modal updates instead of duplicating.
			sess.mu.Lock()
			sess.sourceID = res.SourceID
			sess.mu.Unlock()
		}
	} else {
		_, res, syncErr = b.svc.UpdateProtoSource(ctx, colID, sourceID, finalName, files, roots)
	}
	if syncErr != nil {
		return res, syncErr
	}

	b.DiscardProtoSourceSetup(sessionID)
	return res, nil
}

// DiscardProtoSourceSetup releases an ephemeral proto setup session when the modal closes.
func (b *Bridge) DiscardProtoSourceSetup(sessionID string) {
	if sessionID == "" {
		return
	}
	b.mu.Lock()
	delete(b.protoSessions, sessionID)
	b.mu.Unlock()
}

func (b *Bridge) createProtoSetupSession(
	colID, sourceID, name string,
	files, existingRoots []string,
	missingFiles int,
) (*protoSetupSession, error) {
	sess := &protoSetupSession{
		id:           storage.NewID("psetup"),
		colID:        colID,
		sourceID:     sourceID,
		name:         name,
		missingFiles: missingFiles,
	}
	for _, f := range files {
		if err := sess.appendFileLocked(f); err != nil {
			return nil, err
		}
	}
	for _, r := range existingRoots {
		sess.upsertRootLocked(r, "existing", "configured in source", true)
	}
	if err := sess.refreshLocked(true); err != nil {
		return nil, err
	}

	b.mu.Lock()
	b.protoSessions[sess.id] = sess
	b.mu.Unlock()
	return sess, nil
}

func (b *Bridge) getProtoSession(sessionID string) (*protoSetupSession, error) {
	b.mu.Lock()
	sess, ok := b.protoSessions[sessionID]
	b.mu.Unlock()
	if !ok {
		return nil, errors.New(b.strings().errProtoSessExpired)
	}
	return sess, nil
}

func (b *Bridge) pickProtoFilesOrDirs(pickDirs bool) ([]string, error) {
	a, win, err := b.dialogApp()
	if err != nil {
		return nil, err
	}
	s := b.strings()
	title := s.dlgPickProtoFiles
	if pickDirs {
		title = s.dlgPickProtoFolder
	}
	dlg := a.Dialog.OpenFile().
		SetTitle(title).
		CanChooseFiles(!pickDirs).
		CanChooseDirectories(pickDirs)
	if !pickDirs {
		dlg.AddFilter("Protobuf (*.proto)", "*.proto")
	}
	if win != nil {
		dlg.AttachToWindow(win)
	}
	return dlg.PromptForMultipleSelection()
}

func (b *Bridge) pickProtoRootDirs() ([]string, error) {
	a, win, err := b.dialogApp()
	if err != nil {
		return nil, err
	}
	dlg := a.Dialog.OpenFile().
		SetTitle(b.strings().dlgPickProtoRootDir).
		CanChooseDirectories(true).
		CanChooseFiles(false)
	if win != nil {
		dlg.AttachToWindow(win)
	}
	return dlg.PromptForMultipleSelection()
}

func (s *protoSetupSession) appendFileLocked(rawPath string) error {
	abs, err := filepath.Abs(rawPath)
	if err != nil {
		return fmt.Errorf("resolve proto path %q: %w", rawPath, err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return fmt.Errorf("stat proto path %q: %w", rawPath, err)
	}
	key := canonicalPath(abs)
	for _, existing := range s.files {
		if canonicalPath(existing.absPath) == key {
			return nil
		}
	}
	s.files = append(s.files, protoSetupEntry{
		token:   storage.NewID("pf"),
		absPath: abs,
		isDir:   info.IsDir(),
	})
	return nil
}

func (s *protoSetupSession) upsertRootLocked(rawDir, origin, reason string, selected bool) {
	abs, err := filepath.Abs(rawDir)
	if err != nil {
		return
	}
	info, err := os.Stat(abs)
	if err != nil || !info.IsDir() {
		return
	}
	key := canonicalPath(abs)
	for i := range s.roots {
		if canonicalPath(s.roots[i].absPath) == key {
			s.roots[i].selected = selected
			if s.roots[i].origin == "discovered" && origin != "discovered" {
				s.roots[i].origin = origin
			}
			if reason != "" && s.roots[i].reason == "" {
				s.roots[i].reason = reason
			}
			return
		}
	}
	s.roots = append(s.roots, protoSetupRoot{
		token:    storage.NewID("pr"),
		absPath:  abs,
		origin:   origin,
		reason:   reason,
		selected: selected,
	})
}

func (s *protoSetupSession) refreshLocked(autoSelectNewCandidates bool) error {
	filePaths := make([]string, 0, len(s.files))
	for _, f := range s.files {
		filePaths = append(filePaths, f.absPath)
	}
	if len(filePaths) == 0 {
		s.fileCount = 0
		s.unresolved = nil
		s.roots = slices.DeleteFunc(s.roots, func(r protoSetupRoot) bool {
			return r.origin == "discovered"
		})
		for i := range s.roots {
			s.roots[i].resolvedImports = nil
		}
		return nil
	}

	activeRoots := s.selectedRootPathsLocked()
	disc, err := importer.DiscoverProtoImportRoots(filePaths, activeRoots)
	if err != nil {
		return err
	}

	s.projectRoot = disc.ProjectRoot
	s.projectLabel = disc.ProjectLabel
	s.fileCount = disc.FileCount

	// Map canonical active root -> resolved imports from Pass 1.
	resolvedByCanon := make(map[string][]string, len(disc.ResolvedByActive))
	for dir, imps := range disc.ResolvedByActive {
		resolvedByCanon[canonicalPath(dir)] = imps
	}

	candByCanon := make(map[string]importer.ProtoRootCandidate, len(disc.Candidates))
	for _, c := range disc.Candidates {
		candByCanon[canonicalPath(c.Path)] = c
	}

	// Update existing session roots and record which candidates are already tracked.
	tracked := make(map[string]struct{}, len(s.roots))
	for i := range s.roots {
		key := canonicalPath(s.roots[i].absPath)
		tracked[key] = struct{}{}
		if s.roots[i].selected {
			s.roots[i].resolvedImports = resolvedByCanon[key]
		} else if cand, ok := candByCanon[key]; ok {
			s.roots[i].resolvedImports = cand.ResolvedImports
			if s.roots[i].reason == "" {
				s.roots[i].reason = cand.Reason
			}
		} else {
			s.roots[i].resolvedImports = nil
		}
	}

	// Append newly discovered candidates.
	addedSelected := false
	for _, c := range disc.Candidates {
		key := canonicalPath(c.Path)
		if _, exists := tracked[key]; exists {
			continue
		}
		sel := autoSelectNewCandidates && c.Recommended
		if sel {
			addedSelected = true
		}
		s.roots = append(s.roots, protoSetupRoot{
			token:           storage.NewID("pr"),
			absPath:         c.Path,
			origin:          "discovered",
			reason:          c.Reason,
			resolvedImports: c.ResolvedImports,
			selected:        sel,
		})
	}

	// Remove unselected discovered candidates that are no longer needed.
	s.roots = slices.DeleteFunc(s.roots, func(r protoSetupRoot) bool {
		if r.origin != "discovered" || r.selected {
			return false
		}
		_, stillRelevant := candByCanon[canonicalPath(r.absPath)]
		return !stillRelevant
	})

	if addedSelected {
		// Re-evaluate against the final set of selected roots so UnresolvedImports and ResolvedImports match.
		disc2, err2 := importer.DiscoverProtoImportRoots(filePaths, s.selectedRootPathsLocked())
		if err2 != nil {
			return err2
		}
		resolved2 := make(map[string][]string, len(disc2.ResolvedByActive))
		for dir, imps := range disc2.ResolvedByActive {
			resolved2[canonicalPath(dir)] = imps
		}
		for i := range s.roots {
			if s.roots[i].selected {
				s.roots[i].resolvedImports = resolved2[canonicalPath(s.roots[i].absPath)]
			}
		}
		s.unresolved = disc2.UnresolvedImports
	} else {
		s.unresolved = disc.UnresolvedImports
	}

	return nil
}

func (s *protoSetupSession) selectedRootPathsLocked() []string {
	out := make([]string, 0, len(s.roots))
	for _, r := range s.roots {
		if r.selected {
			out = append(out, r.absPath)
		}
	}
	return out
}

func (s *protoSetupSession) snapshot() ProtoSetupState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshotLocked()
}

func (s *protoSetupSession) snapshotLocked() ProtoSetupState {
	files := make([]ProtoPathItem, 0, len(s.files))
	for _, f := range s.files {
		files = append(files, ProtoPathItem{
			Token:       f.token,
			DisplayName: importer.SafeDisplayPath(f.absPath, s.projectRoot),
			IsDir:       f.isDir,
		})
	}
	roots := make([]ProtoRootItem, 0, len(s.roots))
	for _, r := range s.roots {
		roots = append(roots, ProtoRootItem{
			Token:           r.token,
			DisplayName:     importer.SafeDisplayPath(r.absPath, s.projectRoot),
			Origin:          r.origin,
			Reason:          r.reason,
			ResolvedImports: slices.Clone(r.resolvedImports),
			Selected:        r.selected,
		})
	}
	return ProtoSetupState{
		SessionID:         s.id,
		CollectionID:      s.colID,
		SourceID:          s.sourceID,
		Name:              s.name,
		ProjectLabel:      s.projectLabel,
		FileCount:         s.fileCount,
		MissingFiles:      s.missingFiles,
		Files:             files,
		Roots:             roots,
		UnresolvedImports: slices.Clone(s.unresolved),
	}
}

func canonicalPath(p string) string {
	clean := filepath.Clean(p)
	if realPath, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(realPath)
	}
	return clean
}
