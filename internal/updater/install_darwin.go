//go:build darwin

package updater

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
)

func applyPlatformUpdate(ctx context.Context, exePath, archivePath, _, updatesDir string, logger *slog.Logger) error {
	targetApp, ok := macOSAppBundlePath(exePath)
	if !ok {
		return errors.New("macOS self-update requires running from Zond.app bundle")
	}

	if err := ValidateZipArchive(archivePath); err != nil {
		return fmt.Errorf("validate darwin zip: %w", err)
	}

	stageDir := filepath.Join(updatesDir, "staged")
	_ = os.RemoveAll(stageDir)
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		return fmt.Errorf("create staging dir: %w", err)
	}

	// Use macOS ditto so resource forks, symlinks, permissions, and code signatures are preserved.
	extractCmd := exec.CommandContext(ctx, "/usr/bin/ditto", "-x", "-k", archivePath, stageDir)
	if out, err := extractCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("extract Zond.app: %w (%s)", err, string(out))
	}

	stagedApp := filepath.Join(stageDir, "Zond.app")
	if info, err := os.Stat(filepath.Join(stagedApp, "Contents", "MacOS", "zond")); err != nil || info.IsDir() {
		return errors.New("extracted archive does not contain a valid Zond.app bundle")
	}

	// Verify the bundle's macOS code signature (works for both Developer ID and ad-hoc signed bundles).
	verifyCmd := exec.CommandContext(ctx, "/usr/bin/codesign", "--verify", "--deep", "--strict", stagedApp)
	if out, err := verifyCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("verify extracted Zond.app signature: %w (%s)", err, string(out))
	}

	// Launch a detached helper that waits for this PID to exit, swaps Zond.app atomically,
	// relaunches Zond.app, and cleans up the staging directory.
	const script = `
pid="$1"
staged="$2"
target="$3"
cleanup_dir="$4"
backup="${target}.old.${pid}"

i=0
while kill -0 "$pid" 2>/dev/null; do
  i=$((i + 1))
  if [ "$i" -ge 300 ]; then
    exit 1
  fi
  sleep 0.1
done

rm -rf "$backup"
if ! mv "$target" "$backup"; then
  exit 1
fi
if ! mv "$staged" "$target"; then
  mv "$backup" "$target" 2>/dev/null || true
  exit 1
fi
rm -rf "$backup" "$cleanup_dir"
open -n "$target"
`
	cmd := exec.Command("/bin/sh", "-c", script, "zond-updater",
		strconv.Itoa(os.Getpid()),
		stagedApp,
		targetApp,
		updatesDir,
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start macOS update helper: %w", err)
	}
	logger.Info("macOS update staged; relaunch helper started", "target", targetApp)
	return nil
}

func cleanupOldPlatformFiles(_ string, _ *slog.Logger) {
	// macOS helper cleans up backup bundle immediately after swap.
}
