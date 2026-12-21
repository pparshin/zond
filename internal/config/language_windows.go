//go:build windows

package config

import (
	"strings"

	"golang.org/x/sys/windows"
)

func detectOSSystemLanguage() (string, bool) {
	langs, err := windows.GetUserPreferredUILanguages(windows.MUI_LANGUAGE_NAME)
	if err != nil {
		return "", false
	}
	for _, lang := range langs {
		lang = strings.TrimSpace(lang)
		if lang != "" && !isCLocale(lang) {
			return lang, true
		}
	}
	return "", false
}
