//go:build darwin || linux || freebsd

package recorder

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// InstanceLock prevents multiple recorders from writing to the same DataDir.
// Because it uses OS flock(), a crashed process (even SIGKILL) releases the lock
// immediately so restart recovery proceeds without manual cleanup.
type InstanceLock struct {
	file *os.File
	path string
}

// AcquireLock opens and exclusively locks <dataDir>/recorder.lock.
func AcquireLock(dataDir string) (*InstanceLock, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dataDir, "recorder.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("another screenlog recorder holds %s: %w", path, err)
	}
	_ = f.Truncate(0)
	_, _ = f.Seek(0, 0)
	_, _ = fmt.Fprintf(f, "%d %s\n", os.Getpid(), time.Now().Format(time.RFC3339))
	_ = f.Sync()
	return &InstanceLock{file: f, path: path}, nil
}

// Release unlocks and closes the lock file.
func (l *InstanceLock) Release() {
	if l == nil || l.file == nil {
		return
	}
	_ = syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	_ = l.file.Close()
	l.file = nil
}

// IsLocked reports whether another process currently holds <dataDir>/recorder.lock.
func IsLocked(dataDir string) (locked bool, pid int) {
	path := filepath.Join(dataDir, "recorder.lock")
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return false, 0
	}
	defer f.Close()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		data, _ := os.ReadFile(path)
		if len(data) > 0 {
			for i, b := range data {
				if b == ' ' || b == '\n' {
					pid, _ = strconv.Atoi(string(data[:i]))
					break
				}
			}
		}
		return true, pid
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false, 0
}
