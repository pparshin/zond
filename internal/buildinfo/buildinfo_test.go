package buildinfo_test

import (
	"reflect"
	"runtime/debug"
	"testing"

	"github.com/zond-app/zond/internal/buildinfo"
)

func TestResolve(t *testing.T) {
	tests := []struct {
		name      string
		ver       string
		commit    string
		date      string
		bi        *debug.BuildInfo
		want      buildinfo.Info
		wantStr   string
		wantLogKV []any
	}{
		{
			name:    "defaults when no ldflags or build info",
			want:    buildinfo.Info{Version: "dev"},
			wantStr: "zond dev",
			wantLogKV: []any{
				"version", "dev",
			},
		},
		{
			name:   "explicit ldflags take precedence over build info",
			ver:    "v0.2.0",
			commit: "a1b2c3d",
			date:   "2026-12-18T13:00:00Z",
			bi: &debug.BuildInfo{
				Main: debug.Module{Version: "v0.1.0"},
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "ffffffffffffffffffffffffffffffffffffffff"},
					{Key: "vcs.time", Value: "2026-01-01T00:00:00Z"},
					{Key: "vcs.modified", Value: "false"},
				},
			},
			want: buildinfo.Info{
				Version: "v0.2.0",
				Commit:  "a1b2c3d",
				Date:    "2026-12-18T13:00:00Z",
			},
			wantStr: "zond v0.2.0 (commit a1b2c3d, built 2026-12-18T13:00:00Z)",
			wantLogKV: []any{
				"version", "v0.2.0",
				"commit", "a1b2c3d",
				"date", "2026-12-18T13:00:00Z",
			},
		},
		{
			name: "fallback to debug build info with dirty flag and shortened revision",
			bi: &debug.BuildInfo{
				Main: debug.Module{Version: "v0.3.1"},
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "1234567890abcdef1234567890abcdef12345678"},
					{Key: "vcs.time", Value: "2026-12-18T10:15:00Z"},
					{Key: "vcs.modified", Value: "true"},
				},
			},
			want: buildinfo.Info{
				Version: "v0.3.1",
				Commit:  "1234567",
				Date:    "2026-12-18T10:15:00Z",
				Dirty:   true,
			},
			wantStr: "zond v0.3.1 (commit 1234567-dirty, built 2026-12-18T10:15:00Z)",
			wantLogKV: []any{
				"version", "v0.3.1",
				"commit", "1234567",
				"date", "2026-12-18T10:15:00Z",
				"dirty", true,
			},
		},
		{
			name: "devel module version falls back to dev",
			bi: &debug.BuildInfo{
				Main: debug.Module{Version: "(devel)"},
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "deadbeefcafe0000111122223333444455556666"},
				},
			},
			want: buildinfo.Info{
				Version: "dev",
				Commit:  "deadbee",
			},
			wantStr: "zond dev (commit deadbee)",
			wantLogKV: []any{
				"version", "dev",
				"commit", "deadbee",
			},
		},
		{
			name:    "date only",
			ver:     "0.1.0",
			date:    "2026-12-18T13:00:00Z",
			want:    buildinfo.Info{Version: "0.1.0", Date: "2026-12-18T13:00:00Z"},
			wantStr: "zond 0.1.0 (built 2026-12-18T13:00:00Z)",
			wantLogKV: []any{
				"version", "0.1.0",
				"date", "2026-12-18T13:00:00Z",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := buildinfo.Resolve(tc.ver, tc.commit, tc.date, tc.bi)
			if got != tc.want {
				t.Fatalf("Resolve() = %+v, want %+v", got, tc.want)
			}
			if gotStr := got.String(); gotStr != tc.wantStr {
				t.Fatalf("String() = %q, want %q", gotStr, tc.wantStr)
			}
			if gotKV := got.LogArgs(); !reflect.DeepEqual(gotKV, tc.wantLogKV) {
				t.Fatalf("LogArgs() = %#v, want %#v", gotKV, tc.wantLogKV)
			}
		})
	}
}

func TestCurrentAlwaysHasVersion(t *testing.T) {
	got := buildinfo.Current()
	if got.Version == "" {
		t.Fatal("Current().Version must not be empty")
	}
}
