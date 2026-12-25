package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestZondSignRoundTrip(t *testing.T) {
	var genOut bytes.Buffer
	if err := run([]string{"keygen"}, func(string) string { return "" }, &genOut); err != nil {
		t.Fatalf("keygen: %v", err)
	}

	env := make(map[string]string)
	for line := range strings.SplitSeq(strings.TrimSpace(genOut.String()), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if ok {
			env[k] = v
		}
	}
	if env["UPDATE_SIGNING_KEY"] == "" || env["UPDATE_SIGNING_PUBLIC_KEY"] == "" {
		t.Fatalf("unexpected keygen output: %q", genOut.String())
	}

	var pubOut bytes.Buffer
	if err := run([]string{"pubkey"}, func(k string) string { return env[k] }, &pubOut); err != nil {
		t.Fatalf("pubkey: %v", err)
	}
	if got := strings.TrimSpace(pubOut.String()); got != env["UPDATE_SIGNING_PUBLIC_KEY"] {
		t.Fatalf("pubkey = %q, want %q", got, env["UPDATE_SIGNING_PUBLIC_KEY"])
	}

	dir := t.TempDir()
	sumsPath := filepath.Join(dir, "SHA256SUMS.txt")
	if err := os.WriteFile(sumsPath, []byte("deadbeef  Zond.zip\n"), 0o600); err != nil {
		t.Fatalf("write sums: %v", err)
	}

	var signOut bytes.Buffer
	if err := run([]string{"sign", sumsPath}, func(k string) string { return env[k] }, &signOut); err != nil {
		t.Fatalf("sign: %v", err)
	}

	var verifyOut bytes.Buffer
	if err := run([]string{"verify", sumsPath, sumsPath + ".sig"}, func(k string) string { return env[k] }, &verifyOut); err != nil {
		t.Fatalf("verify: %v", err)
	}

	// Tampering with the file must fail verification.
	if err := os.WriteFile(sumsPath, []byte("tampered  Zond.zip\n"), 0o600); err != nil {
		t.Fatalf("tamper sums: %v", err)
	}
	if err := run([]string{"verify", sumsPath, sumsPath + ".sig"}, func(k string) string { return env[k] }, &verifyOut); err == nil {
		t.Fatal("verify tampered file = nil, want error")
	}
}
