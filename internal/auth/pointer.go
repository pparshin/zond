package auth

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

var (
	ErrInvalidPointer = errors.New("invalid JSON pointer")
	ErrPointerMissing = errors.New("JSON pointer target not found")
)

// ParseJSONDocument parses JSON preserving exact numbers via json.Number.
func ParseJSONDocument(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("parse JSON response: %w", err)
	}
	return doc, nil
}

// ExtractJSONPointer evaluates an RFC 6901 JSON Pointer against a parsed JSON document.
func ExtractJSONPointer(doc any, pointer string) (any, error) {
	if pointer == "" {
		return doc, nil
	}
	if !strings.HasPrefix(pointer, "/") {
		return nil, fmt.Errorf("%w: must start with '/' (got %q)", ErrInvalidPointer, pointer)
	}

	curr := doc
	for rawToken := range strings.SplitSeq(pointer[1:], "/") {
		token := unescapePointerToken(rawToken)
		switch node := curr.(type) {
		case map[string]any:
			next, ok := node[token]
			if !ok {
				return nil, fmt.Errorf("%w: %s", ErrPointerMissing, pointer)
			}
			curr = next
		case []any:
			idx, err := strconv.Atoi(token)
			if err != nil || idx < 0 || idx >= len(node) {
				return nil, fmt.Errorf("%w: %s", ErrPointerMissing, pointer)
			}
			curr = node[idx]
		default:
			return nil, fmt.Errorf("%w: %s", ErrPointerMissing, pointer)
		}
	}
	return curr, nil
}

// ValueToString converts an extracted JSON value into its string representation
// without losing integer precision.
func ValueToString(v any) (string, error) {
	switch x := v.(type) {
	case nil:
		return "", nil
	case string:
		return x, nil
	case json.Number:
		return x.String(), nil
	case bool:
		return strconv.FormatBool(x), nil
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64), nil
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
}

func unescapePointerToken(token string) string {
	token = strings.ReplaceAll(token, "~1", "/")
	token = strings.ReplaceAll(token, "~0", "~")
	return token
}
