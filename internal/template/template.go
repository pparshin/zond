package template

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

var (
	ErrUnknownVariable   = errors.New("unknown variable")
	ErrInvalidJSONValue  = errors.New("invalid JSON literal value")
	ErrInvalidJSONResult = errors.New("invalid JSON after substitution")
	ErrInvalidHeader     = errors.New("invalid header value")
)

// VarValue represents a resolved variable with a flag indicating whether it is secret.
type VarValue struct {
	Value  string
	Secret bool
}

// Scope holds merged variables ready for single-pass interpolation.
type Scope struct {
	vars map[string]VarValue
}

// NewScope constructs a Scope from layers ordered from lowest to highest priority.
// Secret status is sticky: if a variable is marked secret in a lower layer,
// a higher layer cannot downgrade it to non-secret.
func NewScope(layers ...map[string]VarValue) *Scope {
	total := 0
	for _, layer := range layers {
		total += len(layer)
	}
	merged := make(map[string]VarValue, total)
	for _, layer := range layers {
		for k, v := range layer {
			if existing, ok := merged[k]; ok && existing.Secret {
				v.Secret = true
			}
			merged[k] = v
		}
	}
	return &Scope{vars: merged}
}

// Lookup returns a variable value if present.
func (s *Scope) Lookup(name string) (VarValue, bool) {
	if s == nil {
		return VarValue{}, false
	}
	v, ok := s.vars[name]
	return v, ok
}

// Result contains an expanded string and whether any secret variable was used.
type Result struct {
	Value       string
	UsedSecrets bool
}

// Expand performs single-pass substitution of {{varName}} placeholders.
// Substituted values are never re-scanned for placeholders.
func (s *Scope) Expand(input string) (Result, error) {
	return s.expandWithEncoder(input, nil)
}

// ExpandPathParam expands placeholders and URL path-escapes each substituted value.
func (s *Scope) ExpandPathParam(input string) (Result, error) {
	return s.expandWithEncoder(input, url.PathEscape)
}

// ExpandQueryValue expands placeholders; caller encodes the full query parameter via url.Values.
func (s *Scope) ExpandQueryValue(input string) (Result, error) {
	return s.expandWithEncoder(input, nil)
}

// ExpandHeader expands placeholders and rejects CR/LF injection characters.
func (s *Scope) ExpandHeader(input string) (Result, error) {
	res, err := s.expandWithEncoder(input, nil)
	if err != nil {
		return Result{}, err
	}
	if strings.ContainsAny(res.Value, "\r\n") {
		return Result{}, fmt.Errorf("%w: header value contains CR/LF", ErrInvalidHeader)
	}
	return res, nil
}

func (s *Scope) expandWithEncoder(input string, encode func(string) string) (Result, error) {
	if !strings.Contains(input, "{{") {
		return Result{Value: input}, nil
	}

	var b strings.Builder
	b.Grow(len(input))
	usedSecrets := false

	i := 0
	for i < len(input) {
		start := strings.Index(input[i:], "{{")
		if start < 0 {
			b.WriteString(input[i:])
			break
		}
		start += i
		b.WriteString(input[i:start])

		end := strings.Index(input[start+2:], "}}")
		if end < 0 {
			b.WriteString(input[start:])
			break
		}
		end += start + 2

		name := strings.TrimSpace(input[start+2 : end])
		v, ok := s.Lookup(name)
		if !ok {
			return Result{}, fmt.Errorf("%w: %s", ErrUnknownVariable, name)
		}
		if v.Secret {
			usedSecrets = true
		}
		val := v.Value
		if encode != nil {
			val = encode(val)
		}
		b.WriteString(val)
		i = end + 2
	}

	return Result{Value: b.String(), UsedSecrets: usedSecrets}, nil
}

// ExpandJSON performs single-pass JSON-aware substitution (§5):
//   - Inside a JSON string literal: value is escaped according to JSON string rules.
//   - Outside a JSON string literal: value is inserted as a raw literal ONLY if it is a
//     valid JSON value (number, true, false, null, object, or array).
//
// The resulting document is validated with json.Valid before returning.
func (s *Scope) ExpandJSON(input string) (Result, error) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return Result{Value: ""}, nil
	}

	var b strings.Builder
	b.Grow(len(input))
	usedSecrets := false
	inString := false
	escaped := false

	for i := 0; i < len(input); {
		ch := input[i]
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
			if ch == '{' && i+1 < len(input) && input[i+1] == '{' {
				end := strings.Index(input[i+2:], "}}")
				if end >= 0 {
					end += i + 2
					name := strings.TrimSpace(input[i+2 : end])
					v, ok := s.Lookup(name)
					if !ok {
						return Result{}, fmt.Errorf("%w: %s", ErrUnknownVariable, name)
					}
					if v.Secret {
						usedSecrets = true
					}
					encoded, err := json.Marshal(v.Value)
					if err != nil {
						return Result{}, fmt.Errorf("encode json string for %s: %w", name, err)
					}
					// Strip surrounding quotes from json.Marshal output.
					b.Write(encoded[1 : len(encoded)-1])
					i = end + 2
					continue
				}
			}
			b.WriteByte(ch)
			i++
			continue
		}

		// Outside a JSON string literal.
		if ch == '"' {
			b.WriteByte(ch)
			inString = true
			i++
			continue
		}
		if ch == '{' && i+1 < len(input) && input[i+1] == '{' {
			end := strings.Index(input[i+2:], "}}")
			if end >= 0 {
				end += i + 2
				name := strings.TrimSpace(input[i+2 : end])
				v, ok := s.Lookup(name)
				if !ok {
					return Result{}, fmt.Errorf("%w: %s", ErrUnknownVariable, name)
				}
				if v.Secret {
					usedSecrets = true
				}
				raw := strings.TrimSpace(v.Value)
				if !isAllowedJSONLiteral(raw) {
					return Result{}, fmt.Errorf("%w: variable %q value %q is not a valid JSON literal", ErrInvalidJSONValue, name, raw)
				}
				b.WriteString(raw)
				i = end + 2
				continue
			}
		}

		b.WriteByte(ch)
		i++
	}

	out := b.String()
	if !json.Valid([]byte(out)) {
		return Result{}, fmt.Errorf("%w", ErrInvalidJSONResult)
	}
	return Result{Value: out, UsedSecrets: usedSecrets}, nil
}

// isAllowedJSONLiteral checks that s is a valid JSON number, boolean, null, object, or array.
func isAllowedJSONLiteral(s string) bool {
	if s == "" || !json.Valid([]byte(s)) {
		return false
	}
	switch s[0] {
	case '{', '[', 't', 'f', 'n', '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return true
	default:
		return false
	}
}
