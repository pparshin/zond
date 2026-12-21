//go:build !windows

package config

import (
	"context"
	"os/exec"
	"runtime"
	"time"
)

func detectOSSystemLanguage() (string, bool) {
	if runtime.GOOS == "darwin" {
		return detectDarwinSystemLanguage()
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
