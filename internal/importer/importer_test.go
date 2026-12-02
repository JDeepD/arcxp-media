package importer

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jdeepd/arcxp-media/internal/store"
)

type mockRunner struct {
	calls    int
	failOnce bool
	lastArgs []string
}

func (m *mockRunner) Run(ctx context.Context, bin string, args []string, logWriter io.Writer) error {
	m.calls++
	m.lastArgs = append([]string(nil), args...)
	_, _ = logWriter.Write([]byte("mock vip import output\n"))
	if m.failOnce && m.calls == 1 {
		return errors.New("transient VIP 502")
	}
	return nil
}

func TestImporterRetryDeleteAndLock(t *testing.T) {
	dir := t.TempDir()
	logsDir := filepath.Join(dir, "logs")
	zipPath := filepath.Join(dir, "site02_pilot_chunk_0001.zip")
	if err := os.WriteFile(zipPath, []byte("zipdata"), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(filepath.Join(dir, "media.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	_, _ = st.UpsertSeedBatch([]store.SeedItem{{
		RemoteID: "P1", URL: "https://cdn/myorg/P1.jpg",
		PoolRel: "myorg/P1.jpg", BlogID: 2, SiteSlug: "pilot",
		WPPostID: 55, DestRel: "sites/2/myorg/P1.jpg",
	}})
	_, _ = st.DB().Exec(`UPDATE assets SET status='completed', file_size=777`)
	cands, _ := st.ListPackCandidates(2, 0, 10)
	if err := st.CommitChunk(store.ChunkRecord{
		ChunkName: "site02_pilot_chunk_0001.zip",
		BlogID:    2, SiteSlug: "pilot", ChunkSeq: 1,
		FilePath: zipPath, FileCount: 1, TotalBytes: 777, ZipBytes: 900,
	}, []int64{cands[0].PlacementID}); err != nil {
		t.Fatal(err)
	}

	// Verify flock contention prevents concurrent imports.
	held, err := AcquireLock(filepath.Join(logsDir, "import.lock"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Run(context.Background(), st, Options{
		VIPApp:  "my-app.production",
		LogsDir: logsDir,
		Runner:  &mockRunner{},
	}); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("expected flock contention error, got %v", err)
	}
	_ = held.Release()

	// Run with fail-once retry + delete-after-import.
	mr := &mockRunner{failOnce: true}
	sum, err := Run(context.Background(), st, Options{
		VIPApp:            "my-app.production",
		LogsDir:           logsDir,
		Overwrite:         true,
		SaveErrorLog:      true,
		MaxRetries:        3,
		RetryDelay:        10 * time.Millisecond,
		ImportDelay:       1 * time.Millisecond,
		DeleteAfterImport: true,
		Runner:            mr,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if mr.calls != 2 || sum.ChunksImported != 1 || sum.ChunksDeleted != 1 {
		t.Fatalf("unexpected import result: calls=%d sum=%+v", mr.calls, sum)
	}
	if _, err := os.Stat(zipPath); !os.IsNotExist(err) {
		t.Fatalf("expected local zip deleted after import")
	}

	// Verify backfill still emits rows for deleted (post-import) chunks.
	n, err := st.StreamBackfillRows([]int{2}, "", func(r store.BackfillRow) error {
		if r.WPPostID != 55 || r.FileSize != 777 {
			t.Fatalf("unexpected backfill row: %+v", r)
		}
		return nil
	})
	if err != nil || n != 1 {
		t.Fatalf("expected 1 backfill row after delete-after-import, got n=%d err=%v", n, err)
	}
}
