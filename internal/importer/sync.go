package importer

import (
	"cmp"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/zond-app/zond/internal/domain"
)

// SourceFilesChanged checks whether any tracked file (or file set in watched directories)
// has changed content. It checks mtime+size first and computes SHA-256 only when needed (§4.1).
func SourceFilesChanged(tracked []domain.TrackedRef, dirPaths []string) (bool, error) {
	if len(tracked) == 0 && len(dirPaths) == 0 {
		return false, nil
	}

	trackedSet := make(map[string]domain.TrackedRef, len(tracked))
	for _, ref := range tracked {
		trackedSet[ref.Path] = ref
		info, err := os.Stat(ref.Path)
		if err != nil {
			// File deleted or inaccessible -> trigger sync so error or removal is surfaced.
			return true, nil //nolint:nilerr // missing file should trigger sync, not abort check
		}
		if info.Size() == ref.Size && info.ModTime().UnixNano() == ref.ModUnixNS {
			continue
		}
		data, err := os.ReadFile(ref.Path)
		if err != nil {
			return true, nil //nolint:nilerr // unreadable file should trigger sync error handling
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != ref.SHA256 {
			return true, nil
		}
	}

	// Check if new .proto files appeared in watched directories.
	for _, dir := range dirPaths {
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			continue
		}
		changed := false
		_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() {
				return nil //nolint:nilerr // skip unreadable entries while scanning for new .proto files
			}
			if strings.HasSuffix(d.Name(), ".proto") {
				abs, absErr := filepath.Abs(p)
				if absErr == nil {
					if _, ok := trackedSet[abs]; !ok {
						changed = true
					}
				}
			}
			return nil
		})
		if changed {
			return true, nil
		}
	}

	return false, nil
}

