package importer

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/bufbuild/protocompile"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/zond-app/zond/internal/domain"
)

//go:embed googleapis/google/api/*.proto googleapis/google/rpc/*.proto
var embeddedGoogleAPIs embed.FS

const (
	maxProtoFileBytes = 8 * 1024 * 1024
	maxTemplateDepth  = 6
)

// ImportSnapshot is the unified output produced by Proto, Reflection, or OpenAPI importers.
type ImportSnapshot struct {
	Operations       []domain.Operation
	DescriptorSetB64 string
	ContentHash      string
	TrackedFiles     []domain.TrackedRef
	ETag             string
	LastModified     string
	NotModified      bool
}

// ImportProtoFiles compiles local .proto files (or directories) using protocompile
// with os.Root containment, embedded google/api & google/rpc protos, and standard well-known types.
func ImportProtoFiles(
	ctx context.Context,
	sourceID string,
	resolvedFiles []string,
	resolvedRoots []string,
) (ImportSnapshot, error) {
	if len(resolvedFiles) == 0 {
		return ImportSnapshot{}, errors.New("no .proto files configured for source")
	}

	// Build deduplicated ordered list of import roots.
	rootDirs := make([]string, 0, len(resolvedRoots)+len(resolvedFiles))
	seenRoots := make(map[string]struct{}, len(resolvedRoots)+len(resolvedFiles))
	addRoot := func(dir string) {
		clean := filepath.Clean(dir)
		if _, ok := seenRoots[clean]; !ok {
			seenRoots[clean] = struct{}{}
			rootDirs = append(rootDirs, clean)
		}
	}
	for _, r := range resolvedRoots {
		if r != "" {
			addRoot(r)
		}
	}

	// Collect target files; if a path is a directory, collect all *.proto within it safely.
	targetRelFiles := make([]string, 0, len(resolvedFiles))
	seenTargets := make(map[string]struct{}, len(resolvedFiles))
	for _, rawPath := range resolvedFiles {
		info, err := os.Stat(rawPath)
		if err != nil {
			return ImportSnapshot{}, fmt.Errorf("stat proto source %q: %w", rawPath, err)
		}
		if info.IsDir() {
			relPrefix := ""
			matchedRoot := false
			for _, r := range rootDirs {
				if rel, ok := relWithinRoot(r, rawPath); ok {
					relPrefix = rel
					matchedRoot = true
					break
				}
			}
			if !matchedRoot {
				addRoot(rawPath)
			}
			dirFiles, walkErr := collectProtoDirFiles(rawPath)
			if walkErr != nil {
				return ImportSnapshot{}, walkErr
			}
			for _, f := range dirFiles {
				norm := f
				if matchedRoot && relPrefix != "" && relPrefix != "." {
					norm = path.Clean(path.Join(relPrefix, f))
				}
				if _, ok := seenTargets[norm]; !ok {
					seenTargets[norm] = struct{}{}
					targetRelFiles = append(targetRelFiles, norm)
				}
			}
			continue
		}

		// Determine relative path against one of the roots; if none matches, add parent dir as a root.
		relPath := ""
		for _, r := range rootDirs {
			if rel, ok := relWithinRoot(r, rawPath); ok {
				relPath = rel
				break
			}
		}
		if relPath == "" {
			parent := filepath.Dir(rawPath)
			addRoot(parent)
			relPath = filepath.Base(rawPath)
		}
		norm := path.Clean(relPath)
		if _, ok := seenTargets[norm]; !ok {
			seenTargets[norm] = struct{}{}
			targetRelFiles = append(targetRelFiles, norm)
		}
	}

	if len(targetRelFiles) == 0 {
		return ImportSnapshot{}, errors.New("no .proto files found in configured source")
	}
	slices.Sort(targetRelFiles)

	// Open os.Root handles for every import root so symlinks cannot escape.
	fsResolver, err := newOSRootResolver(rootDirs)
	if err != nil {
		return ImportSnapshot{}, err
	}
	defer fsResolver.Close()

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

	compiler := protocompile.Compiler{
		Resolver: protocompile.WithStandardImports(protocompile.CompositeResolver{
			fsResolver,
			embeddedRes,
		}),
	}

	compiled, err := compiler.Compile(ctx, targetRelFiles...)
	if err != nil {
		return ImportSnapshot{}, formatProtoCompileError(err)
	}

	fds := buildDescriptorSetFromCompiled(compiled)
	ops, descB64, hash, err := CatalogFromDescriptorSet(sourceID, fds)
	if err != nil {
		return ImportSnapshot{}, err
	}

	return ImportSnapshot{
		Operations:       ops,
		DescriptorSetB64: descB64,
		ContentHash:      hash,
		TrackedFiles:     fsResolver.TrackedFiles(),
	}, nil
}

