package template

import (
	"errors"
	"testing"
)

func TestScopeExpand(t *testing.T) {
	scope := NewScope(
		map[string]VarValue{
			"baseURL": {Value: "https://col.example"},
			"token":   {Value: "secret-col", Secret: true},
		},
		map[string]VarValue{
			"baseURL": {Value: "https://dev.example"},
			"token":   {Value: "secret-dev", Secret: false}, // sticky secret must stay true
			"nested":  {Value: "{{baseURL}}"},
			"badHdr":  {Value: "ok\r\nX-Injected: 1"},
		},
	)

	tests := []struct {
		name        string
		input       string
		want        string
		wantSecrets bool
		wantErr     error
	}{
		{
			name:  "env overrides collection",
			input: "{{baseURL}}/orders",
			want:  "https://dev.example/orders",
		},
		{
			name:        "single-pass does not re-expand substituted value",
			input:       "val={{nested}}",
			want:        "val={{baseURL}}",
			wantSecrets: false,
		},
		{
			name:        "secret flag is sticky across layers",
			input:       "Bearer {{token}}",
			want:        "Bearer secret-dev",
			wantSecrets: true,
		},
		{
			name:    "unknown variable returns error",
			input:   "{{missing}}/items",
			wantErr: ErrUnknownVariable,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res, err := scope.Expand(tc.input)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("got err %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if res.Value != tc.want {
				t.Errorf("got value %q, want %q", res.Value, tc.want)
			}
			if res.UsedSecrets != tc.wantSecrets {
				t.Errorf("got UsedSecrets=%v, want %v", res.UsedSecrets, tc.wantSecrets)
			}
		})
	}

	if _, err := scope.ExpandHeader("{{badHdr}}"); !errors.Is(err, ErrInvalidHeader) {
		t.Fatalf("expected ErrInvalidHeader for CR/LF, got %v", err)
	}
}

func TestScopeExpandJSON(t *testing.T) {
	scope := NewScope(map[string]VarValue{
		"orderID":   {Value: "12345"},
		"bigInt64":  {Value: "9007199254740993123"},
		"flag":      {Value: "true"},
		"nullable":  {Value: "null"},
		"obj":       {Value: `{"a":1}`},
		"arr":       {Value: `[1,2]`},
		"quotedStr": {Value: `hello "world"\nline2`},
		"rawText":   {Value: "not-a-json-literal"},
		"secretVal": {Value: "s3cr3t", Secret: true},
	})

	tests := []struct {
		name        string
		input       string
		want        string
		wantSecrets bool
		wantErr     error
	}{
		{
			name:  "numeric literal outside string",
			input: `{"id": {{orderID}}, "active": {{flag}}, "extra": {{nullable}}}`,
			want:  `{"id": 12345, "active": true, "extra": null}`,
		},
		{
			name:  "object and array literals outside string",
			input: `{"meta": {{obj}}, "items": {{arr}}}`,
			want:  `{"meta": {"a":1}, "items": [1,2]}`,
		},
		{
			name:  "string escaping inside JSON string",
			input: `{"msg": "{{quotedStr}}", "id64": "{{bigInt64}}"}`,
			want:  `{"msg": "hello \"world\"\\nline2", "id64": "9007199254740993123"}`,
		},
		{
			name:        "tracks secret usage inside JSON",
			input:       `{"password": "{{secretVal}}"}`,
			want:        `{"password": "s3cr3t"}`,
			wantSecrets: true,
		},
		{
			name:    "rejects invalid non-JSON literal outside quotes",
			input:   `{"id": {{rawText}}}`,
			wantErr: ErrInvalidJSONValue,
		},
		{
			name:    "rejects unknown variable in JSON",
			input:   `{"id": {{nope}}}`,
			wantErr: ErrUnknownVariable,
		},
		{
			name:    "rejects malformed resulting JSON",
			input:   `{"id": {{orderID}},}`,
			wantErr: ErrInvalidJSONResult,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res, err := scope.ExpandJSON(tc.input)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("got err %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if res.Value != tc.want {
				t.Errorf("got %s, want %s", res.Value, tc.want)
			}
			if res.UsedSecrets != tc.wantSecrets {
				t.Errorf("got UsedSecrets=%v, want %v", res.UsedSecrets, tc.wantSecrets)
			}
		})
	}
}