// MergeCatalog atomically merges a freshly built ImportSnapshot into a copy of col
// without losing user variants or manual requests (§4.6, §4.7).
func MergeCatalog(
	col domain.Collection,
	sourceID string,
	snap ImportSnapshot,
	schemaOrigin string,
) (domain.Collection, domain.SyncResult) {
	res := domain.SyncResult{
		SourceID:     sourceID,
		SchemaOrigin: schemaOrigin,
	}

	if snap.NotModified {
		return col, res
	}

	// Locate source metadata.
	srcIdx := -1
	for i := range col.Sources {
		if col.Sources[i].ID == sourceID {
			srcIdx = i
			break
		}
	}
	unchanged := srcIdx >= 0 && col.Sources[srcIdx].ContentHash != "" && col.Sources[srcIdx].ContentHash == snap.ContentHash && !col.Sources[srcIdx].Stale
	if unchanged {
		// Content hash unchanged -> zero diff!
		return col, res
	}

	// Index existing operations for this source and keep other sources untouched.
	oldByKey := make(map[string]domain.Operation, len(col.Operations))
	otherOps := make([]domain.Operation, 0, len(col.Operations))
	for _, op := range col.Operations {
		if op.SourceID == sourceID {
			oldByKey[op.Key] = op
		} else {
			otherOps = append(otherOps, op)
		}
	}

	newByKey := make(map[string]domain.Operation, len(snap.Operations))
	for _, op := range snap.Operations {
		newByKey[op.Key] = op
		if prev, existed := oldByKey[op.Key]; !existed {
			res.AddedOps = append(res.AddedOps, op.Key)
		} else if !operationsEqual(prev, op) {
			res.UpdatedOps = append(res.UpdatedOps, op.Key)
		}
	}

	// Prepare optional descriptor files for strict gRPC ProtoJSON variant validation.
	var protoFiles *protoregistry.Files
	var protoResolver *dynamicpb.Types
	if snap.DescriptorSetB64 != "" {
		if f, dyn, err := loadProtoDescriptors(snap.DescriptorSetB64); err == nil {
			protoFiles = f
			protoResolver = dyn
		}
	}

	// Partition variants: check surviving variants for breaking changes, archive variants
	// whose operations disappeared.
	survivingVariants := make([]domain.Variant, 0, len(col.Variants))
	archivedByOp := make(map[string][]domain.Variant)

	for _, v := range col.Variants {
		oldOp, belongsToSource := oldByKey[v.OperationKey]
		if !belongsToSource {
			survivingVariants = append(survivingVariants, v)
			continue
		}
		newOp, stillExists := newByKey[v.OperationKey]
		if !stillExists {
			archivedByOp[v.OperationKey] = append(archivedByOp[v.OperationKey], v)
			continue
		}

		reasons := detectBreakingChanges(oldOp, newOp, v, protoFiles, protoResolver)
		if len(reasons) > 0 {
			v.NeedsReview = true
			v.ReviewReasons = reasons
			res.AffectedVariants = append(res.AffectedVariants, domain.VariantWarning{
				VariantID:    v.ID,
				VariantName:  v.Name,
				OperationKey: v.OperationKey,
				Reasons:      reasons,
			})
		}
		survivingVariants = append(survivingVariants, v)
	}

	// Append disappeared operations that had variants to the archive deterministically (§4.6).
	archive := slices.Clone(col.Archive)
	for _, opKey := range slices.Sorted(maps.Keys(archivedByOp)) {
		vars := archivedByOp[opKey]
		res.ArchivedOps = append(res.ArchivedOps, opKey)
		archive = append(archive, domain.ArchivedOp{
			Operation:  oldByKey[opKey],
			Variants:   vars,
			ArchivedAt: time.Now().UTC(),
		})
	}
	slices.Sort(res.AddedOps)
	slices.Sort(res.UpdatedOps)
	slices.Sort(res.ArchivedOps)

	// Merge operations list deterministically.
	mergedOps := make([]domain.Operation, 0, len(otherOps)+len(snap.Operations))
	mergedOps = append(mergedOps, otherOps...)
	mergedOps = append(mergedOps, snap.Operations...)
	slices.SortFunc(mergedOps, func(a, b domain.Operation) int { return cmp.Compare(a.Key, b.Key) })

	updatedCol := col
	updatedCol.Operations = mergedOps
	updatedCol.Variants = survivingVariants
	updatedCol.Archive = archive
	updatedCol.Sources = slices.Clone(col.Sources)

	if snap.DescriptorSetB64 != "" {
		updatedCol.DescriptorSetB64 = mergeDescriptorSetsB64(col.DescriptorSetB64, snap.DescriptorSetB64)
	}

	if srcIdx >= 0 {
		s := updatedCol.Sources[srcIdx]
		s.ContentHash = snap.ContentHash
		s.TrackedFiles = snap.TrackedFiles
		if snap.ETag != "" {
			s.ETag = snap.ETag
		}
		if snap.LastModified != "" {
			s.LastModified = snap.LastModified
		}
		if schemaOrigin != "" {
			s.SchemaOrigin = schemaOrigin
		}
		s.Stale = false
		s.LastSyncError = ""
		s.LastSyncedAt = time.Now().UTC()
		updatedCol.Sources[srcIdx] = s
	}

	res.Changed = len(res.AddedOps) > 0 || len(res.UpdatedOps) > 0 || len(res.ArchivedOps) > 0 ||
		len(res.AffectedVariants) > 0 || (srcIdx >= 0 && col.Sources[srcIdx].ContentHash != snap.ContentHash)
	return updatedCol, res
}