// CatalogFromDescriptorSet builds normalized unary gRPC operations and a stripped
// base64 FileDescriptorSet from a FileDescriptorSet (used by both Proto files and Reflection).
func CatalogFromDescriptorSet(sourceID string, fds *descriptorpb.FileDescriptorSet) ([]domain.Operation, string, string, error) {
	if fds == nil || len(fds.File) == 0 {
		return nil, "", "", errors.New("empty FileDescriptorSet")
	}

	// Strip source code info (comments) and deduplicate/sort files deterministically.
	stripped := StripDescriptorSet(fds)
	files, err := protodesc.NewFiles(stripped)
	if err != nil {
		return nil, "", "", fmt.Errorf("build protobuf file registry: %w", err)
	}

	var ops []domain.Operation
	files.RangeFiles(func(fd protoreflect.FileDescriptor) bool {
		services := fd.Services()
		for i := range services.Len() {
			sd := services.Get(i)
			svcName := string(sd.FullName())
			// Skip internal gRPC reflection services from the user catalog.
			if strings.HasPrefix(svcName, "grpc.reflection.") {
				continue
			}
			methods := sd.Methods()
			for j := range methods.Len() {
				md := methods.Get(j)
				// V1 boundary: unary gRPC only.
				if md.IsStreamingClient() || md.IsStreamingServer() {
					continue
				}
				fullMethod := fmt.Sprintf("/%s/%s", svcName, md.Name())
				schema := collectProtoOperationSchema(md)
				defaultBody := buildMessageJSONTemplate(md.Input(), 0, make(map[protoreflect.FullName]int), false)
				ops = append(ops, domain.Operation{
					Key:              sourceID + ":" + fullMethod,
					SourceID:         sourceID,
					Protocol:         domain.ProtocolGRPC,
					Group:            svcName,
					Name:             string(md.Name()),
					Deprecated:       schema.deprecated,
					Method:           "UNARY",
					Path:             fullMethod,
					DefaultBody:      defaultBody,
					RequestType:      string(md.Input().FullName()),
					ResponseType:     string(md.Output().FullName()),
					FieldTypes:       schema.fieldTypes,
					EnumValues:       schema.enumValues,
					OneofGroups:      schema.oneofGroups,
					DeprecatedFields: schema.deprecatedFields,
					DeprecatedEnums:  schema.deprecatedEnums,
					FieldAliases:     schema.fieldAliases,
				})
			}
		}
		return true
	})

	slices.SortFunc(ops, func(a, b domain.Operation) int { return cmp.Compare(a.Key, b.Key) })

	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(stripped)
	if err != nil {
		return nil, "", "", fmt.Errorf("marshal FileDescriptorSet: %w", err)
	}
	sum := sha256.Sum256(raw)
	return ops, base64.StdEncoding.EncodeToString(raw), hex.EncodeToString(sum[:]), nil
}

