package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestRunVersionFlag(t *testing.T) {
	for _, flag := range []string{"--version", "-version", "-v"} {
		t.Run(flag, func(t *testing.T) {
			var out bytes.Buffer
			err := run(t.Context(), []string{flag}, func(string) string { return "" }, &out)
			if err != nil {
				t.Fatalf("run(%q) returned error: %v", flag, err)
			}
			got := strings.TrimSpace(out.String())
			if !strings.HasPrefix(got, "zond ") {
				t.Fatalf("unexpected version output: %q", got)
			}
		})
	}
}

func TestHasVersionFlag(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want bool
	}{
		{name: "empty", args: nil, want: false},
		{name: "long flag", args: []string{"--version"}, want: true},
		{name: "single dash flag", args: []string{"-version"}, want: true},
		{name: "short flag", args: []string{"-v"}, want: true},
		{name: "after separator ignored", args: []string{"--", "--version"}, want: false},
		{name: "macos launchservices arg ignored", args: []string{"-psn_0_12345"}, want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasVersionFlag(tc.args); got != tc.want {
				t.Fatalf("hasVersionFlag(%v) = %v, want %v", tc.args, got, tc.want)
			}
		})
	}
}