// RemoveSource deletes sourceID from a copy of col along with all operations generated by it,
// variants attached to those operations, archived entries originating from it, and any protobuf
// descriptors no longer referenced by remaining gRPC operations.
// It also returns the draft keys (operation keys and variant IDs) that were removed.
func RemoveSource(col domain.Collection, sourceID string) (updated domain.Collection, removedDraftKeys []string, found bool) {
	keptSources := make([]domain.Source, 0, len(col.Sources))
	for _, s := range col.Sources {
		if s.ID == sourceID {
			found = true
			continue
		}
		keptSources = append(keptSources, s)
	}
	if !found {
		return col, nil, false
	}

	removedOpKeys := make(map[string]struct{})
	keptOps := make([]domain.Operation, 0, len(col.Operations))
	var remainingGRPCPaths []string
	for _, op := range col.Operations {
		if op.SourceID == sourceID {
			removedOpKeys[op.Key] = struct{}{}
			removedDraftKeys = append(removedDraftKeys, op.Key)
			continue
		}
		keptOps = append(keptOps, op)
		if op.Protocol == domain.ProtocolGRPC {
			remainingGRPCPaths = append(remainingGRPCPaths, op.Path)
		}
	}

	keptVariants := make([]domain.Variant, 0, len(col.Variants))
	for _, v := range col.Variants {
		if _, removed := removedOpKeys[v.OperationKey]; removed {
			removedDraftKeys = append(removedDraftKeys, v.ID)
			continue
		}
		keptVariants = append(keptVariants, v)
	}

	keptArchive := make([]domain.ArchivedOp, 0, len(col.Archive))
	for _, arch := range col.Archive {
		if arch.Operation.SourceID == sourceID {
			removedDraftKeys = append(removedDraftKeys, arch.Operation.Key)
			for _, v := range arch.Variants {
				removedDraftKeys = append(removedDraftKeys, v.ID)
			}
			continue
		}
		keptArchive = append(keptArchive, arch)
	}

	updated = col
	updated.Sources = keptSources
	updated.Operations = keptOps
	updated.Variants = keptVariants
	updated.Archive = keptArchive
	if len(remainingGRPCPaths) == 0 {
		updated.DescriptorSetB64 = ""
	} else if updated.DescriptorSetB64 != "" {
		updated.DescriptorSetB64 = pruneDescriptorSetB64(updated.DescriptorSetB64, remainingGRPCPaths)
	}
	return updated, removedDraftKeys, true
}

// RebindArchivedVariant moves a variant from Archive onto targetOpKey and flags it for review.
func RebindArchivedVariant(col domain.Collection, archivedOpKey, variantID, targetOpKey string) (domain.Collection, error) {
	targetExists := false
	for _, op := range col.Operations {
		if op.Key == targetOpKey {
			targetExists = true
			break
		}
	}
	if !targetExists {
		return col, fmt.Errorf("target operation %q not found", targetOpKey)
	}

	updated := col
	updated.Archive = make([]domain.ArchivedOp, 0, len(col.Archive))
	updated.Variants = slices.Clone(col.Variants)

	found := false
	for _, arch := range col.Archive {
		if arch.Operation.Key != archivedOpKey {
			updated.Archive = append(updated.Archive, arch)
			continue
		}
		remaining := make([]domain.Variant, 0, len(arch.Variants))
		for _, v := range arch.Variants {
			if v.ID == variantID {
				v.OperationKey = targetOpKey
				v.NeedsReview = true
				v.ReviewReasons = []string{"variant was rebound from archive — review parameters and body"}
				updated.Variants = append(updated.Variants, v)
				found = true
			} else {
				remaining = append(remaining, v)
			}
		}
		if len(remaining) > 0 {
			arch.Variants = remaining
			updated.Archive = append(updated.Archive, arch)
		}
	}

	if !found {
		return col, errors.New("archived variant not found")
	}
	return updated, nil
}