// StripDescriptorSet removes source code info (comments/locations) and deduplicates files
// so exported bundles contain no comments or absolute host paths (§6).
func StripDescriptorSet(fds *descriptorpb.FileDescriptorSet) *descriptorpb.FileDescriptorSet {
	seen := make(map[string]struct{}, len(fds.File))
	files := make([]*descriptorpb.FileDescriptorProto, 0, len(fds.File))
	for _, f := range fds.File {
		if f == nil || f.GetName() == "" {
			continue
		}
		name := filepath.ToSlash(f.GetName())
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		cp, ok := proto.Clone(f).(*descriptorpb.FileDescriptorProto)
		if !ok {
			continue
		}
		cp.SourceCodeInfo = nil
		// Strip any leading drive/root prefix from file name if present.
		cp.Name = new(strings.TrimLeft(name, "/"))
		files = append(files, cp)
	}
	// Preserve topological dependency order so protodesc.NewFiles succeeds cleanly.
	ordered := topoSortFileDescriptors(files)
	return &descriptorpb.FileDescriptorSet{File: ordered}
}

func topoSortFileDescriptors(files []*descriptorpb.FileDescriptorProto) []*descriptorpb.FileDescriptorProto {
	byName := make(map[string]*descriptorpb.FileDescriptorProto, len(files))
	names := make([]string, 0, len(files))
	for _, f := range files {
		byName[f.GetName()] = f
		names = append(names, f.GetName())
	}
	slices.Sort(names)

	visited := make(map[string]bool, len(files))
	ordered := make([]*descriptorpb.FileDescriptorProto, 0, len(files))

	var visit func(string)
	visit = func(name string) {
		if visited[name] {
			return
		}
		f, ok := byName[name]
		if !ok {
			return
		}
		visited[name] = true
		for _, dep := range f.GetDependency() {
			visit(strings.TrimLeft(filepath.ToSlash(dep), "/"))
		}
		ordered = append(ordered, f)
	}

	for _, n := range names {
		visit(n)
	}
	return ordered
}

// buildDescriptorSetFromCompiled extracts all FileDescriptorProtos (including transitive imports).
func buildDescriptorSetFromCompiled[T protoreflect.FileDescriptor](compiled []T) *descriptorpb.FileDescriptorSet {
	out := &descriptorpb.FileDescriptorSet{}
	seen := make(map[string]struct{})
	var collect func(fd protoreflect.FileDescriptor)
	collect = func(fd protoreflect.FileDescriptor) {
		if _, ok := seen[fd.Path()]; ok {
			return
		}
		seen[fd.Path()] = struct{}{}
		imports := fd.Imports()
		for i := range imports.Len() {
			collect(imports.Get(i).FileDescriptor)
		}
		out.File = append(out.File, protodesc.ToFileDescriptorProto(fd))
	}
	for _, f := range compiled {
		collect(f)
	}
	return out
}

// osRootResolver resolves .proto imports strictly inside os.Root boundaries and records
// every read file for change detection (§4.1 & §7).
type osRootResolver struct {
	roots   []*rootEntry
	mu      sync.Mutex
	tracked map[string]domain.TrackedRef
}

type rootEntry struct {
	absDir string
	root   *os.Root
}

func newOSRootResolver(dirs []string) (*osRootResolver, error) {
	entries := make([]*rootEntry, 0, len(dirs))
	for _, d := range dirs {
		r, err := os.OpenRoot(d)
		if err != nil {
			for _, prev := range entries {
				_ = prev.root.Close()
			}
			return nil, fmt.Errorf("open import root %q: %w", d, err)
		}
		entries = append(entries, &rootEntry{absDir: d, root: r})
	}
	return &osRootResolver{
		roots:   entries,
		tracked: make(map[string]domain.TrackedRef),
	}, nil
}

func (r *osRootResolver) Close() {
	for _, e := range r.roots {
		_ = e.root.Close()
	}
}

