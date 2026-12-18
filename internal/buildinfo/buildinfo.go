package buildinfo

import (
	"fmt"
	"runtime/debug"
	"strings"
)

// Build metadata injected at link time via -ldflags -X.
var (
	version string
	commit  string
	date    string
)

// Info describes the compiled Zond binary.
type Info struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
	Date    string `json:"date"`
	Dirty   bool   `json:"dirty,omitempty"`
}

// Current returns build metadata resolved from link-time variables with
// fallback to Go's embedded runtime/debug.BuildInfo.
func Current() Info {
	bi, _ := debug.ReadBuildInfo()
	return Resolve(version, commit, date, bi)
}

// Resolve merges explicit link-time build metadata with runtime/debug.BuildInfo
// fallbacks. Explicit non-empty values take precedence over embedded VCS info.
func Resolve(ver, rev, buildDate string, bi *debug.BuildInfo) Info {
	info := Info{
		Version: strings.TrimSpace(ver),
		Commit:  strings.TrimSpace(rev),
		Date:    strings.TrimSpace(buildDate),
	}

	if bi != nil {
		if info.Version == "" && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
			info.Version = bi.Main.Version
		}
		for _, setting := range bi.Settings {
			switch setting.Key {
			case "vcs.revision":
				if info.Commit == "" {
					info.Commit = strings.TrimSpace(setting.Value)
				}
			case "vcs.time":
				if info.Date == "" {
					info.Date = strings.TrimSpace(setting.Value)
				}
			case "vcs.modified":
				if setting.Value == "true" {
					info.Dirty = true
				}
			}
		}
	}

	if info.Version == "" {
		info.Version = "dev"
	}
	if len(info.Commit) > 12 {
		info.Commit = info.Commit[:7]
	}

	return info
}

// String formats build information for CLI output (e.g. --version).
func (i Info) String() string {
	ver := i.Version
	if ver == "" {
		ver = "dev"
	}

	var details []string
	if i.Commit != "" {
		c := i.Commit
		if i.Dirty {
			c += "-dirty"
		}
		details = append(details, "commit "+c)
	}
	if i.Date != "" {
		details = append(details, "built "+i.Date)
	}

	if len(details) == 0 {
		return "zond " + ver
	}
	return fmt.Sprintf("zond %s (%s)", ver, strings.Join(details, ", "))
}

// LogArgs returns structured key-value pairs suitable for slog logging.
func (i Info) LogArgs() []any {
	ver := i.Version
	if ver == "" {
		ver = "dev"
	}
	args := []any{"version", ver}
	if i.Commit != "" {
		args = append(args, "commit", i.Commit)
	}
	if i.Date != "" {
		args = append(args, "date", i.Date)
	}
	if i.Dirty {
		args = append(args, "dirty", true)
	}
	return args
}
