package downloader

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jdeepd/arcxp-media/internal/lockfile"
	"github.com/jdeepd/arcxp-media/internal/store"
)

func TestDownloaderPoolRetryAndSkipExisting(t *testing.T) {
	var hitsOK atomic.Int32
	var hits429 atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/myorg/OK.jpg":
			hitsOK.Add(1)
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("ETag", `"abc123"`)
			_, _ = w.Write([]byte("fake-jpeg-bytes-12345"))
		case "/myorg/RATE.jpg":
			if hits429.Add(1) == 1 {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("recovered-after-429"))
		case "/myorg/MISSING.jpg":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	poolDir := filepath.Join(dir, "pool")
	st, err := store.Open(filepath.Join(dir, "media.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Seed shared OK.jpg on blogs 1 and 2, plus RATE.jpg and MISSING.jpg on blog 2.
	_, err = st.UpsertSeedBatch([]store.SeedItem{
		{RemoteID: "OK", URL: srv.URL + "/myorg/OK.jpg", PoolRel: "myorg/OK.jpg", BlogID: 1, SiteSlug: "root", DestRel: "myorg/OK.jpg"},
		{RemoteID: "OK", URL: srv.URL + "/myorg/OK.jpg", PoolRel: "myorg/OK.jpg", BlogID: 2, SiteSlug: "pilot", DestRel: "sites/2/myorg/OK.jpg"},
		{RemoteID: "RATE", URL: srv.URL + "/myorg/RATE.jpg", PoolRel: "myorg/RATE.jpg", BlogID: 2, SiteSlug: "pilot", DestRel: "sites/2/myorg/RATE.jpg"},
		{RemoteID: "MISSING", URL: srv.URL + "/myorg/MISSING.jpg", PoolRel: "myorg/MISSING.jpg", BlogID: 2, SiteSlug: "pilot", DestRel: "sites/2/myorg/MISSING.jpg"},
	})
	if err != nil {
		t.Fatal(err)
	}

	dl := New(st, Options{
		PoolDir:     poolDir,
		BlogIDs:     []int{2},
		Concurrency: 4,
		Timeout:     5 * time.Second,
		HTTPClient:  srv.Client(),
	})
	stats, err := dl.Run(context.Background())
	if err != nil {
		t.Fatalf("first download run: %v", err)
	}
	if stats.Completed != 1 || stats.Failed != 2 || stats.RateLimited != 1 {
		t.Fatalf("unexpected first run stats: %+v", stats)
	}
	if hitsOK.Load() != 1 {
		t.Fatalf("expected OK.jpg fetched once across shared sites, got %d", hitsOK.Load())
	}

	// Retry failed: RATE.jpg should now succeed, MISSING.jpg remains 404.
	dl2 := New(st, Options{
		PoolDir:     poolDir,
		BlogIDs:     []int{2},
		Concurrency: 4,
		RetryFailed: true,
		MaxAttempts: 5,
		Timeout:     5 * time.Second,
		HTTPClient:  srv.Client(),
	})
	stats2, err := dl2.Run(context.Background())
	if err != nil {
		t.Fatalf("retry run: %v", err)
	}
	if stats2.Completed != 1 || stats2.Failed != 1 {
		t.Fatalf("unexpected retry stats: %+v", stats2)
	}

	// Verify file exists cleanly in pool/.
	if info, err := os.Stat(filepath.Join(poolDir, "myorg", "RATE.jpg")); err != nil || info.Size() == 0 {
		t.Fatalf("expected RATE.jpg in pool, err=%v", err)
	}

	// Reset OK to pending and verify os.Stat fast-path skips HTTP completely.
	if _, err := st.DB().Exec(`UPDATE assets SET status='pending' WHERE remote_id='OK'`); err != nil {
		t.Fatal(err)
	}
	dl3 := New(st, Options{
		PoolDir:     poolDir,
		Concurrency: 2,
		HTTPClient:  srv.Client(),
	})
	stats3, err := dl3.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stats3.Existing != 1 || hitsOK.Load() != 1 {
		t.Fatalf("expected os.Stat fast-path without extra HTTP hit: stats=%+v hits=%d", stats3, hitsOK.Load())
	}
}

func TestDownloaderForceMultiBatchNoReclaimNoCorruption(t *testing.T) {
	const totalAssets = 24
	var mu sync.Mutex
	hits := make(map[string]int)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := filepath.Base(r.URL.Path)
		mu.Lock()
		hits[id]++
		mu.Unlock()

		// Every 5th asset fails with 404 during force run.
		if id == "A04.jpg" || id == "A09.jpg" || id == "A14.jpg" || id == "A19.jpg" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = fmt.Fprintf(w, "refreshed-bytes-for-%s", id)
	}))
	defer srv.Close()

	dir := t.TempDir()
	poolDir := filepath.Join(dir, "pool")
	st, err := store.Open(filepath.Join(dir, "media.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var items []store.SeedItem
	for i := 0; i < totalAssets; i++ {
		id := fmt.Sprintf("A%02d", i)
		items = append(items, store.SeedItem{
			RemoteID: id,
			URL:      srv.URL + "/myorg/" + id + ".jpg",
			PoolRel:  "myorg/" + id + ".jpg",
			BlogID:   1,
			SiteSlug: "main",
			DestRel:  "myorg/" + id + ".jpg",
		})
	}
	if _, err := st.UpsertSeedBatch(items); err != nil {
		t.Fatal(err)
	}

	// Pre-mark the first half as already completed with non-zero file_size.
	var preCompleted []store.DownloadResult
	for i := 0; i < totalAssets/2; i++ {
		preCompleted = append(preCompleted, store.DownloadResult{
			RemoteID:   fmt.Sprintf("A%02d", i),
			Status:     store.AssetCompleted,
			HTTPStatus: 200,
			FileSize:   999,
			IncAttempt: true,
		})
	}
	if err := st.ApplyDownloadResults(preCompleted); err != nil {
		t.Fatal(err)
	}

	// Small ClaimBatchSize and FlushBatchSize force early completions to flush while later batches are claimed.
	dl := New(st, Options{
		PoolDir:        poolDir,
		Concurrency:    4,
		Force:          true,
		ClaimBatchSize: 4,
		FlushBatchSize: 2,
		Timeout:        5 * time.Second,
		HTTPClient:     srv.Client(),
	})
	stats, err := dl.Run(context.Background())
	if err != nil {
		t.Fatalf("force run failed: %v", err)
	}

	const expectedFailed = 4
	const expectedCompleted = totalAssets - expectedFailed
	if stats.Completed != expectedCompleted || stats.Failed != expectedFailed {
		t.Fatalf("expected completed=%d failed=%d, got %+v", expectedCompleted, expectedFailed, stats)
	}

	// Every asset must be fetched exactly once (no re-claiming, no early exit).
	mu.Lock()
	defer mu.Unlock()
	for i := 0; i < totalAssets; i++ {
		id := fmt.Sprintf("A%02d", i)
		fname := id + ".jpg"
		if hits[fname] != 1 {
			t.Errorf("asset %s hit %d times, want 1", id, hits[fname])
		}

		var status string
		var fileSize int64
		if err := st.DB().QueryRow(`SELECT status, COALESCE(file_size, 0) FROM assets WHERE remote_id = ?`, id).Scan(&status, &fileSize); err != nil {
			t.Fatalf("query asset %s: %v", id, err)
		}
		if id == "A04" || id == "A09" || id == "A14" || id == "A19" {
			if status != store.AssetFailed {
				t.Errorf("failing asset %s has status %q, want %q", id, status, store.AssetFailed)
			}
		} else {
			wantSize := int64(len(fmt.Sprintf("refreshed-bytes-for-%s", fname)))
			if status != store.AssetCompleted || fileSize != wantSize {
				t.Errorf("asset %s: status=%q file_size=%d, want completed/%d", id, status, fileSize, wantSize)
			}
		}
	}
}

func TestDownloaderForceLimitAndCancelPreserveState(t *testing.T) {
	startedCh := make(chan struct{}, 10)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startedCh <- struct{}{}
		// Block until the client cancels the in-flight request so cancellation is deterministic.
		<-r.Context().Done()
	}))
	defer srv.Close()

	dir := t.TempDir()
	poolDir := filepath.Join(dir, "pool")
	st, err := store.Open(filepath.Join(dir, "media.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var items []store.SeedItem
	var pre []store.DownloadResult
	for i := 0; i < 6; i++ {
		id := fmt.Sprintf("B%02d", i)
		items = append(items, store.SeedItem{
			RemoteID: id, URL: srv.URL + "/myorg/" + id + ".jpg",
			PoolRel: "myorg/" + id + ".jpg", BlogID: 1, SiteSlug: "main", DestRel: "myorg/" + id + ".jpg",
		})
		pre = append(pre, store.DownloadResult{
			RemoteID: id, Status: store.AssetCompleted, HTTPStatus: 200, FileSize: 777, IncAttempt: true,
		})
	}
	if _, err := st.UpsertSeedBatch(items); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyDownloadResults(pre); err != nil {
		t.Fatal(err)
	}

	// Cancel right after first request starts; claimed-but-undownloaded completed rows must keep status=completed & file_size=777.
	ctx, cancel := context.WithCancel(context.Background())
	dl := New(st, Options{
		PoolDir:        poolDir,
		Concurrency:    1,
		Force:          true,
		Limit:          3,
		ClaimBatchSize: 3,
		FlushBatchSize: 1,
		Timeout:        5 * time.Second,
		HTTPClient:     srv.Client(),
	})

	doneCh := make(chan error, 1)
	go func() {
		_, err := dl.Run(ctx)
		doneCh <- err
	}()

	<-startedCh
	cancel()

	if err := <-doneCh; err == nil {
		t.Fatalf("expected context canceled error")
	}

	for i := 0; i < 6; i++ {
		id := fmt.Sprintf("B%02d", i)
		var status string
		var fileSize int64
		if err := st.DB().QueryRow(`SELECT status, COALESCE(file_size, 0) FROM assets WHERE remote_id = ?`, id).Scan(&status, &fileSize); err != nil {
			t.Fatal(err)
		}
		if status != store.AssetCompleted || fileSize != 777 {
			t.Errorf("asset %s after canceled force run: status=%q file_size=%d, want completed/777", id, status, fileSize)
		}
	}
}

func TestDownloaderRejectsPathTraversalPoolRel(t *testing.T) {
	var httpHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpHits.Add(1)
		_, _ = w.Write([]byte("evil-payload"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	poolDir := filepath.Join(dir, "pool")
	escapedTarget := filepath.Join(dir, "escaped.jpg")

	st, err := store.Open(filepath.Join(dir, "media.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Insert malicious pool_rel directly into SQLite (simulating tampered DB or legacy row).
	_, err = st.UpsertSeedBatch([]store.SeedItem{
		{RemoteID: "EVIL1", URL: srv.URL + "/a.jpg", PoolRel: "../escaped.jpg", BlogID: 1, SiteSlug: "main", DestRel: "myorg/a.jpg"},
		{RemoteID: "EVIL2", URL: srv.URL + "/b.jpg", PoolRel: "/etc/passwd", BlogID: 1, SiteSlug: "main", DestRel: "myorg/b.jpg"},
		{RemoteID: "EVIL3", URL: srv.URL + "/c.jpg", PoolRel: "myorg/../../escaped.jpg", BlogID: 1, SiteSlug: "main", DestRel: "myorg/c.jpg"},
	})
	if err != nil {
		t.Fatal(err)
	}

	dl := New(st, Options{
		PoolDir:     poolDir,
		Concurrency: 2,
		Timeout:     5 * time.Second,
		HTTPClient:  srv.Client(),
	})
	stats, err := dl.Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if stats.Failed != 3 || stats.Completed != 0 {
		t.Fatalf("expected 3 failed / 0 completed, got %+v", stats)
	}
	if httpHits.Load() != 0 {
		t.Fatalf("expected 0 HTTP requests for traversal paths, got %d", httpHits.Load())
	}
	if _, err := os.Stat(escapedTarget); !os.IsNotExist(err) {
		t.Fatalf("traversal wrote file outside poolDir: %s", escapedTarget)
	}
}

func TestDownloaderWriterErrorDoesNotDeadlock(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write([]byte("image-bytes-1234567890"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	poolDir := filepath.Join(dir, "pool")
	st, err := store.Open(filepath.Join(dir, "media.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Seed far more rows than resultsCh buffer (Concurrency*4 = 16) so a broken writer
	// would immediately deadlock workers and producer if resultsCh stopped draining.
	const total = 120
	items := make([]store.SeedItem, 0, total)
	for i := 0; i < total; i++ {
		id := fmt.Sprintf("W%03d", i)
		items = append(items, store.SeedItem{
			RemoteID: id,
			URL:      srv.URL + "/myorg/" + id + ".jpg",
			PoolRel:  "myorg/" + id + ".jpg",
			BlogID:   1,
			SiteSlug: "main",
			DestRel:  "myorg/" + id + ".jpg",
		})
	}
	if _, err := st.UpsertSeedBatch(items); err != nil {
		t.Fatal(err)
	}

	// Simulate SQLite write error (e.g. disk full) on ApplyDownloadResults.
	if _, err := st.DB().Exec(`
CREATE TRIGGER fail_completed_updates
BEFORE UPDATE OF status ON assets
WHEN NEW.status = 'completed'
BEGIN
    SELECT RAISE(ABORT, 'simulated disk full');
END;`); err != nil {
		t.Fatal(err)
	}

	dl := New(st, Options{
		PoolDir:        poolDir,
		Concurrency:    4,
		ClaimBatchSize: 60,
		FlushBatchSize: 2,
		Timeout:        5 * time.Second,
		HTTPClient:     srv.Client(),
	})

	done := make(chan error, 1)
	go func() {
		_, err := dl.Run(context.Background())
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "simulated disk full") {
			t.Fatalf("expected simulated disk full error, got: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("downloader deadlocked after SQLite ApplyDownloadResults error")
	}
}

func TestDownloaderSlowBodySucceedsButStalledBodyAndHeadersTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, _ := w.(http.Flusher)
		switch r.URL.Path {
		case "/myorg/SLOW_OK.jpg":
			// Streams 8 chunks x 45ms = ~360ms total (> 180ms Timeout), making steady progress.
			w.Header().Set("Content-Type", "image/jpeg")
			w.WriteHeader(http.StatusOK)
			for i := 0; i < 8; i++ {
				_, _ = w.Write([]byte("chunk-data-12345"))
				if flusher != nil {
					flusher.Flush()
				}
				select {
				case <-time.After(45 * time.Millisecond):
				case <-r.Context().Done():
					return
				}
			}
		case "/myorg/THROTTLED.jpg":
			// Sends 200KB immediately; --max-mbps throttles it over >180ms locally.
			w.Header().Set("Content-Type", "image/jpeg")
			buf := make([]byte, 200*1024)
			for i := range buf {
				buf[i] = 'A'
			}
			_, _ = w.Write(buf)
		case "/myorg/STALLED_BODY.jpg":
			// Sends headers + initial bytes, then stalls indefinitely.
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Content-Length", "10000")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("partial-start"))
			if flusher != nil {
				flusher.Flush()
			}
			<-r.Context().Done()
		case "/myorg/STALLED_HDR.jpg":
			// Never sends headers until request is canceled.
			<-r.Context().Done()
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	poolDir := filepath.Join(dir, "pool")
	st, err := store.Open(filepath.Join(dir, "media.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	_, err = st.UpsertSeedBatch([]store.SeedItem{
		{RemoteID: "SLOW_OK", URL: srv.URL + "/myorg/SLOW_OK.jpg", PoolRel: "myorg/SLOW_OK.jpg", BlogID: 1, SiteSlug: "main", DestRel: "myorg/SLOW_OK.jpg"},
		{RemoteID: "THROTTLED", URL: srv.URL + "/myorg/THROTTLED.jpg", PoolRel: "myorg/THROTTLED.jpg", BlogID: 1, SiteSlug: "main", DestRel: "myorg/THROTTLED.jpg"},
		{RemoteID: "STALLED_BODY", URL: srv.URL + "/myorg/STALLED_BODY.jpg", PoolRel: "myorg/STALLED_BODY.jpg", BlogID: 1, SiteSlug: "main", DestRel: "myorg/STALLED_BODY.jpg"},
		{RemoteID: "STALLED_HDR", URL: srv.URL + "/myorg/STALLED_HDR.jpg", PoolRel: "myorg/STALLED_HDR.jpg", BlogID: 1, SiteSlug: "main", DestRel: "myorg/STALLED_HDR.jpg"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Intentionally leave HTTPClient nil so Downloader builds its real production http.Client!
	// Timeout is 200ms while SLOW_OK takes ~360ms and THROTTLED (at 2 Mbps = 250KB/s, 64KB burst) takes >500ms.
	dl := New(st, Options{
		PoolDir:     poolDir,
		Concurrency: 4,
		MaxMbps:     2.0,
		Timeout:     200 * time.Millisecond,
	})
	stats, err := dl.Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if stats.Completed != 2 || stats.Failed != 2 {
		t.Fatalf("expected 2 completed and 2 failed, got %+v", stats)
	}

	// Verify DB statuses and error messages.
	wantStatus := map[string]string{
		"SLOW_OK":      store.AssetCompleted,
		"THROTTLED":    store.AssetCompleted,
		"STALLED_BODY": store.AssetFailed,
		"STALLED_HDR":  store.AssetFailed,
	}
	for id, want := range wantStatus {
		var status, errMsg string
		if err := st.DB().QueryRow(`SELECT status, COALESCE(error, '') FROM assets WHERE remote_id = ?`, id).Scan(&status, &errMsg); err != nil {
			t.Fatalf("query %s: %v", id, err)
		}
		if status != want {
			t.Errorf("asset %s: status=%q (err=%q), want %q", id, status, errMsg, want)
		}
	}

	// Verify stalled .part file was cleaned up.
	matches, _ := filepath.Glob(filepath.Join(poolDir, "myorg", "STALLED_BODY.jpg*.part"))
	if len(matches) > 0 {
		t.Fatalf("expected no leftover .part files, found: %v", matches)
	}
}

func TestDownloaderLockPreventsConcurrentRunAndStomping(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "media.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	_, _ = st.UpsertSeedBatch([]store.SeedItem{{
		RemoteID: "INPROG1", URL: "https://cdn/myorg/a.jpg",
		PoolRel: "myorg/a.jpg", BlogID: 1, SiteSlug: "main", DestRel: "myorg/a.jpg",
	}})
	_, _ = st.DB().Exec(`UPDATE assets SET status='in_progress' WHERE remote_id='INPROG1'`)

	held, err := lockfile.AcquireForDB(dbPath, "download")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()

	dl := New(st, Options{PoolDir: filepath.Join(dir, "pool"), Concurrency: 1})
	if _, err := dl.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("expected lock contention error, got %v", err)
	}

	// Verify the blocked run did NOT stomp the active run's in_progress row back to pending!
	var status string
	if err := st.DB().QueryRow(`SELECT status FROM assets WHERE remote_id='INPROG1'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != store.AssetInProgress {
		t.Fatalf("blocked download stomped in_progress row to %q", status)
	}
}

func TestDownloaderRateLimitDoesNotConsumeAttempts(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n <= 4 {
			if n%2 == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
			} else {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write([]byte("finally-succeeded"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	poolDir := filepath.Join(dir, "pool")
	st, err := store.Open(filepath.Join(dir, "media.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	_, _ = st.UpsertSeedBatch([]store.SeedItem{{
		RemoteID: "RL1", URL: srv.URL + "/myorg/RL1.jpg",
		PoolRel: "myorg/RL1.jpg", BlogID: 1, SiteSlug: "main", DestRel: "myorg/RL1.jpg",
	}})

	// MaxAttempts is only 2, yet 4 consecutive 429/503 responses must NOT strand RL1.
	for round := 1; round <= 4; round++ {
		dl := New(st, Options{
			PoolDir:     poolDir,
			Concurrency: 1,
			MaxAttempts: 2,
			RetryFailed: round > 1,
			Timeout:     5 * time.Second,
			HTTPClient:  srv.Client(),
		})
		stats, err := dl.Run(context.Background())
		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		if stats.RateLimited != 1 || stats.Failed != 1 {
			t.Fatalf("round %d: expected rate_limited=1 failed=1, got %+v", round, stats)
		}
		var attempts int
		if err := st.DB().QueryRow(`SELECT attempts FROM assets WHERE remote_id='RL1'`).Scan(&attempts); err != nil {
			t.Fatal(err)
		}
		if attempts != 0 {
			t.Fatalf("round %d: expected attempts=0 after 429/503, got %d", round, attempts)
		}
	}

	// 5th round succeeds despite MaxAttempts=2 because 429/503 never burned attempts.
	dlFinal := New(st, Options{
		PoolDir:     poolDir,
		Concurrency: 1,
		MaxAttempts: 2,
		RetryFailed: true,
		Timeout:     5 * time.Second,
		HTTPClient:  srv.Client(),
	})
	stats, err := dlFinal.Run(context.Background())
	if err != nil {
		t.Fatalf("final round: %v", err)
	}
	if stats.Completed != 1 || stats.Failed != 0 {
		t.Fatalf("expected RL1 to recover on 5th round, got %+v", stats)
	}
}

func TestDownloaderRejectsTruncatedContentLengthAndChunkedStreams(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/myorg/TRUNC_CL.jpg":
			// Advertise 100 bytes via Content-Length, send only 10 bytes, then abruptly close TCP.
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Errorf("server does not support hijacking")
				return
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Type: image/jpeg\r\nContent-Length: 100\r\n\r\n0123456789")
			_ = rw.Flush()
			_ = conn.Close()
		case "/myorg/TRUNC_CHUNKED.jpg":
			// Advertise chunked encoding, write a chunk, then abruptly close without 0\r\n\r\n terminator.
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Errorf("server does not support hijacking")
				return
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Type: image/jpeg\r\nTransfer-Encoding: chunked\r\n\r\n10\r\n0123456789abcdef\r\n")
			_ = rw.Flush()
			_ = conn.Close()
		case "/myorg/VALID_CHUNKED.jpg":
			// Properly terminated chunked stream (no Content-Length) must succeed.
			w.Header().Set("Content-Type", "image/jpeg")
			flusher, _ := w.(http.Flusher)
			_, _ = w.Write([]byte("chunk-one-"))
			if flusher != nil {
				flusher.Flush()
			}
			_, _ = w.Write([]byte("chunk-two"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	poolDir := filepath.Join(dir, "pool")
	st, err := store.Open(filepath.Join(dir, "media.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	_, _ = st.UpsertSeedBatch([]store.SeedItem{
		{RemoteID: "TRUNC_CL", URL: srv.URL + "/myorg/TRUNC_CL.jpg", PoolRel: "myorg/TRUNC_CL.jpg", BlogID: 1, SiteSlug: "main", DestRel: "myorg/TRUNC_CL.jpg"},
		{RemoteID: "TRUNC_CHUNKED", URL: srv.URL + "/myorg/TRUNC_CHUNKED.jpg", PoolRel: "myorg/TRUNC_CHUNKED.jpg", BlogID: 1, SiteSlug: "main", DestRel: "myorg/TRUNC_CHUNKED.jpg"},
		{RemoteID: "VALID_CHUNKED", URL: srv.URL + "/myorg/VALID_CHUNKED.jpg", PoolRel: "myorg/VALID_CHUNKED.jpg", BlogID: 1, SiteSlug: "main", DestRel: "myorg/VALID_CHUNKED.jpg"},
	})

	dl := New(st, Options{
		PoolDir:     poolDir,
		Concurrency: 3,
		Timeout:     5 * time.Second,
	})
	stats, err := dl.Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if stats.Completed != 1 || stats.Failed != 2 {
		t.Fatalf("expected 1 completed (VALID_CHUNKED) and 2 failed (truncated), got %+v", stats)
	}

	// Ensure truncated files were never promoted to pool/ and no .part files remain.
	for _, name := range []string{"TRUNC_CL.jpg", "TRUNC_CHUNKED.jpg"} {
		if _, err := os.Stat(filepath.Join(poolDir, "myorg", name)); !os.IsNotExist(err) {
			t.Errorf("truncated file %s should not exist in pool", name)
		}
	}
	if parts, _ := filepath.Glob(filepath.Join(poolDir, "myorg", "*.part")); len(parts) > 0 {
		t.Errorf("leftover .part files after truncation: %v", parts)
	}
	data, err := os.ReadFile(filepath.Join(poolDir, "myorg", "VALID_CHUNKED.jpg"))
	if err != nil || string(data) != "chunk-one-chunk-two" {
		t.Fatalf("VALID_CHUNKED.jpg content mismatch: %q err=%v", string(data), err)
	}
}

func TestDownloaderExtractsImageDimensionsAndExistingFastPath(t *testing.T) {
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, image.NewRGBA(image.Rect(0, 0, 320, 180))); err != nil {
		t.Fatal(err)
	}
	var jpgBuf bytes.Buffer
	if err := jpeg.Encode(&jpgBuf, image.NewRGBA(image.Rect(0, 0, 640, 480)), nil); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/myorg/IMG.png":
			// Deliberately send generic octet-stream to verify image/* fallback.
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(pngBuf.Bytes())
		case "/myorg/IMG.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(jpgBuf.Bytes())
		case "/myorg/RAW.bin":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte("not-an-image-payload"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	poolDir := filepath.Join(dir, "pool")
	// Pre-place an existing PNG in pool/ to verify the skip-existing fast-path also records width/height.
	existingPath := filepath.Join(poolDir, "myorg", "EXISTING.png")
	if err := os.MkdirAll(filepath.Dir(existingPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(existingPath, pngBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(filepath.Join(dir, "media.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	_, err = st.UpsertSeedBatch([]store.SeedItem{
		{RemoteID: "PNG1", URL: srv.URL + "/myorg/IMG.png", PoolRel: "myorg/IMG.png", BlogID: 1, SiteSlug: "main", DestRel: "myorg/IMG.png"},
		{RemoteID: "JPG1", URL: srv.URL + "/myorg/IMG.jpg", PoolRel: "myorg/IMG.jpg", BlogID: 1, SiteSlug: "main", DestRel: "myorg/IMG.jpg"},
		{RemoteID: "RAW1", URL: srv.URL + "/myorg/RAW.bin", PoolRel: "myorg/RAW.bin", BlogID: 1, SiteSlug: "main", DestRel: "myorg/RAW.bin"},
		{RemoteID: "EXIST1", URL: srv.URL + "/should-not-hit", PoolRel: "myorg/EXISTING.png", BlogID: 1, SiteSlug: "main", DestRel: "myorg/EXISTING.png"},
	})
	if err != nil {
		t.Fatal(err)
	}

	dl := New(st, Options{
		PoolDir:     poolDir,
		Concurrency: 4,
		Timeout:     5 * time.Second,
		HTTPClient:  srv.Client(),
	})
	stats, err := dl.Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if stats.Completed != 4 || stats.Existing != 1 || stats.Failed != 0 {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	check := func(id string, wantW, wantH int, wantMime string) {
		t.Helper()
		var w, h int
		var mime string
		err := st.DB().QueryRow(
			`SELECT COALESCE(width, 0), COALESCE(height, 0), COALESCE(mime_type, '') FROM assets WHERE remote_id = ?`, id,
		).Scan(&w, &h, &mime)
		if err != nil {
			t.Fatalf("query %s: %v", id, err)
		}
		if w != wantW || h != wantH || mime != wantMime {
			t.Errorf("%s: got (%dx%d, %q), want (%dx%d, %q)", id, w, h, mime, wantW, wantH, wantMime)
		}
	}

	check("PNG1", 320, 180, "image/png")
	check("JPG1", 640, 480, "image/jpeg")
	check("RAW1", 0, 0, "application/octet-stream")
	check("EXIST1", 320, 180, "image/png")
}