func (r *osRootResolver) FindFileByPath(name string) (protocompile.SearchResult, error) {
	clean := path.Clean(strings.TrimPrefix(filepath.ToSlash(name), "/"))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return protocompile.SearchResult{}, protoregistry.NotFound
	}
	for _, entry := range r.roots {
		f, err := entry.root.Open(clean)
		if err != nil {
			continue
		}
		info, statErr := f.Stat()
		data, readErr := io.ReadAll(io.LimitReader(f, maxProtoFileBytes+1))
		_ = f.Close()
		if readErr != nil {
			return protocompile.SearchResult{}, readErr
		}
		if len(data) > maxProtoFileBytes {
			return protocompile.SearchResult{}, fmt.Errorf("proto file %q exceeds %d bytes limit", clean, maxProtoFileBytes)
		}
		absPath := filepath.Join(entry.absDir, filepath.FromSlash(clean))
		sum := sha256.Sum256(data)
		var sz, mod int64
		if statErr == nil {
			sz = info.Size()
			mod = info.ModTime().UnixNano()
		}
		r.mu.Lock()
		r.tracked[absPath] = domain.TrackedRef{
			Path:      absPath,
			Size:      sz,
			ModUnixNS: mod,
			SHA256:    hex.EncodeToString(sum[:]),
		}
		r.mu.Unlock()
		return protocompile.SearchResult{Source: bytes.NewReader(data)}, nil
	}
	return protocompile.SearchResult{}, protoregistry.NotFound
}

func (r *osRootResolver) TrackedFiles() []domain.TrackedRef {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]domain.TrackedRef, 0, len(r.tracked))
	for _, ref := range r.tracked {
		out = append(out, ref)
	}
	slices.SortFunc(out, func(a, b domain.TrackedRef) int { return cmp.Compare(a.Path, b.Path) })
	return out
}

func collectProtoDirFiles(dir string) ([]string, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open proto root %q: %w", dir, err)
	}
	defer func() { _ = root.Close() }()

	var files []string
	err = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !d.IsDir() && strings.HasSuffix(d.Name(), ".proto") {
			files = append(files, path.Clean(filepath.ToSlash(p)))
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk proto dir %q: %w", dir, err)
	}
	return files, nil
}

func relWithinRoot(rootDir, targetPath string) (string, bool) {
	cleanRoot := filepath.Clean(rootDir)
	cleanTarget := filepath.Clean(targetPath)
	if rel, err := filepath.Rel(cleanRoot, cleanTarget); err == nil && isContainedRelPath(rel) {
		return filepath.ToSlash(rel), true
	}
	realRoot, rErr := filepath.EvalSymlinks(cleanRoot)
	realTarget, tErr := filepath.EvalSymlinks(cleanTarget)
	if rErr == nil && tErr == nil {
		if rel, err := filepath.Rel(realRoot, realTarget); err == nil && isContainedRelPath(rel) {
			return filepath.ToSlash(rel), true
		}
	}
	return "", false
}

