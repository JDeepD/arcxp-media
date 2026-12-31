package uploader

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jdeepd/arcxp-media/internal/config"
	"github.com/jdeepd/arcxp-media/internal/packer"
	"github.com/jdeepd/arcxp-media/internal/store"
)

type uploadMockRunner struct {
	calls        int
	zipsDir      string
	maxZipsOnDisk int
	lastArgs     []string
	output       string
	failOnCall   int
}

func (m *uploadMockRunner) Run(ctx context.Context, bin string, args []string, logWriter io.Writer) error {
	m.calls++
	m.lastArgs = append([]string(nil), args...)
	if m.zipsDir != "" {
		entries, _ := os.ReadDir(m.zipsDir)
		zips := 0
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".zip") {
				zips++
			}
		}
		if zips > m.maxZipsOnDisk {
			m.maxZipsOnDisk = zips
		}
	}
	if m.failOnCall > 0 && m.calls == m.failOnCall {
		_, _ = logWriter.Write([]byte("Error: Another media import is currently in progress.\n"))
		return nil
	}
	if m.output != "" {
		_, _ = logWriter.Write([]byte(m.output))
	} else {
		_, _ = logWriter.Write([]byte("Status: COMPLETED ✓ : The imported files should be visible on your App\n"))
	}
	return nil
}

func seedPoolAssets(t *testing.T, dir string, count int, bodySize int) (*store.Store, string) {
	t.Helper()
	poolDir := filepath.Join(dir, "pool")
	st, err := store.Open(filepath.Join(dir, "media.db"))
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("A"), bodySize)
	var items []store.SeedItem
	for i := 1; i <= count; i++ {
		id := fmt.Sprintf("IMG%03d", i)
		rel := fmt.Sprintf("myorg/%s.jpg", id)
		full := filepath.Join(poolDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, payload, 0o644); err != nil {
			t.Fatal(err)
		}
		items = append(items, store.SeedItem{
			RemoteID: id,
			URL:      "https://cdn/" + rel,
			PoolRel:  rel,
		})
	}
	if _, err := st.UpsertSeedBatch(items); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`UPDATE assets SET status='completed', file_size=?`, bodySize); err != nil {
		t.Fatal(err)
	}
	return st, poolDir
}

