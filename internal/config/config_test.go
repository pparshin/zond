package config

import (
	"strings"
	"testing"
)

func TestSettingsValidateReportsAllErrors(t *testing.T) {
	bad := Settings{
		SchemaVersion:         99,
		RequestTimeoutSeconds: 0,
		MaxResponseBytes:      -1,
		MaxDisplayBytes:       0,
		MaxCacheResponseBytes: -5,
		PollIntervalSeconds:   0,
		LogLevel:              "verbose",
		Theme:                 "sepia",
		Language:              "fr",
	}
	err := bad.Validate()
	if err == nil {
		t.Fatal("expected validation error for invalid settings")
	}
	msg := err.Error()
	for _, field := range []string{
		"schemaVersion",
		"requestTimeoutSeconds",
		"maxResponseBytes",
		"maxDisplayBytes",
		"maxCacheResponseBytes",
		"pollIntervalSeconds",
		"logLevel",
		"theme",
		"language",
	} {
		if !strings.Contains(msg, field) {
			t.Errorf("expected error to mention %q, got:\n%s", field, msg)
		}
	}
}

func TestLoadFromEnvOverrides(t *testing.T) {
	cfgDir := t.TempDir()
	cacheDir := t.TempDir()
	logDir := t.TempDir()
	wsDir := t.TempDir()

	env := map[string]string{
		"ZOND_CONFIG_DIR":     cfgDir,
		"ZOND_CACHE_DIR":      cacheDir,
		"ZOND_LOG_DIR":        logDir,
		"ZOND_WORKSPACES_DIR": wsDir,
		"ZOND_LOG_LEVEL":      "debug",
	}
	paths, settings, err := Load(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if paths.ConfigDir != cfgDir || paths.CacheDir != cacheDir || paths.LogDir != logDir || paths.WorkspacesDir != wsDir {
		t.Fatalf("unexpected paths: %+v", paths)
	}
	if settings.LogLevel != "debug" {
		t.Fatalf("expected LogLevel=debug, got %q", settings.LogLevel)
	}

	env["ZOND_LOG_LEVEL"] = "invalid"
	if _, _, err := Load(func(k string) string { return env[k] }); err == nil {
		t.Fatal("expected Load to fail fast on invalid ZOND_LOG_LEVEL")
	}
}

func TestThemeSettingsPersistenceAndValidation(t *testing.T) {
	cfgDir := t.TempDir()

	defaults := DefaultSettings()
	if defaults.Theme != ThemeSystem {
		t.Fatalf("DefaultSettings().Theme = %q, want %q", defaults.Theme, ThemeSystem)
	}

	// Missing settings file defaults to system theme.
	loaded, err := LoadSettings(cfgDir)
	if err != nil {
		t.Fatalf("LoadSettings(empty): %v", err)
	}
	if loaded.Theme != ThemeSystem {
		t.Fatalf("LoadSettings(empty).Theme = %q, want %q", loaded.Theme, ThemeSystem)
	}

	for _, tc := range []struct {
		in   string
		want string
	}{
		{in: ThemeLight, want: ThemeLight},
		{in: ThemeDark, want: ThemeDark},
		{in: "  DARK ", want: ThemeDark},
		{in: "", want: ThemeSystem},
		{in: ThemeSystem, want: ThemeSystem},
	} {
		s := DefaultSettings()
		s.Theme = tc.in
		if err := SaveSettings(cfgDir, s); err != nil {
			t.Fatalf("SaveSettings(theme=%q): %v", tc.in, err)
		}
		got, err := LoadSettings(cfgDir)
		if err != nil {
			t.Fatalf("LoadSettings(theme=%q): %v", tc.in, err)
		}
		if got.Theme != tc.want {
			t.Fatalf("round-trip theme %q -> %q, want %q", tc.in, got.Theme, tc.want)
		}
	}

	bad := DefaultSettings()
	bad.Theme = "solarized"
	if err := SaveSettings(cfgDir, bad); err == nil {
		t.Fatal("expected SaveSettings to reject invalid theme")
	}
}

func TestLanguageSettingsPersistenceAndValidation(t *testing.T) {
	cfgDir := t.TempDir()

	defaults := DefaultSettings()
	if defaults.Language != LanguageSystem {
		t.Fatalf("DefaultSettings().Language = %q, want %q", defaults.Language, LanguageSystem)
	}

	loaded, err := LoadSettings(cfgDir)
	if err != nil {
		t.Fatalf("LoadSettings(empty): %v", err)
	}
	if loaded.Language != LanguageSystem {
		t.Fatalf("LoadSettings(empty).Language = %q, want %q", loaded.Language, LanguageSystem)
	}

	for _, tc := range []struct {
		in   string
		want string
	}{
		{in: LanguageEn, want: LanguageEn},
		{in: LanguageRu, want: LanguageRu},
		{in: "  RU ", want: LanguageRu},
		{in: "", want: LanguageSystem},
		{in: LanguageSystem, want: LanguageSystem},
	} {
		s := DefaultSettings()
		s.Language = tc.in
		if err := SaveSettings(cfgDir, s); err != nil {
			t.Fatalf("SaveSettings(language=%q): %v", tc.in, err)
		}
		got, err := LoadSettings(cfgDir)
		if err != nil {
			t.Fatalf("LoadSettings(language=%q): %v", tc.in, err)
		}
		if got.Language != tc.want {
			t.Fatalf("round-trip language %q -> %q, want %q", tc.in, got.Language, tc.want)
		}
	}

	bad := DefaultSettings()
	bad.Language = "de"
	if err := SaveSettings(cfgDir, bad); err == nil {
		t.Fatal("expected SaveSettings to reject invalid language")
	}
}

func TestLanguageResolutionAndSystemDetection(t *testing.T) {
	for _, tc := range []struct {
		pref   string
		sys    string
		expect string
	}{
		{pref: LanguageEn, sys: "ru_RU.UTF-8", expect: LanguageEn},
		{pref: LanguageRu, sys: "en_US.UTF-8", expect: LanguageRu},
		{pref: LanguageSystem, sys: "ru_RU.UTF-8", expect: LanguageRu},
		{pref: LanguageSystem, sys: "ru-RU", expect: LanguageRu},
		{pref: LanguageSystem, sys: "en-US", expect: LanguageEn},
		{pref: LanguageSystem, sys: "de_DE.UTF-8", expect: LanguageEn},
		{pref: LanguageSystem, sys: "C.UTF-8", expect: LanguageEn},
		{pref: "", sys: "ru", expect: LanguageRu},
		{pref: "", sys: "", expect: LanguageEn},
	} {
		if got := ResolveLanguage(tc.pref, tc.sys); got != tc.expect {
			t.Errorf("ResolveLanguage(%q, %q) = %q, want %q", tc.pref, tc.sys, got, tc.expect)
		}
	}

	for _, tc := range []struct {
		name   string
		env    map[string]string
		expect string
	}{
		{name: "LC_ALL wins over LANG", env: map[string]string{"LC_ALL": "ru_RU.UTF-8", "LANG": "en_US.UTF-8"}, expect: LanguageRu},
		{name: "LC_MESSAGES used when LC_ALL empty", env: map[string]string{"LC_MESSAGES": "ru_RU.UTF-8", "LANG": "de_DE.UTF-8"}, expect: LanguageRu},
		{name: "LANGUAGE first non-C entry", env: map[string]string{"LANGUAGE": "C:ru_RU:en_US"}, expect: LanguageRu},
		{name: "LANGUAGE unsupported falls back to en", env: map[string]string{"LANGUAGE": "fr_FR:ru_RU"}, expect: LanguageEn},
		{name: "LANG unsupported falls back to en", env: map[string]string{"LANG": "ja_JP.UTF-8"}, expect: LanguageEn},
		{name: "LANG en_US", env: map[string]string{"LANG": "en_US.UTF-8"}, expect: LanguageEn},
	} {
		got := DetectSystemLanguage(func(k string) string { return tc.env[k] })
		if got != tc.expect {
			t.Errorf("%s: DetectSystemLanguage = %q, want %q", tc.name, got, tc.expect)
		}
	}

	plistOut := "(\n    \"ru-RU\",\n    \"en-US\"\n)\n"
	if tag, ok := parseAppleLanguagesOutput(plistOut); !ok || tag != "ru-RU" {
		t.Fatalf("parseAppleLanguagesOutput = (%q, %v), want (\"ru-RU\", true)", tag, ok)
	}
}

func TestAutoCheckUpdatesDefaultsAndPersistence(t *testing.T) {
	cfgDir := t.TempDir()

	defaults := DefaultSettings()
	if !defaults.AutoCheckUpdates {
		t.Fatal("DefaultSettings().AutoCheckUpdates = false, want true")
	}

	// Missing settings file defaults to true.
	loaded, err := LoadSettings(cfgDir)
	if err != nil {
		t.Fatalf("LoadSettings(empty): %v", err)
	}
	if !loaded.AutoCheckUpdates {
		t.Fatal("LoadSettings(empty).AutoCheckUpdates = false, want true")
	}

	// Explicit false persists and reloads as false.
	s := DefaultSettings()
	s.AutoCheckUpdates = false
	if err := SaveSettings(cfgDir, s); err != nil {
		t.Fatalf("SaveSettings(false): %v", err)
	}
	loaded, err = LoadSettings(cfgDir)
	if err != nil {
		t.Fatalf("LoadSettings(false): %v", err)
	}
	if loaded.AutoCheckUpdates {
		t.Fatal("LoadSettings(false).AutoCheckUpdates = true, want false")
	}

	// Explicit true persists and reloads as true.
	s.AutoCheckUpdates = true
	if err := SaveSettings(cfgDir, s); err != nil {
		t.Fatalf("SaveSettings(true): %v", err)
	}
	loaded, err = LoadSettings(cfgDir)
	if err != nil {
		t.Fatalf("LoadSettings(true): %v", err)
	}
	if !loaded.AutoCheckUpdates {
		t.Fatal("LoadSettings(true).AutoCheckUpdates = false, want true")
	}
}