func isContainedRelPath(rel string) bool {
	return rel != "" && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func formatProtoCompileError(err error) error {
	msg := err.Error()
	if strings.Contains(msg, "not found") || strings.Contains(msg, "no such file") || strings.Contains(msg, "could not resolve") {
		return fmt.Errorf("%s — import not found, add an import root", msg)
	}
	return err
}

// EnrichCollectionFromDescriptors populates gRPC operation schema metadata
// (oneof groups, deprecated flags/fields/enums, and snake_case field aliases)
// from col.DescriptorSetB64 in memory so existing workspaces gain editor diagnostics
// without requiring a manual re-sync.
func EnrichCollectionFromDescriptors(col domain.Collection) domain.Collection {
	if strings.TrimSpace(col.DescriptorSetB64) == "" || len(col.Operations) == 0 {
		return col
	}
	hasGRPC := false
	for _, op := range col.Operations {
		if op.Protocol == domain.ProtocolGRPC {
			hasGRPC = true
			break
		}
	}
	if !hasGRPC {
		return col
	}

	raw, err := base64.StdEncoding.DecodeString(col.DescriptorSetB64)
	if err != nil {
		return col
	}
	var fds descriptorpb.FileDescriptorSet
	if err := proto.Unmarshal(raw, &fds); err != nil {
		return col
	}
	files, err := protodesc.NewFiles(&fds)
	if err != nil {
		return col
	}

	ops := slices.Clone(col.Operations)
	for i := range ops {
		op := &ops[i]
		if op.Protocol != domain.ProtocolGRPC {
			continue
		}
		md := findProtoMethod(files, op.Path)
		if md == nil {
			continue
		}
		schema := collectProtoOperationSchema(md)
		op.Deprecated = schema.deprecated
		op.OneofGroups = schema.oneofGroups
		op.DeprecatedFields = schema.deprecatedFields
		op.DeprecatedEnums = schema.deprecatedEnums
		op.FieldAliases = schema.fieldAliases
	}
	col.Operations = ops
	return col
}

func findProtoMethod(files *protoregistry.Files, fullMethod string) protoreflect.MethodDescriptor {
	trimmed := strings.TrimPrefix(strings.TrimSpace(fullMethod), "/")
	svcName, methodName, ok := strings.Cut(trimmed, "/")
	if !ok || svcName == "" || methodName == "" || strings.Contains(methodName, "/") {
		return nil
	}
	desc, err := files.FindDescriptorByName(protoreflect.FullName(svcName))
	if err != nil {
		return nil
	}
	sd, ok := desc.(protoreflect.ServiceDescriptor)
	if !ok {
		return nil
	}
	return sd.Methods().ByName(protoreflect.Name(methodName))
}

type protoOperationSchema struct {
	deprecated       bool
	fieldTypes       map[string]string
	enumValues       map[string][]string
	oneofGroups      []domain.OneofGroup
	deprecatedFields []string
	deprecatedEnums  map[string][]string
	fieldAliases     map[string]string
	seenOneofs       map[string]struct{}
	seenDeprecated   map[string]struct{}
}

func collectProtoOperationSchema(md protoreflect.MethodDescriptor) protoOperationSchema {
	s := protoOperationSchema{
		deprecated:      isMethodDeprecated(md),
		fieldTypes:      make(map[string]string),
		enumValues:      make(map[string][]string),
		deprecatedEnums: make(map[string][]string),
		fieldAliases:    make(map[string]string),
		seenOneofs:      make(map[string]struct{}),
		seenDeprecated:  make(map[string]struct{}),
	}
	s.collectMessage(md.Input(), "", 0, make(map[protoreflect.FullName]int))
	slices.Sort(s.deprecatedFields)
	slices.SortFunc(s.oneofGroups, func(a, b domain.OneofGroup) int {
		if c := cmp.Compare(a.ParentPath, b.ParentPath); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})
	if len(s.deprecatedEnums) == 0 {
		s.deprecatedEnums = nil
	}
	if len(s.fieldAliases) == 0 {
		s.fieldAliases = nil
	}
	return s
}

func (s *protoOperationSchema) collectMessage(
	md protoreflect.MessageDescriptor,
	prefix string,
	depth int,
	seen map[protoreflect.FullName]int,
) {
	if depth > maxTemplateDepth || seen[md.FullName()] > 1 {
		return
	}
	seen[md.FullName()]++
	defer func() { seen[md.FullName()]-- }()

	oneofs := md.Oneofs()
	for i := range oneofs.Len() {
		oo := oneofs.Get(i)
		if oo.IsSynthetic() {
			continue
		}
		groupKey := prefix + ":" + string(oo.Name())
		if _, exists := s.seenOneofs[groupKey]; exists {
			continue
		}
		s.seenOneofs[groupKey] = struct{}{}

		ooFields := oo.Fields()
		group := domain.OneofGroup{
			ParentPath: prefix,
			Name:       string(oo.Name()),
			Fields:     make([]domain.OneofField, 0, ooFields.Len()),
		}
		for j := range ooFields.Len() {
			f := ooFields.Get(j)
			jsonName := f.JSONName()
			protoName := string(f.Name())
			alias := ""
			if protoName != jsonName {
				alias = protoName
			}
			sampleVal := sampleFieldValue(f, depth, maps.Clone(seen), false)
			group.Fields = append(group.Fields, domain.OneofField{
				JSONName:   jsonName,
				ProtoName:  alias,
				Deprecated: isFieldDeprecated(f),
				SampleJSON: marshalSampleValueJSON(sampleVal),
			})
		}
		if len(group.Fields) > 0 {
			s.oneofGroups = append(s.oneofGroups, group)
		}
	}

	fields := md.Fields()
	for i := range fields.Len() {
		f := fields.Get(i)
		jsonName := f.JSONName()
		protoName := string(f.Name())
		key := jsonName
		if prefix != "" {
			key = prefix + "." + jsonName
		}
		if protoName != jsonName {
			aliasKey := protoName
			if prefix != "" {
				aliasKey = prefix + "." + protoName
			}
			s.fieldAliases[aliasKey] = jsonName
		}
		if isFieldDeprecated(f) {
			if _, ok := s.seenDeprecated[key]; !ok {
				s.seenDeprecated[key] = struct{}{}
				s.deprecatedFields = append(s.deprecatedFields, key)
			}
		}

		kindStr := f.Kind().String()
		if f.IsList() {
			kindStr = "list<" + kindStr + ">"
		} else if f.IsMap() {
			kindStr = "map<" + f.MapKey().Kind().String() + "," + f.MapValue().Kind().String() + ">"
		}
		s.fieldTypes[key] = kindStr

		if f.Kind() == protoreflect.EnumKind {
			vals := f.Enum().Values()
			names := make([]string, 0, vals.Len())
			var depVals []string
			for j := range vals.Len() {
				ev := vals.Get(j)
				evName := string(ev.Name())
				names = append(names, evName)
				if isEnumValueDeprecated(ev) {
					depVals = append(depVals, evName)
				}
			}
			s.enumValues[key] = names
			if len(depVals) > 0 {
				s.deprecatedEnums[key] = depVals
			}
		} else if f.Kind() == protoreflect.MessageKind && !f.IsMap() && !isWellKnownScalarMessage(f.Message().FullName()) {
			s.collectMessage(f.Message(), key, depth+1, seen)
		}
	}
}

func isFieldDeprecated(f protoreflect.FieldDescriptor) bool {
	if opts, ok := f.Options().(*descriptorpb.FieldOptions); ok && opts != nil {
		return opts.GetDeprecated()
	}
	return false
}

func isMethodDeprecated(md protoreflect.MethodDescriptor) bool {
	if opts, ok := md.Options().(*descriptorpb.MethodOptions); ok && opts != nil {
		return opts.GetDeprecated()
	}
	return false
}

func isEnumValueDeprecated(ev protoreflect.EnumValueDescriptor) bool {
	if opts, ok := ev.Options().(*descriptorpb.EnumValueOptions); ok && opts != nil {
		return opts.GetDeprecated()
	}
	return false
}

func marshalSampleValueJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return `""`
	}
	return string(b)
}

