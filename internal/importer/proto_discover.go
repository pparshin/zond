package importer

import (
	"bufio"
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bufbuild/protocompile"
	"google.golang.org/protobuf/reflect/protoregistry"
)

const (
	maxProjectWalkDepth = 8
	maxDiscoverFiles    = 400
)

var conventionalProtoRootDirs = []struct {
	rel    string
	reason string
}{
	{rel: "api", reason: "project contracts folder"},
	{rel: "apis", reason: "project contracts folder"},
	{rel: "proto", reason: "project contracts folder"},
	{rel: "protos", reason: "project contracts folder"},
	{rel: "protobuf", reason: "project contracts folder"},
	{rel: "contracts", reason: "project contracts folder"},
	{rel: "idl", reason: "project contracts folder"},
	{rel: "schema", reason: "project contracts folder"},
	{rel: "schemas", reason: "project contracts folder"},
	{rel: "vendor.pb", reason: "project dependencies (vendor.pb)"},
	{rel: "third_party", reason: "project dependencies (third_party)"},
	{rel: "third_party/proto", reason: "project dependencies (third_party/proto)"},
	{rel: "third_party/protos", reason: "project dependencies (third_party/protos)"},
	{rel: "third_party/googleapis", reason: "project dependencies (third_party/googleapis)"},
	{rel: "vendor", reason: "project dependencies (vendor)"},
	{rel: "pkg", reason: "project sources (pkg)"},
	{rel: "buf", reason: "project contracts (buf)"},
	{rel: "deps", reason: "project dependencies (deps)"},
}

// ProtoRootCandidate describes a discovered candidate import root inside the project.
type ProtoRootCandidate struct {
	Path            string
	DisplayPath     string
	Reason          string
	ResolvedImports []string
	Recommended     bool
	isAncestorRoot  bool
}

// ProtoDiscoveryResult summarizes proto import analysis for selected files/directories.
type ProtoDiscoveryResult struct {
	ProjectRoot       string
	ProjectLabel      string
	FileCount         int
	Candidates        []ProtoRootCandidate
	ResolvedByActive  map[string][]string
	UnresolvedImports []string
	StillUnresolved   []string
}

