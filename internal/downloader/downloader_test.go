package downloader

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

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
