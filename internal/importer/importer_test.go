package importer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jdeepd/arcxp-media/internal/store"
)

type mockRunner struct {
	calls    int
	failOnce bool
	output   string
	lastArgs []string
}

func (m *mockRunner) Run(ctx context.Context, bin string, args []string, logWriter io.Writer) error {
	m.calls++
	m.lastArgs = append([]string(nil), args...)
	if m.output != "" {
		_, _ = logWriter.Write([]byte(m.output))
	} else {
		_, _ = logWriter.Write([]byte("Status: COMPLETED ✓ : The imported files should be visible on your App\n"))
	}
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

func TestImporterPerFileErrorsJSONExcludesFailedFromBackfill(t *testing.T) {
	dir := t.TempDir()
	logsDir := filepath.Join(dir, "logs")
	zipPath := filepath.Join(dir, "site02_pilot_chunk_0001.zip")
	if err := os.WriteFile(zipPath, []byte("zipdata"), 0o644); err != nil {
		t.Fatal(err)
	}

	errJSONPath := filepath.Join(dir, "media-import-errors.json")
	if err := os.WriteFile(errJSONPath, []byte(`[{"file":"uploads/sites/2/myorg/BAD.jpg","error":"corrupt image"}]`), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(filepath.Join(dir, "media.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	_, _ = st.UpsertSeedBatch([]store.SeedItem{
		{RemoteID: "OK1", URL: "https://cdn/myorg/OK1.jpg", PoolRel: "myorg/OK1.jpg", BlogID: 2, SiteSlug: "pilot", WPPostID: 10, DestRel: "sites/2/myorg/OK1.jpg"},
		{RemoteID: "BAD", URL: "https://cdn/myorg/BAD.jpg", PoolRel: "myorg/BAD.jpg", BlogID: 2, SiteSlug: "pilot", WPPostID: 11, DestRel: "sites/2/myorg/BAD.jpg"},
	})
	_, _ = st.DB().Exec(`UPDATE assets SET status='completed', file_size=500`)
	cands, _ := st.ListPackCandidates(2, 0, 10)
	if err := st.CommitChunk(store.ChunkRecord{
		ChunkName: "site02_pilot_chunk_0001.zip",
		BlogID:    2, SiteSlug: "pilot", ChunkSeq: 1,
		FilePath: zipPath, FileCount: 2, TotalBytes: 1000, ZipBytes: 1100,
	}, []int64{cands[0].PlacementID, cands[1].PlacementID}); err != nil {
		t.Fatal(err)
	}

	// VIP exits 0, reports 1 file failed, and writes JSON error list.
	mr := &mockRunner{
		output: fmt.Sprintf("Total files imported: 1\nFiles failed: 1\nMedia import completed with errors\nFile errors exported to: %s\n", errJSONPath),
	}
	sum, err := Run(context.Background(), st, Options{
		VIPApp:            "my-app.production",
		LogsDir:           logsDir,
		ExportErrorsJSON:  true,
		DeleteAfterImport: true, // must NOT delete zip when per-file errors occurred
		Runner:            mr,
	})
	if err != nil {
		t.Fatalf("expected partial import to succeed with failed file excluded, got: %v", err)
	}
	if sum.ChunksImported != 1 || sum.FilesFailed != 1 || sum.ChunksDeleted != 0 {
		t.Fatalf("unexpected summary: %+v", sum)
	}
	// Local archive must be preserved on partial failure.
	if _, err := os.Stat(zipPath); err != nil {
		t.Fatalf("expected local zip preserved on partial file errors: %v", err)
	}

	// export-backfill MUST emit ONLY OK1 and exclude BAD.
	var backfilled []string
	n, err := st.StreamBackfillRows([]int{2}, "", func(r store.BackfillRow) error {
		backfilled = append(backfilled, r.RemoteID)
		return nil
	})
	if err != nil || n != 1 || backfilled[0] != "OK1" {
		t.Fatalf("expected only OK1 in backfill, got n=%d ids=%v err=%v", n, backfilled, err)
	}

	// BAD must be recorded as SKIPPED:vip-import-error.
	skipped, err := st.ListSkippedPlacements([]int{2})
	if err != nil || len(skipped) != 1 || skipped[0].RemoteID != "BAD" || skipped[0].Reason != "SKIPPED:vip-import-error" {
		t.Fatalf("expected BAD marked SKIPPED:vip-import-error, got %+v err=%v", skipped, err)
	}
}

func TestImporterPerFileErrorsUnaccountedFailsClosed(t *testing.T) {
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

	_, _ = st.UpsertSeedBatch([]store.SeedItem{
		{RemoteID: "OK1", URL: "https://cdn/myorg/OK1.jpg", PoolRel: "myorg/OK1.jpg", BlogID: 2, SiteSlug: "pilot", WPPostID: 10, DestRel: "sites/2/myorg/OK1.jpg"},
		{RemoteID: "BAD", URL: "https://cdn/myorg/BAD.jpg", PoolRel: "myorg/BAD.jpg", BlogID: 2, SiteSlug: "pilot", WPPostID: 11, DestRel: "sites/2/myorg/BAD.jpg"},
	})
	_, _ = st.DB().Exec(`UPDATE assets SET status='completed', file_size=500`)
	cands, _ := st.ListPackCandidates(2, 0, 10)
	if err := st.CommitChunk(store.ChunkRecord{
		ChunkName: "site02_pilot_chunk_0001.zip",
		BlogID:    2, SiteSlug: "pilot", ChunkSeq: 1,
		FilePath: zipPath, FileCount: 2, TotalBytes: 1000, ZipBytes: 1100,
	}, []int64{cands[0].PlacementID, cands[1].PlacementID}); err != nil {
		t.Fatal(err)
	}

	// VIP exits 0 and says 2 files failed, but only 1 path is listed (unaccounted failure).
	mr := &mockRunner{
		output: "Status: COMPLETED\nTotal files imported: 0\nFiles failed: 2\nERROR failed uploads/sites/2/myorg/BAD.jpg\n",
	}
	sum, err := Run(context.Background(), st, Options{
		VIPApp:            "my-app.production",
		LogsDir:           logsDir,
		MaxRetries:        3,
		RetryDelay:        1 * time.Millisecond,
		DeleteAfterImport: true,
		Runner:            mr,
	})
	if err == nil || !strings.Contains(err.Error(), "failing closed") {
		t.Fatalf("expected fail-closed error, got: %v", err)
	}
	if mr.calls != 1 {
		t.Fatalf("expected 1 attempt without re-uploading zip on exit-0 partial error, got %d", mr.calls)
	}
	if sum.ChunksFailed != 1 || sum.ChunksImported != 0 {
		t.Fatalf("unexpected summary: %+v", sum)
	}

	// Backfill must emit 0 rows (chunk failed) and zero placements mutated on rollback.
	n, err := st.StreamBackfillRows([]int{2}, "", func(r store.BackfillRow) error { return nil })
	if err != nil || n != 0 {
		t.Fatalf("expected 0 backfill rows on failed chunk, got n=%d err=%v", n, err)
	}
	skipped, err := st.ListSkippedPlacements([]int{2})
	if err != nil || len(skipped) != 0 {
		t.Fatalf("expected rollback leaving 0 skipped placements, got %+v err=%v", skipped, err)
	}
}

func TestImporterZeroErrorsTextAndEmptyJSONPassesCleanly(t *testing.T) {
	dir := t.TempDir()
	logsDir := filepath.Join(dir, "logs")
	zipPath := filepath.Join(dir, "chunk_0001.zip")
	if err := os.WriteFile(zipPath, []byte("zipdata"), 0o644); err != nil {
		t.Fatal(err)
	}
	emptyJSON := filepath.Join(dir, "empty-errors.json")
	if err := os.WriteFile(emptyJSON, []byte("[]"), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(filepath.Join(dir, "media.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	_, _ = st.UpsertSeedBatch([]store.SeedItem{
		{RemoteID: "A1", URL: "https://cdn/myorg/A1.jpg", PoolRel: "myorg/A1.jpg", BlogID: 1, SiteSlug: "main", WPPostID: 1, DestRel: "myorg/A1.jpg"},
	})
	_, _ = st.DB().Exec(`UPDATE assets SET status='completed', file_size=100`)
	cands, _ := st.ListPackCandidates(1, 0, 10)
	_ = st.CommitChunk(store.ChunkRecord{
		ChunkName: "chunk_0001.zip", BlogID: 1, SiteSlug: "main", ChunkSeq: 1,
		FilePath: zipPath, FileCount: 1, TotalBytes: 100, ZipBytes: 200,
	}, []int64{cands[0].PlacementID})

	mr := &mockRunner{
		output: fmt.Sprintf("Status: COMPLETED ✓\nTotal files imported: 1\nFiles failed: 0\nFile errors exported to: %s\n", emptyJSON),
	}
	sum, err := Run(context.Background(), st, Options{
		VIPApp:            "my-app.production",
		LogsDir:           logsDir,
		DeleteAfterImport: true,
		Runner:            mr,
	})
	if err != nil {
		t.Fatalf("expected clean import to pass, got: %v", err)
	}
	if sum.ChunksImported != 1 || sum.FilesFailed != 0 || sum.ChunksDeleted != 1 {
		t.Fatalf("unexpected summary: %+v", sum)
	}
}

func TestImporterContinueOnErrorVsFailFast(t *testing.T) {
	dir := t.TempDir()
	logsDir := filepath.Join(dir, "logs")
	zip2 := filepath.Join(dir, "chunk_0002.zip")
	if err := os.WriteFile(zip2, []byte("zip2"), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(filepath.Join(dir, "media.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	_, _ = st.UpsertSeedBatch([]store.SeedItem{
		{RemoteID: "A1", URL: "https://cdn/myorg/A1.jpg", PoolRel: "myorg/A1.jpg", BlogID: 1, SiteSlug: "main", DestRel: "myorg/A1.jpg"},
		{RemoteID: "A2", URL: "https://cdn/myorg/A2.jpg", PoolRel: "myorg/A2.jpg", BlogID: 1, SiteSlug: "main", DestRel: "myorg/A2.jpg"},
	})
	_, _ = st.DB().Exec(`UPDATE assets SET status='completed', file_size=100`)
	cands, _ := st.ListPackCandidates(1, 0, 10)
	// Chunk 1 points to a missing zip; Chunk 2 is valid on disk.
	_ = st.CommitChunk(store.ChunkRecord{
		ChunkName: "chunk_0001.zip", BlogID: 1, SiteSlug: "main", ChunkSeq: 1,
		FilePath: filepath.Join(dir, "missing_0001.zip"), FileCount: 1, TotalBytes: 100, ZipBytes: 200,
	}, []int64{cands[0].PlacementID})
	_ = st.CommitChunk(store.ChunkRecord{
		ChunkName: "chunk_0002.zip", BlogID: 1, SiteSlug: "main", ChunkSeq: 2,
		FilePath: zip2, FileCount: 1, TotalBytes: 100, ZipBytes: 200,
	}, []int64{cands[1].PlacementID})

	// 1. Fail-fast (default): stops on chunk 1, does not attempt chunk 2.
	mr1 := &mockRunner{}
	sum1, err := Run(context.Background(), st, Options{
		VIPApp:  "my-app.production",
		LogsDir: logsDir,
		Runner:  mr1,
	})
	if err == nil {
		t.Fatalf("expected error on missing chunk 1")
	}
	if sum1.ChunksTargeted != 2 || sum1.ChunksFailed != 1 || sum1.ChunksImported != 0 || mr1.calls != 0 {
		t.Fatalf("fail-fast mismatch: sum=%+v calls=%d", sum1, mr1.calls)
	}

	// 2. ContinueOnError + RetryFailed: marks chunk 1 failed, still imports chunk 2, returns non-nil summary error.
	mr2 := &mockRunner{}
	sum2, err := Run(context.Background(), st, Options{
		VIPApp:          "my-app.production",
		LogsDir:         logsDir,
		RetryFailed:     true,
		ContinueOnError: true,
		Runner:          mr2,
	})
	if err == nil || !strings.Contains(err.Error(), "1 chunk(s) failed") {
		t.Fatalf("expected aggregated chunk failure error, got: %v", err)
	}
	if sum2.ChunksTargeted != 2 || sum2.ChunksFailed != 1 || sum2.ChunksImported != 1 || mr2.calls != 1 {
		t.Fatalf("continue-on-error mismatch: sum=%+v calls=%d", sum2, mr2.calls)
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestExecRunnerSendsSIGINTBeforeSIGKILL(t *testing.T) {
	// 1. Subprocess trapping SIGINT should receive SIGINT cleanly (not immediate SIGKILL).
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var out syncBuffer
	done := make(chan error, 1)
	go func() {
		r := ExecRunner{GracePeriod: 2 * time.Second}
		done <- r.Run(ctx, "sh", []string{"-c", `trap 'echo GRACEFUL_SIGINT; exit 130' INT; echo READY; while true; do sleep 0.05; done`}, &out)
	}()

	deadline := time.Now().Add(3 * time.Second)
	for !strings.Contains(out.String(), "READY") {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for child READY, output=%q", out.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()

	select {
	case err := <-done:
		if err == nil {
			t.Fatalf("expected non-zero exit after SIGINT")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ExecRunner did not exit after SIGINT")
	}
	if !strings.Contains(out.String(), "GRACEFUL_SIGINT") {
		t.Fatalf("expected child to trap SIGINT cleanly, got output=%q", out.String())
	}

	// 2. Subprocess ignoring SIGINT must still be killed after WaitDelay.
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()

	var out2 syncBuffer
	done2 := make(chan error, 1)
	go func() {
		r := ExecRunner{GracePeriod: 250 * time.Millisecond}
		done2 <- r.Run(ctx2, "sh", []string{"-c", `trap '' INT; echo READY2; while true; do sleep 0.05; done`}, &out2)
	}()

	deadline2 := time.Now().Add(3 * time.Second)
	for !strings.Contains(out2.String(), "READY2") {
		if time.Now().After(deadline2) {
			t.Fatalf("timed out waiting for child READY2, output=%q", out2.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	start := time.Now()
	cancel2()

	select {
	case err := <-done2:
		if err == nil {
			t.Fatalf("expected error after SIGKILL escalation")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ExecRunner hung when child ignored SIGINT")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("WaitDelay took too long: %s", time.Since(start))
	}
}

func TestImporterVIP408ExitZeroWithoutCompletedFails(t *testing.T) {
	cases := []struct {
		name   string
		output string
	}{
		{
			name:   "declined confirmation prompt",
			output: "Are you sure you want to import the contents of the URL? (y/N) false\n",
		},
		{
			name:   "graphql import already running",
			output: "\x1b[31mError:\x1b[39m Another media import is currently in progress.\n",
		},
		{
			name:   "aborted import exiting 0",
			output: "=============================================================\nStatus: Aborted ⚠️\nApp: my-app (PRODUCTION)\n=============================================================\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			logsDir := filepath.Join(dir, "logs")
			zipPath := filepath.Join(dir, "chunk_0001.zip")
			if err := os.WriteFile(zipPath, []byte("zipdata"), 0o644); err != nil {
				t.Fatal(err)
			}

			st, err := store.Open(filepath.Join(dir, "media.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()

			_, _ = st.UpsertSeedBatch([]store.SeedItem{
				{RemoteID: "A1", URL: "https://cdn/myorg/A1.jpg", PoolRel: "myorg/A1.jpg", BlogID: 1, SiteSlug: "main", DestRel: "myorg/A1.jpg"},
			})
			_, _ = st.DB().Exec(`UPDATE assets SET status='completed', file_size=100`)
			cands, _ := st.ListPackCandidates(1, 0, 10)
			_ = st.CommitChunk(store.ChunkRecord{
				ChunkName: "chunk_0001.zip", BlogID: 1, SiteSlug: "main", ChunkSeq: 1,
				FilePath: zipPath, FileCount: 1, TotalBytes: 100, ZipBytes: 200,
			}, []int64{cands[0].PlacementID})

			mr := &mockRunner{output: tc.output}
			sum, err := Run(context.Background(), st, Options{
				VIPApp:            "my-app.production",
				LogsDir:           logsDir,
				Force:             true,
				MaxRetries:        2,
				RetryDelay:        1 * time.Millisecond,
				DeleteAfterImport: true,
				Runner:            mr,
			})
			if err == nil {
				t.Fatalf("expected error for %s, got nil (sum=%+v)", tc.name, sum)
			}
			if sum.ChunksImported != 0 || sum.ChunksFailed != 1 || sum.ChunksDeleted != 0 {
				t.Fatalf("unexpected summary for %s: %+v", tc.name, sum)
			}
			if _, statErr := os.Stat(zipPath); statErr != nil {
				t.Fatalf("zip must NOT be deleted when VIP did not complete: %v", statErr)
			}
			// Verify --force was passed.
			foundForce := false
			for _, a := range mr.lastArgs {
				if a == "--force" {
					foundForce = true
				}
			}
			if !foundForce {
				t.Fatalf("expected --force in vip args, got %v", mr.lastArgs)
			}
		})
	}
}

func TestImporterVIP408AllErrorsHaveBeenExportedTo(t *testing.T) {
	dir := t.TempDir()
	logsDir := filepath.Join(dir, "logs")
	zipPath := filepath.Join(dir, "chunk_0001.zip")
	if err := os.WriteFile(zipPath, []byte("zipdata"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Exact VIP-CLI 4.0.8 JSON format from buildFileErrors().
	errJSONPath := filepath.Join(dir, "media-import-my-app-1735600000000.json")
	if err := os.WriteFile(errJSONPath, []byte(`[{"fileName":"uploads/myorg/BAD.jpg","errors":["File already exists"]}]`), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(filepath.Join(dir, "media.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	_, _ = st.UpsertSeedBatch([]store.SeedItem{
		{RemoteID: "OK1", URL: "https://cdn/myorg/OK1.jpg", PoolRel: "myorg/OK1.jpg", BlogID: 1, SiteSlug: "main", WPPostID: 10, DestRel: "myorg/OK1.jpg"},
		{RemoteID: "BAD", URL: "https://cdn/myorg/BAD.jpg", PoolRel: "myorg/BAD.jpg", BlogID: 1, SiteSlug: "main", WPPostID: 11, DestRel: "myorg/BAD.jpg"},
	})
	_, _ = st.DB().Exec(`UPDATE assets SET status='completed', file_size=500`)
	cands, _ := st.ListPackCandidates(1, 0, 10)
	_ = st.CommitChunk(store.ChunkRecord{
		ChunkName: "chunk_0001.zip", BlogID: 1, SiteSlug: "main", ChunkSeq: 1,
		FilePath: zipPath, FileCount: 2, TotalBytes: 1000, ZipBytes: 1100,
	}, []int64{cands[0].PlacementID, cands[1].PlacementID})

	// Exact VIP-CLI 4.0.8 ANSI-colored output with carriage returns.
	vipOut := fmt.Sprintf(
		"Upload progress: 100%%\r\nImported Files: 1/2 - 50%% \x1b[32m✓\x1b[39m\n"+
			"Status: COMPLETED \x1b[32m✓\x1b[39m : The imported files should be visible on your App\n"+
			"\x1b[33m⚠️  All errors have been exported to \x1b[1m%s\x1b[22m\x1b[39m\n",
		errJSONPath,
	)

	mr := &mockRunner{output: vipOut}
	sum, err := Run(context.Background(), st, Options{
		VIPApp:            "my-app.production",
		LogsDir:           logsDir,
		Force:             true,
		ExportErrorsJSON:  true,
		DeleteAfterImport: true,
		Runner:            mr,
	})
	if err != nil {
		t.Fatalf("expected partial import accounted cleanly, got: %v", err)
	}
	if sum.ChunksImported != 1 || sum.FilesFailed != 1 || sum.ChunksDeleted != 0 {
		t.Fatalf("unexpected summary: %+v", sum)
	}
	if _, err := os.Stat(zipPath); err != nil {
		t.Fatalf("expected zip preserved on partial file errors: %v", err)
	}
	skipped, err := st.ListSkippedPlacements([]int{1})
	if err != nil || len(skipped) != 1 || skipped[0].RemoteID != "BAD" || skipped[0].Reason != "SKIPPED:vip-import-error" {
		t.Fatalf("expected BAD marked SKIPPED:vip-import-error, got %+v err=%v", skipped, err)
	}
}
