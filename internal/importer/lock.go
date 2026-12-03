package importer

import "github.com/jdeepd/arcxp-media/internal/lockfile"

// FileLock holds an exclusive advisory flock preventing concurrent VIP imports.
type FileLock = lockfile.FileLock

// AcquireLock acquires a non-blocking exclusive lock at path.
func AcquireLock(path string) (*FileLock, error) {
	return lockfile.Acquire(path, "import")
}