func buildMessageJSONTemplate(md protoreflect.MessageDescriptor, depth int, seen map[protoreflect.FullName]int, includeDeprecated bool) string {
	val := buildMessageTemplateMap(md, depth, seen, includeDeprecated)
	b, err := json.MarshalIndent(val, "", "  ")
	if err != nil {
		return "{}"
	}
	return string(b)
}

func buildMessageTemplateMap(md protoreflect.MessageDescriptor, depth int, seen map[protoreflect.FullName]int, includeDeprecated bool) map[string]any {
	if depth > maxTemplateDepth || seen[md.FullName()] > 0 {
		return map[string]any{}
	}
	seen[md.FullName()]++
	defer func() { seen[md.FullName()]-- }()

	// Pick at most one branch per real oneof so generated body is always valid
	// ProtoJSON (synthetic proto3 optional oneofs are unaffected).
	// Non-deprecated branches are always preferred; deprecated-only oneofs are
	// omitted unless includeDeprecated is true.
	chosenOneofField := make(map[protoreflect.FullName]protoreflect.FieldNumber)
	oneofs := md.Oneofs()
	for i := range oneofs.Len() {
		oo := oneofs.Get(i)
		if oo.IsSynthetic() {
			continue
		}
		ooFields := oo.Fields()
		var firstFallback protoreflect.FieldNumber
		for j := range ooFields.Len() {
			f := ooFields.Get(j)
			if firstFallback == 0 {
				firstFallback = f.Number()
			}
			if !isFieldDeprecated(f) {
				chosenOneofField[oo.FullName()] = f.Number()
				break
			}
		}
		if includeDeprecated && chosenOneofField[oo.FullName()] == 0 && firstFallback != 0 {
			chosenOneofField[oo.FullName()] = firstFallback
		}
	}

	fields := md.Fields()
	out := make(map[string]any, fields.Len())
	for i := range fields.Len() {
		f := fields.Get(i)
		if oo := f.ContainingOneof(); oo != nil && !oo.IsSynthetic() {
			if chosenOneofField[oo.FullName()] != f.Number() {
				continue
			}
		} else if !includeDeprecated && isFieldDeprecated(f) && f.Cardinality() != protoreflect.Required {
			continue
		}
		out[f.JSONName()] = sampleFieldValue(f, depth, seen, includeDeprecated)
	}
	return out
}

