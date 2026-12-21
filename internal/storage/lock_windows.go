//go:build windows

package storage

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// FileLock holds an exclusive advisory file lock on a workspace lock file.
type FileLock struct {
	file *os.File
}

// AcquireWorkspaceLock tries to acquire a non-blocking exclusive lock on <dir>/.zond.lock.
// If another process holds the lock, it returns (nil, true, nil) indicating read-only mode.
func AcquireWorkspaceLock(dir string) (*FileLock, bool, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, false, fmt.Errorf("mkdir workspace: %w", err)
	}
	lockPath := filepath.Join(dir, ".zond.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		if errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("open lock file: %w", err)
	}
	var ol windows.Overlapped
	err = windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0,
		1,
		0,
		&ol,
	)
	if err != nil {
		_ = f.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("lock workspace: %w", err)
	}
	return &FileLock{file: f}, false, nil
}

// Release releases the file lock and closes the handle.
func (l *FileLock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	var ol windows.Overlapped
	errUnlock := windows.UnlockFileEx(windows.Handle(l.file.Fd()), 0, 1, 0, &ol)
	errClose := l.file.Close()
	l.file = nil
	if errUnlock != nil {
		return errUnlock
	}
	return errClose
}
