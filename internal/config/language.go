package config

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// ResolveLanguage resolves a user language preference ("system", "en", "ru")
// against the detected system language, falling back to English.
func ResolveLanguage(pref, systemLang string) string {
	switch strings.ToLower(strings.TrimSpace(pref)) {
	case LanguageRu:
		return LanguageRu
	case LanguageEn:
		return LanguageEn
	default:
		return MatchSupportedLanguage(systemLang)
	}
}

// MatchSupportedLanguage maps a locale or BCP-47 language tag (e.g. "ru_RU.UTF-8", "en-US", "de-DE")
// to a supported Zond UI language ("ru" or "en"), falling back to English for unsupported locales.
func MatchSupportedLanguage(locale string) string {
	primary := primaryLanguageSubtag(locale)
	if primary == LanguageRu {
		return LanguageRu
	}
	return LanguageEn
}

// DetectSystemLanguage inspects OS locale settings and returns a supported language ("ru" or "en"),
// falling back to English when the system language is unsupported or cannot be determined.
func DetectSystemLanguage(getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}

	if tag, ok := detectEnvLocale(getenv); ok {
		return MatchSupportedLanguage(tag)
	}

	if runtime.GOOS == "darwin" {
		if tag, ok := detectDarwinSystemLanguage(); ok {
			return MatchSupportedLanguage(tag)
		}
	}

	return LanguageEn
}

func detectEnvLocale(getenv func(string) string) (string, bool) {
	for _, key := range []string{"LC_ALL", "LC_MESSAGES"} {
		if v := strings.TrimSpace(getenv(key)); v != "" && !isCLocale(v) {
			return v, true
		}
	}
	if raw := strings.TrimSpace(getenv("LANGUAGE")); raw != "" {
		for _, part := range strings.Split(raw, ":") {
			part = strings.TrimSpace(part)
			if part != "" && !isCLocale(part) {
				return part, true
			}
		}
	}
	if v := strings.TrimSpace(getenv("LANG")); v != "" && !isCLocale(v) {
		return v, true
	}
	return "", false
}

func detectDarwinSystemLanguage() (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	out, err := exec.CommandContext(ctx, "defaults", "read", "-g", "AppleLanguages").Output()
	if err != nil {
		return "", false
	}
	return parseAppleLanguagesOutput(string(out))
}

func parseAppleLanguagesOutput(out string) (string, bool) {
	for _, line := range strings.Split(out, "\n") {
		s := strings.TrimSpace(line)
		if s == "" || s == "(" || s == ")" {
			continue
		}
		s = strings.TrimSuffix(s, ",")
		s = strings.TrimSpace(s)
		s = strings.Trim(s, `"`)
		if s != "" && !isCLocale(s) {
			return s, true
		}
	}
	return "", false
}

func primaryLanguageSubtag(locale string) string {
	s := strings.TrimSpace(locale)
	s = strings.Trim(s, `"`)
	if idx := strings.IndexAny(s, ".@"); idx >= 0 {
		s = s[:idx]
	}
	if idx := strings.IndexAny(s, "-_"); idx >= 0 {
		s = s[:idx]
	}
	return strings.ToLower(strings.TrimSpace(s))
}

func isCLocale(locale string) bool {
	p := primaryLanguageSubtag(locale)
	return p == "" || p == "c" || p == "posix"
}
