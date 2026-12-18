package importer

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/zond-app/zond/internal/domain"
)

// GenerateOperationBody builds a formatted JSON request body template for opKey
// based on the contract schema stored in col.
// When includeDeprecated is false (the default), deprecated fields and
// deprecated-only oneof groups are excluded.
func GenerateOperationBody(col domain.Collection, opKey string, includeDeprecated bool) (string, error) {
	var op domain.Operation
	found := false
	for _, candidate := range col.Operations {
		if candidate.Key == opKey {
			op = candidate
			found = true
			break
		}
	}
	if !found {
		return "", fmt.Errorf("operation %q not found in collection %q", opKey, col.ID)
	}

	if op.Protocol == domain.ProtocolGRPC && strings.TrimSpace(col.DescriptorSetB64) != "" {
		if files, _, err := loadProtoDescriptors(col.DescriptorSetB64); err == nil {
			if md := findProtoMethod(files, op.Path); md != nil {
				return buildMessageJSONTemplate(md.Input(), 0, make(map[protoreflect.FullName]int), includeDeprecated), nil
			}
		}
	}

	return generateBodyFromOperationMetadata(op, includeDeprecated)
}

func generateBodyFromOperationMetadata(op domain.Operation, includeDeprecated bool) (string, error) {
	trimmedDefault := strings.TrimSpace(op.DefaultBody)
	if trimmedDefault == "" && len(op.FieldTypes) == 0 && len(op.OneofGroups) == 0 {
		if op.Protocol == domain.ProtocolGRPC {
			return "{}", nil
		}
		return "", errors.New("operation has no request body schema in contract")
	}

	builder := newMetadataBodyBuilder(op)

	if trimmedDefault != "" {
		var parsed any
		if err := json.Unmarshal([]byte(trimmedDefault), &parsed); err == nil {
			switch root := parsed.(type) {
			case map[string]any:
				if !includeDeprecated {
					deleteDeprecatedPaths(root, "", builder.deprecatedSet)
				} else {
					builder.populateObject(root, "", 0, true)
				}
				return marshalPrettyBody(root)
			case []any:
				if !includeDeprecated {
					deleteDeprecatedPaths(root, "", builder.deprecatedSet)
				} else {
					for _, elem := range root {
						if obj, ok := elem.(map[string]any); ok {
							builder.populateObject(obj, "", 0, true)
						}
					}
				}
				return marshalPrettyBody(root)
			default:
				return marshalPrettyBody(parsed)
			}
		}
		if len(op.FieldTypes) == 0 && len(op.OneofGroups) == 0 {
			return op.DefaultBody, nil
		}
	}

	root := make(map[string]any)
	builder.populateObject(root, "", 0, includeDeprecated)
	return marshalPrettyBody(root)
}

func marshalPrettyBody(v any) (string, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal generated body: %w", err)
	}
	return string(b), nil
}

func deleteDeprecatedPaths(node any, prefix string, deprecatedSet map[string]struct{}) {
	if len(deprecatedSet) == 0 || node == nil {
		return
	}
	switch v := node.(type) {
	case map[string]any:
		for k, child := range v {
			full := joinFieldPath(prefix, k)
			if _, isDep := deprecatedSet[full]; isDep {
				delete(v, k)
				continue
			}
			deleteDeprecatedPaths(child, full, deprecatedSet)
		}
	case []any:
		for _, elem := range v {
			deleteDeprecatedPaths(elem, prefix, deprecatedSet)
		}
	}
}

type metadataBodyBuilder struct {
	op               domain.Operation
	deprecatedSet    map[string]struct{}
	deprecatedEnums  map[string]map[string]struct{}
	oneofByParent    map[string][]domain.OneofGroup
	oneofFieldPaths  map[string]struct{}
	childrenByParent map[string][]string
}

func newMetadataBodyBuilder(op domain.Operation) *metadataBodyBuilder {
	b := &metadataBodyBuilder{
		op:               op,
		deprecatedSet:    make(map[string]struct{}, len(op.DeprecatedFields)),
		deprecatedEnums:  make(map[string]map[string]struct{}, len(op.DeprecatedEnums)),
		oneofByParent:    make(map[string][]domain.OneofGroup, len(op.OneofGroups)),
		oneofFieldPaths:  make(map[string]struct{}),
		childrenByParent: make(map[string][]string),
	}

	for _, dep := range op.DeprecatedFields {
		b.deprecatedSet[dep] = struct{}{}
	}
	for fieldPath, vals := range op.DeprecatedEnums {
		set := make(map[string]struct{}, len(vals))
		for _, v := range vals {
			set[v] = struct{}{}
		}
		b.deprecatedEnums[fieldPath] = set
	}

	childSeen := make(map[string]map[string]struct{})
	addChild := func(parent, name string) {
		if name == "" {
			return
		}
		if _, ok := childSeen[parent]; !ok {
			childSeen[parent] = make(map[string]struct{})
		}
		if _, exists := childSeen[parent][name]; exists {
			return
		}
		childSeen[parent][name] = struct{}{}
		b.childrenByParent[parent] = append(b.childrenByParent[parent], name)
	}

	registerPath := func(fullPath string) {
		if fullPath == "" {
			return
		}
		parts := strings.Split(fullPath, ".")
		parent := ""
		for _, seg := range parts {
			addChild(parent, seg)
			parent = joinFieldPath(parent, seg)
		}
	}

	for _, g := range op.OneofGroups {
		if len(g.Fields) == 0 {
			continue
		}
		b.oneofByParent[g.ParentPath] = append(b.oneofByParent[g.ParentPath], g)
		if g.ParentPath != "" {
			registerPath(g.ParentPath)
		}
		for _, f := range g.Fields {
			full := joinFieldPath(g.ParentPath, f.JSONName)
			b.oneofFieldPaths[full] = struct{}{}
			if f.Deprecated {
				b.deprecatedSet[full] = struct{}{}
			}
		}
	}

	for fieldPath := range op.FieldTypes {
		registerPath(fieldPath)
	}

	for parent := range b.childrenByParent {
		slices.Sort(b.childrenByParent[parent])
	}

	return b
}

