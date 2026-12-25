package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	AppName              = "zond"
	DefaultTimeoutSec    = 30
	DefaultMaxRespBytes  = 16 * 1024 * 1024 // 16 MiB read limit
	DefaultMaxDisplayB   = 2 * 1024 * 1024  // 2 MiB UI display limit
	DefaultMaxLogBytes   = 5 * 1024 * 1024  // 5 MiB per log file
	DefaultPollIntervalS = 5

	ThemeSystem = "system"
	ThemeLight  = "light"
	ThemeDark   = "dark"

	LanguageSystem = "system"
	LanguageEn     = "en"
	LanguageRu     = "ru"
)

// WorkspaceEntry represents a registered workspace in Zond's local registry.
type WorkspaceEntry struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Path string `json:"path"`
}

// Settings holds persisted application preferences stored in os.UserConfigDir()/zond/settings.json.
type Settings struct {
	SchemaVersion         int              `json:"schemaVersion"`
	LastWorkspaceID       string           `json:"lastWorkspaceId,omitempty"`
	Workspaces            []WorkspaceEntry `json:"workspaces,omitempty"`
	LastCollectionID      string           `json:"lastCollectionId,omitempty"`
	LastEnvironmentName   string           `json:"lastEnvironmentName,omitempty"`
	LastItemKey           string           `json:"lastItemKey,omitempty"`
	RequestTimeoutSeconds int              `json:"requestTimeoutSeconds"`
	MaxResponseBytes      int64            `json:"maxResponseBytes"`
	MaxDisplayBytes       int64            `json:"maxDisplayBytes"`
	MaxCacheResponseBytes int64            `json:"maxCacheResponseBytes"`
	StoreLastResponse     bool             `json:"storeLastResponse"`
	PollIntervalSeconds   int              `json:"pollIntervalSeconds"`
	LogLevel              string           `json:"logLevel,omitempty"`
	Theme                 string           `json:"theme,omitempty"`
	Language              string           `json:"language,omitempty"`
	AutoCheckUpdates      bool             `json:"autoCheckUpdates"`
}

// Paths holds resolved OS-standard directories for Zond.
type Paths struct {
	ConfigDir     string
	CacheDir      string
	LogDir        string
	WorkspacesDir string
}

// DefaultSettings returns conservative, safe defaults.
func DefaultSettings() Settings {
	return Settings{
		SchemaVersion:         1,
		RequestTimeoutSeconds: DefaultTimeoutSec,
		MaxResponseBytes:      DefaultMaxRespBytes,
		MaxDisplayBytes:       DefaultMaxDisplayB,
		MaxCacheResponseBytes: 4 * 1024 * 1024,
		StoreLastResponse:     true,
		PollIntervalSeconds:   DefaultPollIntervalS,
		LogLevel:              "info",
		Theme:                 ThemeSystem,
		Language:              LanguageSystem,
		AutoCheckUpdates:      true,
	}
}

// Load resolves application paths, loads settings.json (applying optional env overrides),
// and validates the resulting Settings, reporting all invalid fields at once.
func Load(getenv func(string) string) (Paths, Settings, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	paths, err := ResolvePaths(getenv)
	if err != nil {
		return Paths{}, Settings{}, err
	}
	settings, err := LoadSettings(paths.ConfigDir)
	if err != nil {
		return Paths{}, Settings{}, err
	}
	if lvl := getenv("ZOND_LOG_LEVEL"); lvl != "" {
		settings.LogLevel = lvl
	}
	if err := settings.Validate(); err != nil {
		return Paths{}, Settings{}, fmt.Errorf("invalid settings: %w", err)
	}
	return paths, settings, nil
}

// ResolvePaths determines platform-standard directories per PLAN.md §6 & §8.
// On macOS logs go to ~/Library/Logs/Zond; on Windows to %LocalAppData%\zond\logs;
// on Linux to $XDG_STATE_HOME/zond (~/.local/state/zond).
func ResolvePaths(getenv func(string) string) (Paths, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	cfgBase, err := os.UserConfigDir()
	if err != nil {
		return Paths{}, fmt.Errorf("resolve user config dir: %w", err)
	}
	cacheBase, err := os.UserCacheDir()
	if err != nil {
		return Paths{}, fmt.Errorf("resolve user cache dir: %w", err)
	}

	var logDir string
	if override := getenv("ZOND_LOG_DIR"); override != "" {
		logDir = override
	} else {
		switch runtime.GOOS {
		case "darwin":
			home, err := os.UserHomeDir()
			if err != nil {
				return Paths{}, fmt.Errorf("resolve user home dir: %w", err)
			}
			logDir = filepath.Join(home, "Library", "Logs", "Zond")
		case "windows":
			logDir = filepath.Join(cacheBase, AppName, "logs")
		default:
			stateHome := getenv("XDG_STATE_HOME")
			if stateHome == "" {
				home, err := os.UserHomeDir()
				if err != nil {
					return Paths{}, fmt.Errorf("resolve user home dir: %w", err)
				}
				stateHome = filepath.Join(home, ".local", "state")
			}
			logDir = filepath.Join(stateHome, AppName)
		}
	}

	cfgDir := filepath.Join(cfgBase, AppName)
	if override := getenv("ZOND_CONFIG_DIR"); override != "" {
		cfgDir = override
	}
	cacheDir := filepath.Join(cacheBase, AppName)
	if override := getenv("ZOND_CACHE_DIR"); override != "" {
		cacheDir = override
	}
	workspacesDir := getenv("ZOND_WORKSPACES_DIR")
	if workspacesDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return Paths{}, fmt.Errorf("resolve user home dir: %w", err)
		}
		workspacesDir = filepath.Join(home, ".zond")
	}

	p := Paths{
		ConfigDir:     cfgDir,
		CacheDir:      cacheDir,
		LogDir:        logDir,
		WorkspacesDir: workspacesDir,
	}
	for _, dir := range []string{p.ConfigDir, p.CacheDir, p.LogDir, p.WorkspacesDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return Paths{}, fmt.Errorf("create dir %s: %w", dir, err)
		}
	}
	return p, nil
}