func sampleFieldValue(f protoreflect.FieldDescriptor, depth int, seen map[protoreflect.FullName]int, includeDeprecated bool) any {
	if f.IsMap() {
		return map[string]any{}
	}
	if f.IsList() {
		return []any{}
	}
	switch f.Kind() {
	case protoreflect.BoolKind:
		return false
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind,
		protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return 0
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind,
		protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		// ProtoJSON represents 64-bit integers as strings (§5).
		return "0"
	case protoreflect.FloatKind, protoreflect.DoubleKind:
		return 0.0
	case protoreflect.StringKind:
		return ""
	case protoreflect.BytesKind:
		return ""
	case protoreflect.EnumKind:
		vals := f.Enum().Values()
		for i := range vals.Len() {
			ev := vals.Get(i)
			if !isEnumValueDeprecated(ev) {
				return string(ev.Name())
			}
		}
		if vals.Len() > 0 {
			return string(vals.Get(0).Name())
		}
		return ""
	case protoreflect.MessageKind:
		fn := f.Message().FullName()
		switch fn {
		case "google.protobuf.Timestamp":
			return "2026-01-01T00:00:00Z"
		case "google.protobuf.Duration":
			return "0s"
		case "google.protobuf.FieldMask":
			return ""
		case "google.protobuf.Any":
			return map[string]any{"@type": ""}
		case "google.protobuf.Struct":
			return map[string]any{}
		case "google.protobuf.ListValue":
			return []any{}
		case "google.protobuf.Value":
			return nil
		case "google.protobuf.BoolValue":
			return false
		case "google.protobuf.Int32Value", "google.protobuf.UInt32Value":
			return 0
		case "google.protobuf.Int64Value", "google.protobuf.UInt64Value":
			return "0"
		case "google.protobuf.FloatValue", "google.protobuf.DoubleValue":
			return 0.0
		case "google.protobuf.StringValue", "google.protobuf.BytesValue":
			return ""
		default:
			return buildMessageTemplateMap(f.Message(), depth+1, seen, includeDeprecated)
		}
	default:
		return nil
	}
}

func isWellKnownScalarMessage(fn protoreflect.FullName) bool {
	switch fn {
	case "google.protobuf.Timestamp", "google.protobuf.Duration",
		"google.protobuf.FieldMask", "google.protobuf.Any",
		"google.protobuf.Struct", "google.protobuf.ListValue",
		"google.protobuf.Value", "google.protobuf.Empty",
		"google.protobuf.BoolValue", "google.protobuf.Int32Value",
		"google.protobuf.UInt32Value", "google.protobuf.Int64Value",
		"google.protobuf.UInt64Value", "google.protobuf.FloatValue",
		"google.protobuf.DoubleValue", "google.protobuf.StringValue",
		"google.protobuf.BytesValue":
		return true
	default:
		return false
	}
}
