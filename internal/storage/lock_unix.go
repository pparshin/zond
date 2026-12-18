//go:build unix

package storage

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// FileLock holds an exclusive advisory flock on a workspace lock file.
type FileLock struct {
	file *os.File
}

// AcquireWorkspaceLock tries to acquire a non-blocking exclusive flock on <dir>/.zond.lock.
// If another process holds the lock, it returns (nil, true, nil) indicating read-only mode.
func AcquireWorkspaceLock(dir string) (*FileLock, bool, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, false, fmt.Errorf("mkdir workspace: %w", err)
	}
	lockPath := filepath.Join(dir, ".zond.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, fmt.Errorf("open lock file: %w", err)
	}
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("flock workspace: %w", err)
	}
	return &FileLock{file: f}, false, nil
}

// Release releases the advisory flock and closes the descriptor.
func (l *FileLock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	errUnlock := syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	errClose := l.file.Close()
	l.file = nil
	if errUnlock != nil {
		return errUnlock
	}
	return errClose
}