// LoadSettings reads settings.json from configDir, falling back to defaults if absent.
func LoadSettings(configDir string) (Settings, error) {
	s := DefaultSettings()
	path := filepath.Join(configDir, "settings.json")
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s, nil
		}
		return s, fmt.Errorf("read settings: %w", err)
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return DefaultSettings(), fmt.Errorf("parse settings: %w", err)
	}
	return s.normalized(), nil
}

// SaveSettings validates and atomically persists settings.json with 0600 permissions.
func SaveSettings(configDir string, s Settings) error {
	s = s.normalized()
	if err := s.Validate(); err != nil {
		return fmt.Errorf("invalid settings: %w", err)
	}
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return fmt.Errorf("mkdir config dir: %w", err)
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal settings: %w", err)
	}
	data = append(data, '\n')
	path := filepath.Join(configDir, "settings.json")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write temp settings: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("replace settings: %w", err)
	}
	return nil
}

// Validate checks all Settings fields and returns every invalid value joined in one error.
func (s Settings) Validate() error {
	var errs []error
	if s.SchemaVersion < 1 || s.SchemaVersion > 1 {
		errs = append(errs, fmt.Errorf("schemaVersion %d is unsupported", s.SchemaVersion))
	}
	if s.RequestTimeoutSeconds <= 0 {
		errs = append(errs, fmt.Errorf("requestTimeoutSeconds must be positive (got %d)", s.RequestTimeoutSeconds))
	}
	if s.MaxResponseBytes <= 0 {
		errs = append(errs, fmt.Errorf("maxResponseBytes must be positive (got %d)", s.MaxResponseBytes))
	}
	if s.MaxDisplayBytes <= 0 {
		errs = append(errs, fmt.Errorf("maxDisplayBytes must be positive (got %d)", s.MaxDisplayBytes))
	}
	if s.MaxCacheResponseBytes <= 0 {
		errs = append(errs, fmt.Errorf("maxCacheResponseBytes must be positive (got %d)", s.MaxCacheResponseBytes))
	}
	if s.PollIntervalSeconds <= 0 {
		errs = append(errs, fmt.Errorf("pollIntervalSeconds must be positive (got %d)", s.PollIntervalSeconds))
	}
	switch strings.ToLower(strings.TrimSpace(s.LogLevel)) {
	case "debug", "info", "warn", "warning", "error":
	default:
		errs = append(errs, fmt.Errorf("logLevel %q must be one of debug, info, warn, error", s.LogLevel))
	}
	switch strings.ToLower(strings.TrimSpace(s.Theme)) {
	case "", ThemeSystem, ThemeLight, ThemeDark:
	default:
		errs = append(errs, fmt.Errorf("theme %q must be one of system, light, dark", s.Theme))
	}
	switch strings.ToLower(strings.TrimSpace(s.Language)) {
	case "", LanguageSystem, LanguageEn, LanguageRu:
	default:
		errs = append(errs, fmt.Errorf("language %q must be one of system, en, ru", s.Language))
	}
	return errors.Join(errs...)
}

// RequestTimeout returns the configured request timeout as a time.Duration.
func (s Settings) RequestTimeout() time.Duration {
	if s.RequestTimeoutSeconds <= 0 {
		return DefaultTimeoutSec * time.Second
	}
	return time.Duration(s.RequestTimeoutSeconds) * time.Second
}

func (s Settings) normalized() Settings {
	if s.SchemaVersion <= 0 {
		s.SchemaVersion = 1
	}
	if s.RequestTimeoutSeconds <= 0 {
		s.RequestTimeoutSeconds = DefaultTimeoutSec
	}
	if s.MaxResponseBytes <= 0 {
		s.MaxResponseBytes = DefaultMaxRespBytes
	}
	if s.MaxDisplayBytes <= 0 {
		s.MaxDisplayBytes = DefaultMaxDisplayB
	}
	if s.MaxCacheResponseBytes <= 0 {
		s.MaxCacheResponseBytes = 4 * 1024 * 1024
	}
	if s.PollIntervalSeconds <= 0 {
		s.PollIntervalSeconds = DefaultPollIntervalS
	}
	if s.LogLevel == "" {
		s.LogLevel = "info"
	}
	s.Theme = strings.ToLower(strings.TrimSpace(s.Theme))
	if s.Theme == "" {
		s.Theme = ThemeSystem
	}
	s.Language = strings.ToLower(strings.TrimSpace(s.Language))
	if s.Language == "" {
		s.Language = LanguageSystem
	}
	return s
}
