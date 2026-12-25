//go:build !darwin && !linux && !windows

package updater

import (
	"context"
	"errors"
	"log/slog"
)

func applyPlatformUpdate(_ context.Context, _, _, _, _ string, _ *slog.Logger) error {
	return errors.New("automatic self-update is not supported on this operating system")
}

func cleanupOldPlatformFiles(_ string, _ *slog.Logger) {}
