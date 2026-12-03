package lockfile

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestAcquireAndContention(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "media.db")

	l1, err := AcquireForDB(dbPath, "download")
	if err != nil {
		t.Fatalf("first AcquireForDB: %v", err)
	}
	if l1 == nil {
		t.Fatalf("expected non-nil lock")
	}

	// Second acquisition on the same DB+op must fail immediately.
	if l2, err := AcquireForDB(dbPath, "download"); err == nil {
		_ = l2.Release()
		t.Fatalf("expected contention error on second AcquireForDB")
	} else if !strings.Contains(err.Error(), "already running") {
		t.Fatalf("unexpected contention error: %v", err)
	}

	// Different operation on the same DB uses a distinct lockfile and succeeds.
	packLock, err := AcquireForDB(dbPath, "pack")
	if err != nil {
		t.Fatalf("distinct op AcquireForDB(pack): %v", err)
	}
	_ = packLock.Release()

	// After releasing l1, re-acquiring download lock succeeds.
	if err := l1.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	l3, err := AcquireForDB(dbPath, "download")
	if err != nil {
		t.Fatalf("re-acquire after Release: %v", err)
	}
	_ = l3.Release()

	// In-memory DB returns (nil, nil) and Release is nil-safe.
	memLock, err := AcquireForDB(":memory:", "download")
	if err != nil || memLock != nil {
		t.Fatalf("expected (nil, nil) for :memory:, got (%v, %v)", memLock, err)
	}
	if err := memLock.Release(); err != nil {
		t.Fatalf("nil Release: %v", err)
	}
}