func TestUploadRollingByMaxFilesBoundedDisk(t *testing.T) {
	dir := t.TempDir()
	st, poolDir := seedPoolAssets(t, dir, 5, 1024)
	defer st.Close()

	zipsDir := filepath.Join(dir, "output_zips")
	logsDir := filepath.Join(dir, "logs")
	mr := &uploadMockRunner{zipsDir: zipsDir}

	sum, err := Run(context.Background(), st, Options{
		PoolDir:          poolDir,
		ZipsDir:          zipsDir,
		LogsDir:          logsDir,
		Sites:            config.DefaultSingleSite,
		FromPool:         true,
		ChunkSizeMB:      0, // bounded strictly by --max-files
		MaxFilesPerChunk: 2,
		VIPApp:           "my-app.production",
		Force:            true,
		Runner:           mr,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if sum.ChunksPacked != 3 || sum.ChunksImported != 3 || sum.ChunksDeleted != 3 || sum.FilesPacked != 5 {
		t.Fatalf("unexpected summary: %+v", sum)
	}
	if mr.maxZipsOnDisk != 1 {
		t.Fatalf("expected at most 1 zip on disk at a time, saw %d", mr.maxZipsOnDisk)
	}

	// Zero zips remaining after completion.
	entries, _ := os.ReadDir(zipsDir)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".zip") {
			t.Fatalf("expected zip deleted, found %s", e.Name())
		}
	}

	// All 5 placements created and linked to deleted chunks.
	var plCount int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM placements WHERE zip_chunk IS NOT NULL AND zip_chunk NOT LIKE 'SKIPPED:%'`).Scan(&plCount); err != nil {
		t.Fatal(err)
	}
	if plCount != 5 {
		t.Fatalf("expected 5 packed placements, got %d", plCount)
	}
}

func TestUploadRollingBySizeMB(t *testing.T) {
	dir := t.TempDir()
	// Each file is 600 KB -> with --size-mb 1 (1024 KB), each zip fits 1 file (3 zips total).
	st, poolDir := seedPoolAssets(t, dir, 3, 600*1024)
	defer st.Close()

	zipsDir := filepath.Join(dir, "output_zips")
	logsDir := filepath.Join(dir, "logs")
	mr := &uploadMockRunner{zipsDir: zipsDir}

	sum, err := Run(context.Background(), st, Options{
		PoolDir:     poolDir,
		ZipsDir:     zipsDir,
		LogsDir:     logsDir,
		Sites:       config.DefaultSingleSite,
		FromPool:    true,
		ChunkSizeMB: 1,
		VIPApp:      "my-app.production",
		Force:       true,
		Runner:      mr,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if sum.ChunksPacked != 3 || sum.ChunksImported != 3 || sum.ChunksDeleted != 3 || sum.FilesPacked != 3 {
		t.Fatalf("unexpected summary: %+v", sum)
	}
	if mr.maxZipsOnDisk != 1 {
		t.Fatalf("expected max 1 zip on disk, saw %d", mr.maxZipsOnDisk)
	}
}

func TestUploadMaxChunksIncrementalAndDryRun(t *testing.T) {
	dir := t.TempDir()
	st, poolDir := seedPoolAssets(t, dir, 5, 512)
	defer st.Close()

	zipsDir := filepath.Join(dir, "output_zips")
	logsDir := filepath.Join(dir, "logs")

	// Dry-run must leave 0 placements, 0 chunks, 0 zips.
	drySum, err := Run(context.Background(), st, Options{
		PoolDir:          poolDir,
		ZipsDir:          zipsDir,
		LogsDir:          logsDir,
		Sites:            config.DefaultSingleSite,
		FromPool:         true,
		ChunkSizeMB:      0,
		MaxFilesPerChunk: 2,
		MaxChunks:        2,
		VIPApp:           "my-app.production",
		Force:            true,
		DryRun:           true,
	})
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if drySum.ChunksPacked != 2 || drySum.FilesPacked != 4 {
		t.Fatalf("unexpected dry-run summary: %+v", drySum)
	}
	var plCount int
	_ = st.DB().QueryRow(`SELECT COUNT(*) FROM placements`).Scan(&plCount)
	if plCount != 0 {
		t.Fatalf("dry-run must not write placements, got %d", plCount)
	}

	// Smoke-test run: 1 chunk of 2 files.
	mr1 := &uploadMockRunner{zipsDir: zipsDir}
	sum1, err := Run(context.Background(), st, Options{
		PoolDir:          poolDir,
		ZipsDir:          zipsDir,
		LogsDir:          logsDir,
		Sites:            config.DefaultSingleSite,
		FromPool:         true,
		ChunkSizeMB:      0,
		MaxFilesPerChunk: 2,
		MaxChunks:        1,
		VIPApp:           "my-app.production",
		Force:            true,
		Runner:           mr1,
	})
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if sum1.ChunksPacked != 1 || sum1.ChunksImported != 1 || sum1.FilesPacked != 2 {
		t.Fatalf("run 1 summary mismatch: %+v", sum1)
	}
	// Exactly 2 placements inserted (no overshoot).
	_ = st.DB().QueryRow(`SELECT COUNT(*) FROM placements`).Scan(&plCount)
	if plCount != 2 {
		t.Fatalf("expected exactly 2 placements after 1st chunk, got %d", plCount)
	}

	// Follow-up run finishes remaining 3 files in 2 chunks (2 + 1).
	mr2 := &uploadMockRunner{zipsDir: zipsDir}
	sum2, err := Run(context.Background(), st, Options{
		PoolDir:          poolDir,
		ZipsDir:          zipsDir,
		LogsDir:          logsDir,
		Sites:            config.DefaultSingleSite,
		FromPool:         true,
		ChunkSizeMB:      0,
		MaxFilesPerChunk: 2,
		VIPApp:           "my-app.production",
		Force:            true,
		Runner:           mr2,
	})
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if sum2.ChunksPacked != 2 || sum2.ChunksImported != 2 || sum2.FilesPacked != 3 {
		t.Fatalf("run 2 summary mismatch: %+v", sum2)
	}
}

func TestUploadResumesExistingPackedChunk(t *testing.T) {
	dir := t.TempDir()
	st, poolDir := seedPoolAssets(t, dir, 3, 256)
	defer st.Close()

	zipsDir := filepath.Join(dir, "output_zips")
	logsDir := filepath.Join(dir, "logs")

	// Pre-pack 1 chunk of 1 file.
	pSum, err := packer.Pack(context.Background(), st, packer.Options{
		PoolDir:          poolDir,
		ZipsDir:          zipsDir,
		Sites:            config.DefaultSingleSite,
		ChunkSizeMB:      0,
		MaxFilesPerChunk: 1,
		MaxChunks:        1,
		FromPool:         true,
		Validator:        packer.NewValidator(2048, packer.DefaultAllowExt, "", false),
	})
	if err != nil || pSum.ChunksPacked != 1 {
		t.Fatalf("pre-pack failed: %+v err=%v", pSum, err)
	}

	// upload --max-chunks 1 should resume the existing packed chunk without packing a new one.
	mr := &uploadMockRunner{zipsDir: zipsDir}
	sum, err := Run(context.Background(), st, Options{
		PoolDir:          poolDir,
		ZipsDir:          zipsDir,
		LogsDir:          logsDir,
		Sites:            config.DefaultSingleSite,
		FromPool:         true,
		ChunkSizeMB:      0,
		MaxFilesPerChunk: 1,
		MaxChunks:        1,
		VIPApp:           "my-app.production",
		Force:            true,
		KeepZips:         true,
		Runner:           mr,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if sum.ChunksResumed != 1 || sum.ChunksPacked != 0 || sum.ChunksImported != 1 || sum.ChunksDeleted != 0 {
		t.Fatalf("unexpected resume summary: %+v", sum)
	}
	// Zip preserved when KeepZips=true.
	if _, err := os.Stat(filepath.Join(zipsDir, "chunk_0001.zip")); err != nil {
		t.Fatalf("expected zip preserved with KeepZips: %v", err)
	}
}

func TestUploadHTTPVerificationPassAndFail(t *testing.T) {
	// 1. All HEAD requests return 200 OK -> passes and deletes zip.
	t.Run("pass", func(t *testing.T) {
		dir := t.TempDir()
		st, poolDir := seedPoolAssets(t, dir, 3, 256)
		defer st.Close()

		var heads int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodHead {
				t.Errorf("expected HEAD, got %s", r.Method)
			}
			heads++
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		zipsDir := filepath.Join(dir, "output_zips")
		sum, err := Run(context.Background(), st, Options{
			PoolDir:          poolDir,
			ZipsDir:          zipsDir,
			LogsDir:          filepath.Join(dir, "logs"),
			Sites:            config.DefaultSingleSite,
			FromPool:         true,
			ChunkSizeMB:      0,
			MaxFilesPerChunk: 3,
			VIPApp:           "my-app.production",
			Force:            true,
			VerifyURLBase:    srv.URL + "/wp-content/uploads",
			VerifySample:     2,
			VerifyTimeout:    5 * time.Second,
			Runner:           &uploadMockRunner{},
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if sum.VerifyChecked != 2 || sum.VerifyOK != 2 || sum.VerifyFailed != 0 || sum.ChunksDeleted != 1 || heads != 2 {
			t.Fatalf("unexpected verify pass summary: %+v heads=%d", sum, heads)
		}
	})

	// 2. Missing file on VIP (HTTP 404) -> fails and preserves zip on disk.
	t.Run("fail preserves zip", func(t *testing.T) {
		dir := t.TempDir()
		st, poolDir := seedPoolAssets(t, dir, 2, 256)
		defer st.Close()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "IMG002.jpg") {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		zipsDir := filepath.Join(dir, "output_zips")
		sum, err := Run(context.Background(), st, Options{
			PoolDir:          poolDir,
			ZipsDir:          zipsDir,
			LogsDir:          filepath.Join(dir, "logs"),
			Sites:            config.DefaultSingleSite,
			FromPool:         true,
			ChunkSizeMB:      0,
			MaxFilesPerChunk: 2,
			VIPApp:           "my-app.production",
			Force:            true,
			VerifyURLBase:    srv.URL + "/wp-content/uploads",
			VerifySample:     2,
			VerifyTimeout:    5 * time.Second,
			Runner:           &uploadMockRunner{},
		})
		if err == nil || !strings.Contains(err.Error(), "HTTP verification failed") {
			t.Fatalf("expected HTTP verification failure, got err=%v sum=%+v", err, sum)
		}
		if sum.VerifyFailed != 1 || sum.ChunksDeleted != 0 {
			t.Fatalf("unexpected verify fail summary: %+v", sum)
		}
		if _, statErr := os.Stat(filepath.Join(zipsDir, "chunk_0001.zip")); statErr != nil {
			t.Fatalf("zip must be preserved when HTTP verification fails: %v", statErr)
		}
	})
}