// detectBreakingChanges checks all 5 breaking-change categories from PLAN.md §4.7.
func detectBreakingChanges(
	oldOp, newOp domain.Operation,
	v domain.Variant,
	protoFiles *protoregistry.Files,
	protoResolver *dynamicpb.Types,
) []string {
	var reasons []string

	// 5. Path, HTTP method, or path parameter names changed.
	if oldOp.Method != newOp.Method {
		reasons = append(reasons, fmt.Sprintf("method changed: %s → %s", oldOp.Method, newOp.Method))
	}
	if oldOp.Path != newOp.Path {
		reasons = append(reasons, fmt.Sprintf("path changed: %s → %s", oldOp.Path, newOp.Path))
	}
	for _, pp := range newOp.PathParams {
		if _, ok := v.PathValues[pp.Name]; !ok && !hasParam(oldOp.PathParams, pp.Name) {
			reasons = append(reasons, fmt.Sprintf("path parameter %q was added or renamed", pp.Name))
		}
	}

	// 3. New required query/header parameters missing in variant.
	for _, qp := range newOp.QueryParams {
		if qp.Required && !hasKeyValue(v.QueryParams, qp.Name) {
			reasons = append(reasons, fmt.Sprintf("required query parameter %q was added", qp.Name))
		}
	}
	for _, hp := range newOp.HeaderParams {
		if hp.Required && !hasKeyValue(v.Headers, hp.Name) {
			reasons = append(reasons, fmt.Sprintf("required header %q was added", hp.Name))
		}
	}

	body := strings.TrimSpace(v.Body)
	if body == "" {
		if len(newOp.RequiredFields) > 0 {
			reasons = append(reasons, fmt.Sprintf("required body fields were added: %s", strings.Join(newOp.RequiredFields, ", ")))
		}
		return reasons
	}

	// Replace {{var}} templates temporarily with sentinel JSON placeholders for structural analysis.
	sanitizedBody := sanitizeTemplatesForParse(body)

	// 1 & 2 (gRPC): strict ProtoJSON parse check against new FileDescriptorSet.
	if newOp.Protocol == domain.ProtocolGRPC && protoFiles != nil && !strings.Contains(body, "{{") {
		if md, err := findMethod(protoFiles, newOp.Path); err == nil {
			msg := dynamicpb.NewMessage(md.Input())
			um := protojson.UnmarshalOptions{
				DiscardUnknown: false,
				Resolver:       protoResolver,
			}
			if err := um.Unmarshal([]byte(body), msg); err != nil {
				reasons = append(reasons, fmt.Sprintf("ProtoJSON body does not match the updated schema: %v", err))
			}
		}
	}

	// Parse variant JSON body into a map to check removed fields, type changes, required fields, and enums.
	var bodyObj map[string]any
	if err := json.Unmarshal([]byte(sanitizedBody), &bodyObj); err == nil {
		presentPaths := make(map[string]any, len(bodyObj))
		flattenJSONValues(bodyObj, "", presentPaths)

		// 1, 2, 4: Check every field used in variant against new schema in deterministic order.
		for _, fieldPath := range slices.Sorted(maps.Keys(presentPaths)) {
			val := presentPaths[fieldPath]
			newType, exists := newOp.FieldTypes[fieldPath]
			if !exists && len(newOp.FieldTypes) > 0 {
				// Only flag if parent object doesn't represent a free-form map/struct.
				if !isInsideMapOrAny(fieldPath, newOp.FieldTypes) {
					reasons = append(reasons, fmt.Sprintf("field %q was removed from the schema", fieldPath))
				}
				continue
			}

			// Type compatibility check (skip template sentinel values).
			if strVal, ok := val.(string); ok && strVal == "__ZOND_TMPL__" {
				continue
			}
			if exists && !jsonValueMatchesType(val, newType) {
				reasons = append(reasons, fmt.Sprintf("field %q type changed (expected %s)", fieldPath, newType))
			}

			// 4. Enum check.
			if allowed, hasEnum := newOp.EnumValues[fieldPath]; hasEnum && len(allowed) > 0 {
				if strVal, ok := val.(string); ok && strVal != "__ZOND_TMPL__" && !slices.Contains(allowed, strVal) {
					reasons = append(reasons, fmt.Sprintf("enum value %q for field %q was removed from the schema", strVal, fieldPath))
				}
			}
		}

		// 3. New required fields missing in variant.
		for _, reqField := range newOp.RequiredFields {
			if _, ok := presentPaths[reqField]; !ok {
				reasons = append(reasons, fmt.Sprintf("required field %q was added", reqField))
			}
		}
	}

	return deduplicateStrings(reasons)
}

func flattenJSONValues(obj map[string]any, prefix string, out map[string]any) {
	for k, v := range obj {
		p := k
		if prefix != "" {
			p = prefix + "." + k
		}
		out[p] = v
		if nested, ok := v.(map[string]any); ok {
			flattenJSONValues(nested, p, out)
		}
	}
}