func (b *metadataBodyBuilder) populateObject(obj map[string]any, parentPath string, depth int, includeDeprecated bool) {
	if depth > maxSchemaDepth {
		return
	}

	// 1. Handle mutually exclusive oneof groups at this object level without creating conflicts.
	for _, group := range b.oneofByParent[parentPath] {
		activeField := ""
		for _, f := range group.Fields {
			if _, exists := obj[f.JSONName]; exists {
				activeField = f.JSONName
				break
			}
		}
		if activeField != "" {
			full := joinFieldPath(parentPath, activeField)
			b.populateExistingValue(obj, activeField, full, depth, includeDeprecated)
			continue
		}

		var chosen *domain.OneofField
		for i := range group.Fields {
			f := &group.Fields[i]
			full := joinFieldPath(parentPath, f.JSONName)
			_, isDep := b.deprecatedSet[full]
			if !f.Deprecated && !isDep {
				chosen = f
				break
			}
		}
		if chosen == nil && includeDeprecated && len(group.Fields) > 0 {
			chosen = &group.Fields[0]
		}
		if chosen == nil {
			continue
		}
		full := joinFieldPath(parentPath, chosen.JSONName)
		val := b.sampleOneofField(*chosen, full, depth, includeDeprecated)
		obj[chosen.JSONName] = val
		b.populateExistingValue(obj, chosen.JSONName, full, depth, includeDeprecated)
	}

	// 2. Populate regular (non-oneof) fields at this object level.
	for _, name := range b.childrenByParent[parentPath] {
		full := joinFieldPath(parentPath, name)
		if _, isOneof := b.oneofFieldPaths[full]; isOneof {
			continue
		}
		if !includeDeprecated {
			if _, isDep := b.deprecatedSet[full]; isDep {
				continue
			}
		}
		if _, exists := obj[name]; !exists {
			obj[name] = b.sampleField(full, depth, includeDeprecated)
			continue
		}
		b.populateExistingValue(obj, name, full, depth, includeDeprecated)
	}
}

func (b *metadataBodyBuilder) populateExistingValue(obj map[string]any, key, fullPath string, depth int, includeDeprecated bool) {
	if !b.hasChildren(fullPath) {
		return
	}
	switch cur := obj[key].(type) {
	case map[string]any:
		b.populateObject(cur, fullPath, depth+1, includeDeprecated)
	case []any:
		if len(cur) == 0 {
			elem := make(map[string]any)
			b.populateObject(elem, fullPath, depth+1, includeDeprecated)
			if len(elem) > 0 {
				obj[key] = []any{elem}
			}
			return
		}
		for _, item := range cur {
			if elem, ok := item.(map[string]any); ok {
				b.populateObject(elem, fullPath, depth+1, includeDeprecated)
			}
		}
	}
}

func (b *metadataBodyBuilder) sampleOneofField(f domain.OneofField, fullPath string, depth int, includeDeprecated bool) any {
	if strings.TrimSpace(f.SampleJSON) != "" {
		var parsed any
		if err := json.Unmarshal([]byte(f.SampleJSON), &parsed); err == nil {
			if !includeDeprecated {
				deleteDeprecatedPaths(parsed, fullPath, b.deprecatedSet)
			}
			return parsed
		}
	}
	return b.sampleField(fullPath, depth, includeDeprecated)
}

func (b *metadataBodyBuilder) sampleField(fullPath string, depth int, includeDeprecated bool) any {
	fieldType := strings.ToLower(strings.TrimSpace(b.op.FieldTypes[fullPath]))
	if b.hasChildren(fullPath) {
		if fieldType == "array" || strings.HasPrefix(fieldType, "list<") {
			elem := make(map[string]any)
			b.populateObject(elem, fullPath, depth+1, includeDeprecated)
			if len(elem) == 0 {
				return []any{}
			}
			return []any{elem}
		}
		nested := make(map[string]any)
		b.populateObject(nested, fullPath, depth+1, includeDeprecated)
		return nested
	}

	if vals := b.op.EnumValues[fullPath]; len(vals) > 0 {
		depEnums := b.deprecatedEnums[fullPath]
		for _, v := range vals {
			if _, isDep := depEnums[v]; !isDep {
				return v
			}
		}
		return vals[0]
	}

	switch fieldType {
	case "bool", "boolean":
		return false
	case "int32", "sint32", "sfixed32", "uint32", "fixed32", "integer":
		return 0
	case "int64", "sint64", "sfixed64", "uint64", "fixed64":
		return "0"
	case "float", "double", "number":
		return 0.0
	case "array":
		return []any{}
	case "object", "message":
		return map[string]any{}
	default:
		if strings.HasPrefix(fieldType, "list<") {
			return []any{}
		}
		if strings.HasPrefix(fieldType, "map<") {
			return map[string]any{}
		}
		return ""
	}
}

func (b *metadataBodyBuilder) hasChildren(fullPath string) bool {
	return len(b.childrenByParent[fullPath]) > 0 || len(b.oneofByParent[fullPath]) > 0
}

func joinFieldPath(parent, name string) string {
	if parent == "" {
		return name
	}
	return parent + "." + name
}