// DiscoverProtoImportRoots analyzes selected .proto files/directories against activeRoots,
// detects the containing project root, and discovers candidate import root directories within
// that project that resolve missing imports (including transitive imports).
// Every filesystem read is strictly contained inside os.Root handles.
func DiscoverProtoImportRoots(selectedPaths, activeRoots []string) (ProtoDiscoveryResult, error) {
	result := ProtoDiscoveryResult{
		ResolvedByActive: make(map[string][]string),
	}
	if len(selectedPaths) == 0 {
		return result, nil
	}

	// Collect selected .proto files and their direct import statements safely.
	selectedAbsDirs := make([]string, 0, len(selectedPaths))
	standaloneAbsFiles := make([]string, 0, len(selectedPaths))
	initialImports := make([]string, 0, 32)
	seenInitialImports := make(map[string]struct{}, 32)
	addInitialImport := func(imp string) {
		clean, ok := cleanProtoImportPath(imp)
		if !ok {
			return
		}
		if _, exists := seenInitialImports[clean]; !exists {
			seenInitialImports[clean] = struct{}{}
			initialImports = append(initialImports, clean)
		}
	}

	for _, rawPath := range selectedPaths {
		if rawPath == "" {
			continue
		}
		absPath, err := filepath.Abs(rawPath)
		if err != nil {
			return ProtoDiscoveryResult{}, fmt.Errorf("resolve proto path %q: %w", rawPath, err)
		}
		info, err := os.Stat(absPath)
		if err != nil {
			return ProtoDiscoveryResult{}, fmt.Errorf("stat proto source %q: %w", absPath, err)
		}
		if info.IsDir() {
			selectedAbsDirs = append(selectedAbsDirs, absPath)
			dirFiles, walkErr := collectProtoDirFiles(absPath)
			if walkErr != nil {
				return ProtoDiscoveryResult{}, walkErr
			}
			root, openErr := os.OpenRoot(absPath)
			if openErr != nil {
				return ProtoDiscoveryResult{}, fmt.Errorf("open proto dir %q: %w", absPath, openErr)
			}
			for _, rel := range dirFiles {
				data, readErr := readLimitedFromRoot(root, rel)
				if readErr != nil {
					_ = root.Close()
					return ProtoDiscoveryResult{}, readErr
				}
				result.FileCount++
				for _, imp := range extractProtoImports(data) {
					addInitialImport(imp)
				}
			}
			_ = root.Close()
			continue
		}

		parent := filepath.Dir(absPath)
		base := filepath.Base(absPath)
		root, openErr := os.OpenRoot(parent)
		if openErr != nil {
			return ProtoDiscoveryResult{}, fmt.Errorf("open proto parent %q: %w", parent, openErr)
		}
		data, readErr := readLimitedFromRoot(root, base)
		_ = root.Close()
		if readErr != nil {
			return ProtoDiscoveryResult{}, readErr
		}
		result.FileCount++
		standaloneAbsFiles = append(standaloneAbsFiles, absPath)
		for _, imp := range extractProtoImports(data) {
			addInitialImport(imp)
		}
	}

	if result.FileCount == 0 {
		return result, nil
	}

	projectRoot, nearestModRoot := detectProjectRoots(selectedPaths)
	result.ProjectRoot = projectRoot
	if projectRoot != "" {
		result.ProjectLabel = filepath.Base(projectRoot)
	}

	// Open active roots (and compute implicit self-roots for selected paths outside active roots).
	activeList, activeKeySet := openDiscoverRoots(activeRoots)
	defer closeDiscoverRoots(activeList)

	implicitDirs := make([]string, 0, len(selectedAbsDirs)+len(standaloneAbsFiles))
	for _, d := range selectedAbsDirs {
		if !isPathWithinAny(d, activeList) {
			implicitDirs = append(implicitDirs, d)
		}
	}
	for _, f := range standaloneAbsFiles {
		parent := filepath.Dir(f)
		if !isPathWithinAny(f, activeList) {
			implicitDirs = append(implicitDirs, parent)
		}
	}
	implicitList, _ := openDiscoverRoots(implicitDirs)
	defer closeDiscoverRoots(implicitList)

	stdRes := newStandardAndEmbeddedResolver()

	// Pass 1: Evaluate all imports (including transitive imports) against active + implicit roots.
	resolvedByActiveSet := make(map[string]map[string]struct{}, len(activeList))
	unresolvedSet := make(map[string]struct{})
	visited := make(map[string]struct{}, len(initialImports))
	queue := append([]string(nil), initialImports...)
	scanned := 0

	enqueue := func(imp string) {
		clean, ok := cleanProtoImportPath(imp)
		if !ok {
			return
		}
		if _, seen := visited[clean]; !seen {
			visited[clean] = struct{}{}
			queue = append(queue, clean)
		}
	}
	for _, imp := range queue {
		visited[imp] = struct{}{}
	}

	for len(queue) > 0 && scanned < maxDiscoverFiles {
		imp := queue[0]
		queue = queue[1:]

		if isStandardOrEmbeddedProto(stdRes, imp) {
			continue
		}

		if idx, data, ok := findInDiscoverRoots(activeList, imp); ok {
			scanned++
			key := activeList[idx].absDir
			if resolvedByActiveSet[key] == nil {
				resolvedByActiveSet[key] = make(map[string]struct{})
			}
			resolvedByActiveSet[key][imp] = struct{}{}
			for _, next := range extractProtoImports(data) {
				enqueue(next)
			}
			continue
		}

		if _, data, ok := findInDiscoverRoots(implicitList, imp); ok {
			scanned++
			for _, next := range extractProtoImports(data) {
				enqueue(next)
			}
			continue
		}

		unresolvedSet[imp] = struct{}{}
	}

	for dir, set := range resolvedByActiveSet {
		list := sortedKeys(set)
		result.ResolvedByActive[dir] = list
	}
	result.UnresolvedImports = sortedKeys(unresolvedSet)

	if len(result.UnresolvedImports) == 0 {
		return result, nil
	}

	// Pass 2: Build candidate directories within the detected project boundary and test unresolved imports.
	candSpecs := buildProjectCandidateSpecs(selectedPaths, projectRoot, nearestModRoot, activeKeySet)
	candRoots := make([]*discoverRoot, 0, len(candSpecs))
	defer func() { closeDiscoverRoots(candRoots) }()
	for _, spec := range candSpecs {
		r, err := os.OpenRoot(spec.absDir)
		if err != nil {
			continue
		}
		candRoots = append(candRoots, &discoverRoot{
			absDir:         spec.absDir,
			canonicalKey:   spec.canonicalKey,
			reason:         spec.reason,
			isAncestorRoot: spec.isAncestorRoot,
			root:           r,
		})
	}

	candResolved := make(map[int]map[string]struct{}, len(candRoots))
	stillUnresolvedSet := make(map[string]struct{})
	visited2 := make(map[string]struct{}, len(result.UnresolvedImports))
	queue2 := append([]string(nil), result.UnresolvedImports...)
	for _, imp := range queue2 {
		visited2[imp] = struct{}{}
	}
	enqueue2 := func(imp string) {
		clean, ok := cleanProtoImportPath(imp)
		if !ok {
			return
		}
		if _, seen := visited2[clean]; !seen {
			visited2[clean] = struct{}{}
			queue2 = append(queue2, clean)
		}
	}

	scanned2 := 0
	for len(queue2) > 0 && scanned2 < maxDiscoverFiles {
		imp := queue2[0]
		queue2 = queue2[1:]

		if isStandardOrEmbeddedProto(stdRes, imp) {
			continue
		}
		if _, _, ok := findInDiscoverRoots(activeList, imp); ok {
			continue
		}
		if _, _, ok := findInDiscoverRoots(implicitList, imp); ok {
			continue
		}

		if idx, data, ok := findInDiscoverRoots(candRoots, imp); ok {
			scanned2++
			if candResolved[idx] == nil {
				candResolved[idx] = make(map[string]struct{})
			}
			candResolved[idx][imp] = struct{}{}
			for _, next := range extractProtoImports(data) {
				enqueue2(next)
			}
			continue
		}

		stillUnresolvedSet[imp] = struct{}{}
	}

	candidates := make([]ProtoRootCandidate, 0, len(candResolved))
	for idx, set := range candResolved {
		cr := candRoots[idx]
		candidates = append(candidates, ProtoRootCandidate{
			Path:            cr.absDir,
			DisplayPath:     SafeDisplayPath(cr.absDir, projectRoot),
			Reason:          cr.reason,
			ResolvedImports: sortedKeys(set),
			Recommended:     true,
			isAncestorRoot:  cr.isAncestorRoot,
		})
	}
	slices.SortFunc(candidates, func(a, b ProtoRootCandidate) int {
		if a.isAncestorRoot != b.isAncestorRoot {
			if a.isAncestorRoot {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(len(b.ResolvedImports), len(a.ResolvedImports)); c != 0 {
			return c
		}
		return cmp.Compare(a.DisplayPath, b.DisplayPath)
	})

	result.Candidates = candidates
	result.StillUnresolved = sortedKeys(stillUnresolvedSet)
	return result, nil
}

// SafeDisplayPath formats a path for UI display without exposing raw absolute host paths.
// When baseDir is provided and absPath resides within baseDir, a slash-normalized relative path
// is returned; otherwise at most the last two path segments are returned.
func SafeDisplayPath(absPath, baseDir string) string {
	clean := filepath.Clean(absPath)
	if baseDir != "" {
		if rel, ok := relWithinRoot(baseDir, clean); ok {
			if rel == "." {
				return filepath.Base(filepath.Clean(baseDir))
			}
			return rel
		}
	}
	base := filepath.Base(clean)
	parent := filepath.Dir(clean)
	if parent == clean || parent == "." || parent == string(filepath.Separator) {
		return base
	}
	parentBase := filepath.Base(parent)
	if parentBase == "" || parentBase == "." || parentBase == string(filepath.Separator) {
		return base
	}
	return path.Join(parentBase, base)
}

type discoverRoot struct {
	absDir         string
	canonicalKey   string
	reason         string
	isAncestorRoot bool
	root           *os.Root
}

type candidateSpec struct {
	absDir         string
	canonicalKey   string
	reason         string
	isAncestorRoot bool
}

func openDiscoverRoots(dirs []string) ([]*discoverRoot, map[string]struct{}) {
	out := make([]*discoverRoot, 0, len(dirs))
	seen := make(map[string]struct{}, len(dirs))
	for _, d := range dirs {
		if d == "" {
			continue
		}
		abs, err := filepath.Abs(d)
		if err != nil {
			continue
		}
		key := canonicalDirKey(abs)
		if _, dup := seen[key]; dup {
			continue
		}
		r, err := os.OpenRoot(abs)
		if err != nil {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, &discoverRoot{
			absDir:       abs,
			canonicalKey: key,
			root:         r,
		})
	}
	return out, seen
}

func closeDiscoverRoots(roots []*discoverRoot) {
	for _, r := range roots {
		if r.root != nil {
			_ = r.root.Close()
		}
	}
}

func findInDiscoverRoots(roots []*discoverRoot, cleanImport string) (int, []byte, bool) {
	for i, r := range roots {
		data, err := readLimitedFromRoot(r.root, cleanImport)
		if err == nil {
			return i, data, true
		}
	}
	return -1, nil, false
}

func isPathWithinAny(targetPath string, roots []*discoverRoot) bool {
	for _, r := range roots {
		if _, ok := relWithinRoot(r.absDir, targetPath); ok {
			return true
		}
	}
	return false
}

func readLimitedFromRoot(root *os.Root, rel string) ([]byte, error) {
	f, err := root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, statErr := f.Stat()
	if statErr == nil && info.IsDir() {
		return nil, errors.New("path is directory")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxProtoFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxProtoFileBytes {
		return nil, fmt.Errorf("proto file %q exceeds %d bytes limit", rel, maxProtoFileBytes)
	}
	return data, nil
}

func newStandardAndEmbeddedResolver() protocompile.Resolver {
	embeddedRes := protocompile.ResolverFunc(func(name string) (protocompile.SearchResult, error) {
		clean := path.Clean(strings.TrimPrefix(name, "/"))
		if strings.HasPrefix(clean, "..") {
			return protocompile.SearchResult{}, protoregistry.NotFound
		}
		data, readErr := embeddedGoogleAPIs.ReadFile("googleapis/" + clean)
		if readErr != nil {
			return protocompile.SearchResult{}, protoregistry.NotFound
		}
		return protocompile.SearchResult{Source: bytes.NewReader(data)}, nil
	})
	return protocompile.WithStandardImports(embeddedRes)
}

func isStandardOrEmbeddedProto(res protocompile.Resolver, cleanImport string) bool {
	sr, err := res.FindFileByPath(cleanImport)
	if err != nil {
		return false
	}
	return sr.Source != nil || sr.AST != nil || sr.Proto != nil || sr.Desc != nil
}

func detectProjectRoots(selectedPaths []string) (projectRoot, nearestModRoot string) {
	startDir := commonStartDir(selectedPaths)
	if startDir == "" {
		return "", ""
	}
	homeDir, _ := os.UserHomeDir()
	homeKey := ""
	if homeDir != "" {
		homeKey = canonicalDirKey(homeDir)
	}

	var gitOrWorkRoot, modOrBufRoot, makeRoot string
	cur := startDir
	for range maxProjectWalkDepth {
		if homeKey != "" && canonicalDirKey(cur) == homeKey {
			break
		}
		if pathExists(filepath.Join(cur, ".git")) || pathExists(filepath.Join(cur, "buf.work.yaml")) {
			gitOrWorkRoot = cur
			break
		}
		if modOrBufRoot == "" && (pathExists(filepath.Join(cur, "go.mod")) || pathExists(filepath.Join(cur, "buf.yaml"))) {
			modOrBufRoot = cur
		}
		if makeRoot == "" && pathExists(filepath.Join(cur, "Makefile")) {
			makeRoot = cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}

	switch {
	case gitOrWorkRoot != "":
		projectRoot = gitOrWorkRoot
	case modOrBufRoot != "":
		projectRoot = modOrBufRoot
	case makeRoot != "":
		projectRoot = makeRoot
	}
	nearestModRoot = modOrBufRoot
	return projectRoot, nearestModRoot
}

func commonStartDir(selectedPaths []string) string {
	dirs := make([]string, 0, len(selectedPaths))
	for _, p := range selectedPaths {
		if p == "" {
			continue
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			continue
		}
		info, err := os.Stat(abs)
		if err != nil {
			continue
		}
		if info.IsDir() {
			dirs = append(dirs, abs)
		} else {
			dirs = append(dirs, filepath.Dir(abs))
		}
	}
	if len(dirs) == 0 {
		return ""
	}
	common := dirs[0]
	for _, d := range dirs[1:] {
		for {
			if _, ok := relWithinRoot(common, d); ok {
				break
			}
			parent := filepath.Dir(common)
			if parent == common {
				return dirs[0]
			}
			common = parent
		}
	}
	return common
}

func buildProjectCandidateSpecs(
	selectedPaths []string,
	projectRoot string,
	nearestModRoot string,
	activeKeySet map[string]struct{},
) []candidateSpec {
	var specs []candidateSpec
	seen := make(map[string]struct{}, len(activeKeySet)+24)
	for k := range activeKeySet {
		seen[k] = struct{}{}
	}

	addCandidate := func(dir, reason string, isAncestor bool) {
		clean := filepath.Clean(dir)
		info, err := os.Stat(clean)
		if err != nil || !info.IsDir() {
			return
		}
		key := canonicalDirKey(clean)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		specs = append(specs, candidateSpec{
			absDir:         clean,
			canonicalKey:   key,
			reason:         reason,
			isAncestorRoot: isAncestor,
		})
	}

	homeDir, _ := os.UserHomeDir()
	homeKey := ""
	if homeDir != "" {
		homeKey = canonicalDirKey(homeDir)
	}
	projectKey := ""
	if projectRoot != "" {
		projectKey = canonicalDirKey(projectRoot)
	}

	// 1. Ancestor directories of every selected path (closest first), bounded by projectRoot (or 4 levels if no marker).
	maxAncDepth := 4
	if projectRoot != "" {
		maxAncDepth = maxProjectWalkDepth
	}
	for _, raw := range selectedPaths {
		abs, err := filepath.Abs(raw)
		if err != nil {
			continue
		}
		start := abs
		if info, statErr := os.Stat(abs); statErr == nil && !info.IsDir() {
			start = filepath.Dir(abs)
		}
		cur := filepath.Dir(start)
		for range maxAncDepth {
			if cur == start {
				break
			}
			curKey := canonicalDirKey(cur)
			if homeKey != "" && curKey == homeKey {
				break
			}
			addCandidate(cur, "import root of selected files", true)
			if projectKey != "" && curKey == projectKey {
				break
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
	}

	// 2. Buf configuration directories & conventional project subdirectories.
	searchBases := make([]string, 0, 2)
	if nearestModRoot != "" {
		searchBases = append(searchBases, nearestModRoot)
	}
	if projectRoot != "" && canonicalDirKey(projectRoot) != canonicalDirKey(nearestModRoot) {
		searchBases = append(searchBases, projectRoot)
	}

	for _, base := range searchBases {
		for _, bufEntry := range parseBufConfigDirs(base) {
			addCandidate(bufEntry.absDir, bufEntry.reason, false)
		}
		for _, conv := range conventionalProtoRootDirs {
			addCandidate(filepath.Join(base, filepath.FromSlash(conv.rel)), conv.reason, false)
		}
	}

	return specs
}

type bufDirSpec struct {
	absDir string
	reason string
}

// parseBufConfigDirs reads buf.work.yaml and buf.yaml inside baseDir using os.Root
// and returns contained directory paths referenced in directories/roots/modules.
func parseBufConfigDirs(baseDir string) []bufDirSpec {
	root, err := os.OpenRoot(baseDir)
	if err != nil {
		return nil
	}
	defer func() { _ = root.Close() }()

	var out []bufDirSpec
	for _, name := range []string{"buf.work.yaml", "buf.yaml"} {
		data, readErr := readLimitedFromRoot(root, name)
		if readErr != nil {
			continue
		}
		reason := "from " + name
		for _, rel := range extractBufYAMLDirs(data) {
			clean := filepath.Clean(filepath.FromSlash(rel))
			if clean == "" || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || filepath.IsAbs(clean) {
				continue
			}
			abs := filepath.Join(baseDir, clean)
			out = append(out, bufDirSpec{absDir: abs, reason: reason})
		}
	}
	return out
}

// extractBufYAMLDirs extracts relative directory entries from buf.work.yaml (directories:)
// and buf.yaml v1 (build.roots:) / v2 (modules: - path:).
func extractBufYAMLDirs(data []byte) []string {
	var dirs []string
	scanner := bufio.NewScanner(bytes.NewReader(data))
	section := ""
	sectionIndent := -1

	for scanner.Scan() {
		rawLine := scanner.Text()
		// Strip inline comments outside quotes.
		if idx := strings.Index(rawLine, "#"); idx >= 0 {
			rawLine = rawLine[:idx]
		}
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" {
			continue
		}
		indent := len(rawLine) - len(strings.TrimLeft(rawLine, " \t"))
		if section != "" && indent <= sectionIndent && !strings.HasPrefix(trimmed, "-") {
			section = ""
			sectionIndent = -1
		}

		switch trimmed {
		case "directories:":
			section = "list"
			sectionIndent = indent
			continue
		case "roots:":
			section = "list"
			sectionIndent = indent
			continue
		case "modules:":
			section = "modules"
			sectionIndent = indent
			continue
		}

		switch section {
		case "list":
			if after, ok := strings.CutPrefix(trimmed, "-"); ok {
				val := trimYAMLQuote(strings.TrimSpace(after))
				if val != "" {
					dirs = append(dirs, val)
				}
			}
		case "modules":
			if after, ok := strings.CutPrefix(trimmed, "-"); ok {
				rest := strings.TrimSpace(after)
				if p, ok := strings.CutPrefix(rest, "path:"); ok {
					if val := trimYAMLQuote(strings.TrimSpace(p)); val != "" {
						dirs = append(dirs, val)
					}
				}
			} else if p, ok := strings.CutPrefix(trimmed, "path:"); ok {
				if val := trimYAMLQuote(strings.TrimSpace(p)); val != "" {
					dirs = append(dirs, val)
				}
			}
		}
	}
	return dirs
}

func trimYAMLQuote(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1]
	}
	return s
}

// extractProtoImports scans top-level protobuf import statements while skipping
// line comments, block comments, string literals, and braced declaration bodies.
func extractProtoImports(src []byte) []string {
	var imports []string
	n := len(src)
	i := 0
	braceDepth := 0

	skipSpaceAndComments := func() {
		for i < n {
			c := src[i]
			if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
				i++
				continue
			}
			if c == '/' && i+1 < n && src[i+1] == '/' {
				i += 2
				for i < n && src[i] != '\n' {
					i++
				}
				continue
			}
			if c == '/' && i+1 < n && src[i+1] == '*' {
				i += 2
				for i+1 < n && (src[i] != '*' || src[i+1] != '/') {
					i++
				}
				if i+1 < n {
					i += 2
				} else {
					i = n
				}
				continue
			}
			break
		}
	}

	readString := func() (string, bool) {
		if i >= n || (src[i] != '"' && src[i] != '\'') {
			return "", false
		}
		quote := src[i]
		i++
		start := i
		for i < n {
			if src[i] == '\\' && i+1 < n {
				i += 2
				continue
			}
			if src[i] == quote {
				val := string(src[start:i])
				i++
				return val, true
			}
			if src[i] == '\n' {
				break
			}
			i++
		}
		return "", false
	}

	readIdent := func() string {
		start := i
		for i < n && isProtoIdentChar(src[i]) {
			i++
		}
		return string(src[start:i])
	}

	for i < n {
		skipSpaceAndComments()
		if i >= n {
			break
		}
		c := src[i]
		switch {
		case c == '{':
			braceDepth++
			i++
		case c == '}':
			if braceDepth > 0 {
				braceDepth--
			}
			i++
		case c == '"' || c == '\'':
			_, _ = readString()
		case braceDepth == 0 && isProtoIdentStart(c):
			ident := readIdent()
			if ident != "import" {
				continue
			}
			skipSpaceAndComments()
			if i < n && isProtoIdentStart(src[i]) {
				mod := readIdent()
				if mod != "public" && mod != "weak" {
					continue
				}
				skipSpaceAndComments()
			}
			if val, ok := readString(); ok {
				imports = append(imports, val)
			}
		default:
			i++
		}
	}
	return imports
}

func isProtoIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isProtoIdentChar(b byte) bool {
	return isProtoIdentStart(b) || (b >= '0' && b <= '9')
}

func cleanProtoImportPath(imp string) (string, bool) {
	imp = strings.TrimSpace(imp)
	if imp == "" || strings.HasPrefix(imp, "/") || strings.Contains(imp, "\\") {
		return "", false
	}
	clean := path.Clean(imp)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", false
	}
	return clean, true
}

func canonicalDirKey(dir string) string {
	if dir == "" {
		return ""
	}
	clean := filepath.Clean(dir)
	if realPath, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(realPath)
	}
	return clean
}

func pathExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func sortedKeys(m map[string]struct{}) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