func isInsideMapOrAny(fieldPath string, fieldTypes map[string]string) bool {
	parts := strings.Split(fieldPath, ".")
	for i := 1; i < len(parts); i++ {
		parent := strings.Join(parts[:i], ".")
		t := fieldTypes[parent]
		if strings.HasPrefix(t, "map<") || t == "any" || t == "object" {
			return true
		}
	}
	return false
}

func jsonValueMatchesType(val any, schemaType string) bool {
	if val == nil || schemaType == "" || schemaType == "any" {
		return true
	}
	if strings.HasPrefix(schemaType, "list<") || schemaType == "array" {
		_, ok := val.([]any)
		return ok
	}
	if strings.HasPrefix(schemaType, "map<") || schemaType == "object" || schemaType == "message" {
		if _, ok := val.(map[string]any); ok {
			return true
		}
		// Well-known protobuf messages (Timestamp, Duration) serialize as strings in ProtoJSON.
		_, isStr := val.(string)
		return schemaType == "message" && isStr
	}
	switch schemaType {
	case "string", "bytes", "enum":
		_, ok := val.(string)
		return ok
	case "bool", "boolean":
		_, ok := val.(bool)
		return ok
	case "int64", "sint64", "sfixed64", "uint64", "fixed64":
		// ProtoJSON allows string or number for 64-bit integers.
		_, isStr := val.(string)
		_, isNum := val.(float64)
		return isStr || isNum
	case "int32", "sint32", "sfixed32", "uint32", "fixed32", "integer", "number", "float", "double":
		_, ok := val.(float64)
		return ok
	default:
		return true
	}
}

func sanitizeTemplatesForParse(body string) string {
	// Replace unquoted {{var}} with `"__ZOND_TMPL__"` and quoted {{var}} with `__ZOND_TMPL__`.
	var b strings.Builder
	b.Grow(len(body))
	inString := false
	escaped := false
	for i := 0; i < len(body); {
		ch := body[i]
		if inString {
			if escaped {
				b.WriteByte(ch)
				escaped = false
				i++
				continue
			}
			if ch == '\\' {
				b.WriteByte(ch)
				escaped = true
				i++
				continue
			}
			if ch == '"' {
				b.WriteByte(ch)
				inString = false
				i++
				continue
			}
			if ch == '{' && i+1 < len(body) && body[i+1] == '{' {
				if end := strings.Index(body[i+2:], "}}"); end >= 0 {
					b.WriteString("__ZOND_TMPL__")
					i = i + 2 + end + 2
					continue
				}
			}
			b.WriteByte(ch)
			i++
			continue
		}
		if ch == '"' {
			b.WriteByte(ch)
			inString = true
			i++
			continue
		}
		if ch == '{' && i+1 < len(body) && body[i+1] == '{' {
			if end := strings.Index(body[i+2:], "}}"); end >= 0 {
				b.WriteString(`"__ZOND_TMPL__"`)
				i = i + 2 + end + 2
				continue
			}
		}
		b.WriteByte(ch)
		i++
	}
	return b.String()
}

func loadProtoDescriptors(b64 string) (*protoregistry.Files, *dynamicpb.Types, error) {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, nil, err
	}
	var fds descriptorpb.FileDescriptorSet
	if err := proto.Unmarshal(raw, &fds); err != nil {
		return nil, nil, err
	}
	files, err := protodesc.NewFiles(&fds)
	if err != nil {
		return nil, nil, err
	}
	return files, dynamicpb.NewTypes(files), nil
}

func findMethod(files *protoregistry.Files, fullMethod string) (protoreflect.MethodDescriptor, error) {
	trimmed := strings.TrimPrefix(fullMethod, "/")
	svcName, methodName, ok := strings.Cut(trimmed, "/")
	if !ok || svcName == "" || methodName == "" || strings.Contains(methodName, "/") {
		return nil, errors.New("invalid method")
	}
	d, err := files.FindDescriptorByName(protoreflect.FullName(svcName))
	if err != nil {
		return nil, err
	}
	sd, ok := d.(protoreflect.ServiceDescriptor)
	if !ok {
		return nil, errors.New("not a service")
	}
	md := sd.Methods().ByName(protoreflect.Name(methodName))
	if md == nil {
		return nil, errors.New("method not found")
	}
	return md, nil
}

