//go:build linux

package updater

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
)

func applyPlatformUpdate(_ context.Context, exePath, archivePath, _, updatesDir string, logger *slog.Logger) error {
	parentDir := filepath.Dir(exePath)
	stagedBin := filepath.Join(parentDir, fmt.Sprintf(".zond-update-%d", os.Getpid()))
	if err := ExtractSingleFileFromTarGz(archivePath, "zond", stagedBin, 0o755); err != nil {
		return err
	}

	// On Linux, replacing a running executable via atomic rename is safe; the kernel keeps
	// the old inode alive until this process exits.
	if err := os.Rename(stagedBin, exePath); err != nil {
		_ = os.Remove(stagedBin)
		return fmt.Errorf("replace binary %s: %w", exePath, err)
	}
	_ = os.RemoveAll(updatesDir)

	const script = `
pid="$1"
exe="$2"
i=0
while kill -0 "$pid" 2>/dev/null; do
  i=$((i + 1))
  if [ "$i" -ge 300 ]; then
    exit 1
  fi
  sleep 0.1
done
exec "$exe" >/dev/null 2>&1
`
	cmd := exec.Command("/bin/sh", "-c", script, "zond-updater",
		strconv.Itoa(os.Getpid()),
		exePath,
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start Linux relaunch helper: %w", err)
	}
	logger.Info("Linux binary replaced; relaunch helper started", "target", exePath)
	return nil
}

func cleanupOldPlatformFiles(_ string, _ *slog.Logger) {
	// Atomic rename on Linux leaves no .old file behind.
}
