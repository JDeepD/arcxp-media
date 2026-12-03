package lockfile

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// FileLock holds an exclusive advisory flock preventing concurrent runs.
type FileLock struct {
	file *os.File
	path string
}

// Acquire acquires a non-blocking exclusive advisory lock at path.
// operation is included in the contention error message (e.g. "download", "pack", "seed", "import").
func Acquire(path, operation string) (*FileLock, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("lock path is required")
	}
	if operation == "" {
		operation = "process"
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create lock dir %q: %w", dir, err)
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open lock file %q: %w", path, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("another arcxp-media %s is already running (lock %q held)", operation, path)
	}
	_ = f.Truncate(0)
	_, _ = f.Seek(0, 0)
	_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
	return &FileLock{file: f, path: path}, nil
}

// AcquireForDB acquires an exclusive lock adjacent to dbPath (`<dbPath>.<operation>.lock`).
// Returns (nil, nil) if dbPath is empty or an in-memory SQLite database.
func AcquireForDB(dbPath, operation string) (*FileLock, error) {
	p := strings.TrimSpace(dbPath)
	if p == "" || p == ":memory:" || strings.HasPrefix(p, "file::memory:") {
		return nil, nil
	}
	return Acquire(p+"."+operation+".lock", operation)
}

// Release unlocks and closes the lockfile.
func (l *FileLock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	_ = syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	err := l.file.Close()
	l.file = nil
	return err
}
