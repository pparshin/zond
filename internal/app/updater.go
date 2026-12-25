package app

import (
	"context"
	"slices"
	"time"

	"github.com/zond-app/zond/internal/config"
	"github.com/zond-app/zond/internal/updater"
)

// SetAutoCheckUpdates persists whether Zond checks GitHub for stable updates on startup.
func (s *Service) SetAutoCheckUpdates(enabled bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	next := s.settings
	next.Workspaces = slices.Clone(s.settings.Workspaces)
	next.AutoCheckUpdates = enabled
	if err := config.SaveSettings(s.paths.ConfigDir, next); err != nil {
		return err
	}
	s.settings.AutoCheckUpdates = enabled
	return nil
}

// UpdateStatus returns the latest snapshot of application update status.
func (s *Service) UpdateStatus() updater.Status {
	return s.updater.Status()
}

// CheckForUpdates checks for a newer stable GitHub release.
// When force is false, a recent cached check is reused.
func (s *Service) CheckForUpdates(ctx context.Context, force bool) (updater.Status, error) {
	return s.updater.Check(ctx, force)
}

// InstallUpdate downloads, verifies (Ed25519 signature + SHA-256), and stages the latest release.
func (s *Service) InstallUpdate(ctx context.Context) error {
	return s.updater.Install(ctx)
}

// StartAutoUpdateCheck cleans up leftover files from any previous update and, if enabled in settings,
// performs a background check for a newer stable release after a short startup delay.
func (s *Service) StartAutoUpdateCheck(ctx context.Context) {
	s.updater.CleanupOldFiles()

	if !s.Settings().AutoCheckUpdates {
		return
	}

	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return
	case <-timer.C:
	}

	if !s.Settings().AutoCheckUpdates {
		return
	}

	checkCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if _, err := s.updater.Check(checkCtx, false); err != nil && ctx.Err() == nil {
		s.logger.Debug("background update check failed", "error", err)
	}
}