func mergeDescriptorSetsB64(existingB64, newB64 string) string {
	if existingB64 == "" {
		return newB64
	}
	rawOld, err1 := base64.StdEncoding.DecodeString(existingB64)
	rawNew, err2 := base64.StdEncoding.DecodeString(newB64)
	if err1 != nil || err2 != nil {
		return newB64
	}
	var fdsOld, fdsNew descriptorpb.FileDescriptorSet
	if proto.Unmarshal(rawOld, &fdsOld) != nil || proto.Unmarshal(rawNew, &fdsNew) != nil {
		return newB64
	}
	// New files override old files with the same name.
	byName := make(map[string]*descriptorpb.FileDescriptorProto, len(fdsOld.File)+len(fdsNew.File))
	for _, f := range fdsOld.File {
		byName[f.GetName()] = f
	}
	for _, f := range fdsNew.File {
		byName[f.GetName()] = f
	}
	merged := &descriptorpb.FileDescriptorSet{File: make([]*descriptorpb.FileDescriptorProto, 0, len(byName))}
	for _, f := range byName {
		merged.File = append(merged.File, f)
	}
	stripped := StripDescriptorSet(merged)
	out, err := proto.MarshalOptions{Deterministic: true}.Marshal(stripped)
	if err != nil {
		return newB64
	}
	return base64.StdEncoding.EncodeToString(out)
}

func pruneDescriptorSetB64(existingB64 string, methodPaths []string) string {
	raw, err := base64.StdEncoding.DecodeString(existingB64)
	if err != nil {
		return existingB64
	}
	var fds descriptorpb.FileDescriptorSet
	if err := proto.Unmarshal(raw, &fds); err != nil {
		return existingB64
	}
	files, err := protodesc.NewFiles(&fds)
	if err != nil {
		return existingB64
	}

	keep := make(map[string]struct{})
	var collect func(fd protoreflect.FileDescriptor)
	collect = func(fd protoreflect.FileDescriptor) {
		if fd == nil {
			return
		}
		name := strings.TrimLeft(filepath.ToSlash(fd.Path()), "/")
		if _, ok := keep[name]; ok {
			return
		}
		keep[name] = struct{}{}
		imports := fd.Imports()
		for i := range imports.Len() {
			collect(imports.Get(i).FileDescriptor)
		}
	}

	for _, fullMethod := range methodPaths {
		md, err := findMethod(files, fullMethod)
		if err != nil {
			return existingB64
		}
		collect(md.ParentFile())
		collect(md.Input().ParentFile())
		collect(md.Output().ParentFile())
	}

	pruned := &descriptorpb.FileDescriptorSet{File: make([]*descriptorpb.FileDescriptorProto, 0, len(keep))}
	for _, f := range fds.File {
		name := strings.TrimLeft(filepath.ToSlash(f.GetName()), "/")
		if _, ok := keep[name]; ok {
			pruned.File = append(pruned.File, f)
		}
	}
	stripped := StripDescriptorSet(pruned)
	out, err := proto.MarshalOptions{Deterministic: true}.Marshal(stripped)
	if err != nil {
		return existingB64
	}
	return base64.StdEncoding.EncodeToString(out)
}

func operationsEqual(a, b domain.Operation) bool {
	ab, _ := json.Marshal(a)
	bb, _ := json.Marshal(b)
	return string(ab) == string(bb)
}

func hasParam(list []domain.ParamSpec, name string) bool {
	for _, p := range list {
		if p.Name == name {
			return true
		}
	}
	return false
}

func hasKeyValue(list []domain.KeyValue, key string) bool {
	for _, kv := range list {
		if kv.Enabled && strings.EqualFold(kv.Key, key) {
			return true
		}
	}
	return false
}

func deduplicateStrings(in []string) []string {
	if len(in) <= 1 {
		return in
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	return out
}
