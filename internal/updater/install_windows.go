//go:build windows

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
	stagedExe := filepath.Join(parentDir, fmt.Sprintf("zond.exe.new.%d", os.Getpid()))
	if err := ExtractSingleFileFromZip(archivePath, "zond.exe", stagedExe, 0o755); err != nil {
		return err
	}

	backupExe := exePath + ".old"
	_ = os.Remove(backupExe)

	// Windows allows renaming a running executable even though it cannot be unlinked in place.
	if err := os.Rename(exePath, backupExe); err != nil {
		_ = os.Remove(stagedExe)
		return fmt.Errorf("move current executable aside: %w", err)
	}
	if err := os.Rename(stagedExe, exePath); err != nil {
		_ = os.Rename(backupExe, exePath)
		_ = os.Remove(stagedExe)
		return fmt.Errorf("install updated executable: %w", err)
	}
	_ = os.RemoveAll(updatesDir)

	// Wait for the current process to exit (so SingleInstance releases its lock) and launch the new zond.exe.
	const psScript = `Wait-Process -Id ([int]$env:ZOND_UPDATE_PID) -Timeout 30 -ErrorAction SilentlyContinue; Start-Process -FilePath $env:ZOND_UPDATE_EXE`
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-WindowStyle", "Hidden", "-Command", psScript)
	cmd.Env = append(os.Environ(),
		"ZOND_UPDATE_PID="+strconv.Itoa(os.Getpid()),
		"ZOND_UPDATE_EXE="+exePath,
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start Windows relaunch helper: %w", err)
	}
	logger.Info("Windows executable replaced; relaunch helper started", "target", exePath)
	return nil
}

func cleanupOldPlatformFiles(exePath string, logger *slog.Logger) {
	backupExe := exePath + ".old"
	if err := os.Remove(backupExe); err == nil {
		logger.Info("removed previous Windows binary backup", "path", backupExe)
	}
}
