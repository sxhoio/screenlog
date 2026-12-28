//go:build !darwin && !linux && !freebsd

package recorder

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// InstanceLock provides a best-effort exclusive lock file stub on non-Unix
// platforms. Windows LockFileEx implementation is pending verification.
type InstanceLock struct {
	file *os.File
	path string
}

// AcquireLock creates <dataDir>/recorder.lock exclusively.
func AcquireLock(dataDir string) (*InstanceLock, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dataDir, "recorder.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("lock file exists or unavailable (%s): %w", path, err)
	}
	_, _ = fmt.Fprintf(f, "%d %s\n", os.Getpid(), time.Now().Format(time.RFC3339))
	_ = f.Sync()
	return &InstanceLock{file: f, path: path}, nil
}

// Release removes the lock file.
func (l *InstanceLock) Release() {
	if l == nil || l.file == nil {
		return
	}
	_ = l.file.Close()
	_ = os.Remove(l.path)
	l.file = nil
}

// IsLocked checks whether <dataDir>/recorder.lock exists and extracts its PID.
func IsLocked(dataDir string) (locked bool, pid int) {
	path := filepath.Join(dataDir, "recorder.lock")
	data, err := os.ReadFile(path)
	if err != nil {
		return false, 0
	}
	for i, b := range data {
		if b == ' ' || b == '\n' {
			pid, _ = strconv.Atoi(string(data[:i]))
			break
		}
	}
	return true, pid
}
