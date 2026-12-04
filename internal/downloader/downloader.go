package downloader

import (
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"math/rand"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "golang.org/x/image/webp"
	"golang.org/x/time/rate"

	"github.com/jdeepd/arcxp-media/internal/config"
	"github.com/jdeepd/arcxp-media/internal/lockfile"
	"github.com/jdeepd/arcxp-media/internal/store"
)

// Options controls the HTTP/2 worker pool downloader.
type Options struct {
	PoolDir          string
	BlogIDs          []int
	SourceType       string
	Concurrency      int
	RPS              float64 // 0 = unlimited
	MaxMbps          float64 // 0 = unlimited (megabits/sec)
	MaxAttempts      int
	Timeout          time.Duration
	RetryFailed      bool
	Force            bool
	Limit            int // max assets to process in this run (0 = unlimited)
	ClaimBatchSize   int
	FlushBatchSize   int
	ProgressInterval time.Duration
	UserAgent        string
	ProgressFn       func(Stats)
	HTTPClient       *http.Client // optional override for tests
}

// Stats summarizes a download run.
type Stats struct {
	StartedAt    time.Time
	Completed    int64
	Existing     int64
	Failed       int64
	RateLimited  int64
	BytesWritten int64
	Elapsed      time.Duration
}

// Downloader runs a native Go HTTP/2 worker pool that populates pool/ and updates media.db.
type Downloader struct {
	st   *store.Store
	opts Options

	client       *http.Client
	rpsLimiter   *rate.Limiter
	byteLimiter  *rate.Limiter
	backoffUntil atomic.Int64 // unix nanos; all workers wait until this passes on 429/503

	completed    atomic.Int64
	existing     atomic.Int64
	failed       atomic.Int64
	rateLimited  atomic.Int64
	bytesWritten atomic.Int64
}

// New constructs a Downloader with sensible defaults.
func New(st *store.Store, opts Options) *Downloader {
	if opts.Concurrency <= 0 {
		opts.Concurrency = 64
	}
	if opts.MaxAttempts <= 0 {
		opts.MaxAttempts = 5
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 60 * time.Second
	}
	if opts.ClaimBatchSize <= 0 {
		opts.ClaimBatchSize = opts.Concurrency * 8
		if opts.ClaimBatchSize < 200 {
			opts.ClaimBatchSize = 200
		}
		if opts.ClaimBatchSize > 2000 {
			opts.ClaimBatchSize = 2000
		}
	}
	if opts.FlushBatchSize <= 0 {
		opts.FlushBatchSize = 250
	}
	if opts.ProgressInterval <= 0 {
		opts.ProgressInterval = 5 * time.Second
	}
	if opts.UserAgent == "" {
		opts.UserAgent = "arcxp-media/1.0"
	}

	client := opts.HTTPClient
	if client == nil {
		dialTimeout := 15 * time.Second
		if opts.Timeout < dialTimeout {
			dialTimeout = opts.Timeout
		}
		tr := &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   dialTimeout,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          opts.Concurrency * 2,
			MaxIdleConnsPerHost:   opts.Concurrency * 2,
			MaxConnsPerHost:       opts.Concurrency * 2,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   dialTimeout,
			ResponseHeaderTimeout: opts.Timeout,
			DisableCompression:    true, // keep raw image bytes & exact Content-Length
		}
		// Do NOT set client.Timeout here: it bounds the entire request+body duration and
		// kills large or bandwidth-throttled (--max-mbps) transfers that are making progress.
		// Stalled bodies are aborted per-read by idleTimeoutReader in downloadFile.
		client = &http.Client{
			Transport: tr,
		}
	}

	d := &Downloader{
		st:     st,
		opts:   opts,
		client: client,
	}
	if opts.RPS > 0 {
		burst := int(opts.RPS)
		if burst < 1 {
			burst = 1
		}
		d.rpsLimiter = rate.NewLimiter(rate.Limit(opts.RPS), burst)
	}
	if opts.MaxMbps > 0 {
		bytesPerSec := (opts.MaxMbps * 1_000_000) / 8.0
		burst := int(bytesPerSec)
		if burst < 64*1024 {
			burst = 64 * 1024
		}
		d.byteLimiter = rate.NewLimiter(rate.Limit(bytesPerSec), burst)
	}
	return d
}

// Run drains all matching assets until the queue is empty, limit is reached, or ctx is canceled.
func (d *Downloader) Run(ctx context.Context) (Stats, error) {
	started := time.Now()

	// Prevent concurrent download processes against the same media.db from
	// stomping in_progress rows or racing on pool files.
	lock, err := lockfile.AcquireForDB(d.st.Path(), "download")
	if err != nil {
		return Stats{}, err
	}
	defer lock.Release()

	if err := os.MkdirAll(d.opts.PoolDir, 0o755); err != nil {
		return Stats{}, fmt.Errorf("create pool dir %q: %w", d.opts.PoolDir, err)
	}

	// Recover any rows left in_progress from an earlier interrupted run.
	if _, err := d.st.RequeueInProgress(); err != nil {
		return Stats{}, err
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	jobsCh := make(chan store.DownloadJob, d.opts.Concurrency*4)
	resultsCh := make(chan store.DownloadResult, d.opts.Concurrency*4)

	// Start periodic progress reporter.
	progDone := make(chan struct{})
	if d.opts.ProgressFn != nil {
		go func() {
			defer close(progDone)
			t := time.NewTicker(d.opts.ProgressInterval)
			defer t.Stop()
			for {
				select {
				case <-t.C:
					d.opts.ProgressFn(d.snapshot(started))
				case <-runCtx.Done():
					return
				}
			}
		}()
	} else {
		close(progDone)
	}

	// Dedicated SQLite batch writer goroutine. On write failure it cancels runCtx
	// and keeps draining resultsCh until closed so workers/producer never deadlock.
	var writerErr error
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		writerErr = d.runResultWriter(resultsCh, cancelRun)
	}()

	// Worker pool.
	var wg sync.WaitGroup
	for i := 0; i < d.opts.Concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range jobsCh {
				res := d.processOne(runCtx, job)
				resultsCh <- res
			}
		}()
	}

	// Producer loop: claim batches from SQLite in forward (created_at, remote_id) order
	// until empty, limit is reached, or canceled.
	var producerErr error
	var totalClaimed int
	var cursor store.ClaimCursor

	for {
		if runCtx.Err() != nil {
			break
		}
		claimLimit := d.opts.ClaimBatchSize
		if d.opts.Limit > 0 {
			rem := d.opts.Limit - totalClaimed
			if rem <= 0 {
				break
			}
			if claimLimit > rem {
				claimLimit = rem
			}
		}

		batch, err := d.st.ClaimDownloadBatch(
			d.opts.BlogIDs,
			d.opts.SourceType,
			d.opts.MaxAttempts,
			d.opts.RetryFailed,
			d.opts.Force,
			cursor,
			claimLimit,
		)
		if err != nil {
			producerErr = err
			cancelRun()
			break
		}
		if len(batch) == 0 {
			break
		}

		last := batch[len(batch)-1]
		cursor = store.ClaimCursor{
			CreatedAt: last.CreatedAt,
			RemoteID:  last.RemoteID,
		}

		for _, job := range batch {
			if runCtx.Err() != nil {
				resultsCh <- restoreJobResult(job)
				continue
			}
			select {
			case jobsCh <- job:
				totalClaimed++
			case <-runCtx.Done():
				// Restore jobs we claimed but never dispatched without clobbering metadata.
				resultsCh <- restoreJobResult(job)
			}
		}
	}

	close(jobsCh)
	wg.Wait()
	close(resultsCh)
	<-writerDone
	cancelRun()
	<-progDone

	// Ensure no rows stay stuck in_progress if we exited due to caller cancellation.
	if ctx.Err() != nil && writerErr == nil {
		_, _ = d.st.RequeueInProgress()
	}

	stats := d.snapshot(started)
	if d.opts.ProgressFn != nil {
		d.opts.ProgressFn(stats)
	}

	if writerErr != nil {
		return stats, writerErr
	}
	if producerErr != nil {
		return stats, producerErr
	}
	return stats, ctx.Err()
}

func restoreJobResult(job store.DownloadJob) store.DownloadResult {
	status := job.PrevStatus
	if status == "" || status == store.AssetInProgress {
		status = store.AssetPending
	}
	return store.DownloadResult{
		RemoteID:      job.RemoteID,
		Status:        status,
		RestoreStatus: true,
	}
}

func (d *Downloader) snapshot(started time.Time) Stats {
	return Stats{
		StartedAt:    started,
		Completed:    d.completed.Load(),
		Existing:     d.existing.Load(),
		Failed:       d.failed.Load(),
		RateLimited:  d.rateLimited.Load(),
		BytesWritten: d.bytesWritten.Load(),
		Elapsed:      time.Since(started),
	}
}

func (d *Downloader) runResultWriter(resultsCh <-chan store.DownloadResult, cancelRun context.CancelFunc) error {
	buf := make([]store.DownloadResult, 0, d.opts.FlushBatchSize)
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	var firstErr error
	flush := func() bool {
		if len(buf) == 0 {
			return true
		}
		if err := d.st.ApplyDownloadResults(buf); err != nil {
			firstErr = err
			buf = buf[:0]
			cancelRun()
			return false
		}
		buf = buf[:0]
		return true
	}

	drain := func() error {
		for range resultsCh {
		}
		return firstErr
	}

	for {
		select {
		case res, ok := <-resultsCh:
			if !ok {
				flush()
				return firstErr
			}
			buf = append(buf, res)
			if len(buf) >= d.opts.FlushBatchSize {
				if !flush() {
					return drain()
				}
			}
		case <-ticker.C:
			if !flush() {
				return drain()
			}
		}
	}
}

func (d *Downloader) processOne(ctx context.Context, job store.DownloadJob) store.DownloadResult {
	destPath, err := config.SafeJoin(d.opts.PoolDir, job.PoolRel)
	if err != nil {
		d.failed.Add(1)
		return store.DownloadResult{
			RemoteID:   job.RemoteID,
			Status:     store.AssetFailed,
			ErrMsg:     fmt.Sprintf("unsafe pool_rel %q: %v", job.PoolRel, err),
			IncAttempt: true,
		}
	}

	// Fast-path: if file already exists with size > 0 on disk and not --force, mark completed.
	if !d.opts.Force {
		if info, err := os.Stat(destPath); err == nil && !info.IsDir() && info.Size() > 0 {
			w, h, format := probeImageDimensions(destPath)
			mimeType := ""
			if format != "" {
				mimeType = "image/" + format
			}
			d.existing.Add(1)
			d.completed.Add(1)
			return store.DownloadResult{
				RemoteID: job.RemoteID,
				Status:   store.AssetCompleted,
				FileSize: info.Size(),
				Width:    w,
				Height:   h,
				MimeType: mimeType,
			}
		}
	}

	if ctx.Err() != nil {
		return restoreJobResult(job)
	}

	// Wait for any global adaptive backoff triggered by 429/503.
	if err := d.waitBackoff(ctx); err != nil {
		return restoreJobResult(job)
	}
	if d.rpsLimiter != nil {
		if err := d.rpsLimiter.Wait(ctx); err != nil {
			return restoreJobResult(job)
		}
	}

	size, statusCode, mimeType, etag, width, height, err := d.downloadFile(ctx, job.URL, destPath, job.Attempts)
	if err != nil {
		if errors.Is(err, context.Canceled) || ctx.Err() != nil {
			return restoreJobResult(job)
		}
		d.failed.Add(1)
		// Rate-limited (429/503) responses are CDN throttling, not asset failures:
		// do not consume retry attempts so valid assets are never stranded.
		incAttempt := statusCode != http.StatusTooManyRequests && statusCode != http.StatusServiceUnavailable
		return store.DownloadResult{
			RemoteID:   job.RemoteID,
			Status:     store.AssetFailed,
			HTTPStatus: statusCode,
			ErrMsg:     err.Error(),
			IncAttempt: incAttempt,
		}
	}

	d.completed.Add(1)
	d.bytesWritten.Add(size)
	return store.DownloadResult{
		RemoteID:   job.RemoteID,
		Status:     store.AssetCompleted,
		HTTPStatus: statusCode,
		FileSize:   size,
		Width:      width,
		Height:     height,
		MimeType:   mimeType,
		ETag:       etag,
		IncAttempt: true,
	}
}

func (d *Downloader) downloadFile(ctx context.Context, rawURL, destPath string, prevAttempts int) (int64, int, string, string, int, int, error) {
	reqCtx, reqCancel := context.WithCancel(ctx)
	defer reqCancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, 0, "", "", 0, 0, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("User-Agent", d.opts.UserAgent)

	// Guard response-header wait even when a custom HTTPClient (without ResponseHeaderTimeout) is injected.
	var hdrTimedOut atomic.Bool
	var hdrTimer *time.Timer
	if d.opts.Timeout > 0 {
		hdrTimer = time.AfterFunc(d.opts.Timeout, func() {
			hdrTimedOut.Store(true)
			reqCancel()
		})
	}
	resp, err := d.client.Do(req)
	if hdrTimer != nil {
		hdrTimer.Stop()
	}
	if err != nil {
		if hdrTimedOut.Load() && ctx.Err() == nil {
			return 0, 0, "", "", 0, 0, fmt.Errorf("http get: response headers timed out after %s", d.opts.Timeout)
		}
		return 0, 0, "", "", 0, 0, fmt.Errorf("http get: %w", err)
	}
	defer resp.Body.Close()
	if hdrTimedOut.Load() && ctx.Err() == nil {
		return 0, 0, "", "", 0, 0, fmt.Errorf("http get: response headers timed out after %s", d.opts.Timeout)
	}

	var errBodyReader io.Reader = resp.Body
	if d.opts.Timeout > 0 {
		errBodyReader = &idleTimeoutReader{
			parentCtx: ctx,
			r:         resp.Body,
			timeout:   d.opts.Timeout,
			cancel:    reqCancel,
		}
	}

	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
		d.rateLimited.Add(1)
		wait := parseRetryAfter(resp.Header.Get("Retry-After"), prevAttempts)
		d.extendBackoff(wait)
		_, _ = io.Copy(io.Discard, io.LimitReader(errBodyReader, 4096))
		return 0, resp.StatusCode, "", "", 0, 0, fmt.Errorf("HTTP %d (backoff %s)", resp.StatusCode, wait.Round(time.Millisecond))
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(errBodyReader, 4096))
		return 0, resp.StatusCode, "", "", 0, 0, fmt.Errorf("HTTP %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}

	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return 0, resp.StatusCode, "", "", 0, 0, fmt.Errorf("mkdir %q: %w", filepath.Dir(destPath), err)
	}

	f, err := os.CreateTemp(filepath.Dir(destPath), filepath.Base(destPath)+".*.part")
	if err != nil {
		return 0, resp.StatusCode, "", "", 0, 0, fmt.Errorf("create temp file for %q: %w", destPath, err)
	}
	partPath := f.Name()

	var reader io.Reader = resp.Body
	if d.opts.Timeout > 0 {
		reader = &idleTimeoutReader{
			parentCtx: ctx,
			r:         reader,
			timeout:   d.opts.Timeout,
			cancel:    reqCancel,
		}
	}
	if d.byteLimiter != nil {
		reader = &throttledReader{ctx: ctx, r: reader, lim: d.byteLimiter}
	}

	n, copyErr := io.Copy(f, reader)
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(partPath)
		return 0, resp.StatusCode, "", "", 0, 0, fmt.Errorf("read body: %w", copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(partPath)
		return 0, resp.StatusCode, "", "", 0, 0, fmt.Errorf("close temp file: %w", closeErr)
	}
	if resp.ContentLength >= 0 && n != resp.ContentLength {
		_ = os.Remove(partPath)
		return 0, resp.StatusCode, "", "", 0, 0, fmt.Errorf("truncated download: got %d bytes, expected %d", n, resp.ContentLength)
	}
	if n == 0 {
		_ = os.Remove(partPath)
		return 0, resp.StatusCode, "", "", 0, 0, fmt.Errorf("empty response body (0 bytes)")
	}

	_ = os.Chmod(partPath, 0o644)
	if err := os.Rename(partPath, destPath); err != nil {
		_ = os.Remove(partPath)
		return 0, resp.StatusCode, "", "", 0, 0, fmt.Errorf("rename temp file: %w", err)
	}

	width, height, format := probeImageDimensions(destPath)
	mimeType := strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0])
	if format != "" && !strings.HasPrefix(strings.ToLower(mimeType), "image/") {
		mimeType = "image/" + format
	}
	etag := strings.Trim(resp.Header.Get("ETag"), `"`)
	return n, resp.StatusCode, mimeType, etag, width, height, nil
}

// probeImageDimensions reads image pixel dimensions from the file header without
// decoding full pixel data. Supports JPEG, PNG, GIF, and WebP. Returns (0, 0, "")
// for non-images or unsupported formats without failing the download.
func probeImageDimensions(filePath string) (width, height int, format string) {
	f, err := os.Open(filePath)
	if err != nil {
		return 0, 0, ""
	}
	defer f.Close()
	cfg, fmtName, err := image.DecodeConfig(f)
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return 0, 0, ""
	}
	return cfg.Width, cfg.Height, fmtName
}

func (d *Downloader) extendBackoff(wait time.Duration) {
	if wait <= 0 {
		return
	}
	target := time.Now().Add(wait).UnixNano()
	for {
		cur := d.backoffUntil.Load()
		if cur >= target {
			return
		}
		if d.backoffUntil.CompareAndSwap(cur, target) {
			return
		}
	}
}

func (d *Downloader) waitBackoff(ctx context.Context) error {
	until := d.backoffUntil.Load()
	if until == 0 {
		return nil
	}
	wait := time.Until(time.Unix(0, until))
	if wait <= 0 {
		return nil
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func parseRetryAfter(hdr string, prevAttempts int) time.Duration {
	hdr = strings.TrimSpace(hdr)
	if hdr != "" {
		if secs, err := strconv.Atoi(hdr); err == nil && secs > 0 {
			d := time.Duration(secs) * time.Second
			if d > 120*time.Second {
				d = 120 * time.Second
			}
			return d
		}
		if t, err := http.ParseTime(hdr); err == nil {
			if d := time.Until(t); d > 0 {
				if d > 120*time.Second {
					d = 120 * time.Second
				}
				return d
			}
		}
	}
	// Exponential backoff: 2s, 4s, 8s, 16s, 32s capped at 60s + jitter.
	shift := prevAttempts
	if shift < 0 {
		shift = 0
	}
	if shift > 5 {
		shift = 5
	}
	base := time.Duration(2<<shift) * time.Second
	if base > 60*time.Second {
		base = 60 * time.Second
	}
	jitter := time.Duration(rand.Int63n(int64(500 * time.Millisecond)))
	return base + jitter
}

type idleTimeoutReader struct {
	parentCtx context.Context
	r         io.Reader
	timeout   time.Duration
	cancel    context.CancelFunc
	stalled   atomic.Bool
}

func (ir *idleTimeoutReader) Read(p []byte) (int, error) {
	timer := time.AfterFunc(ir.timeout, func() {
		ir.stalled.Store(true)
		ir.cancel()
	})
	n, err := ir.r.Read(p)
	timer.Stop()
	if err != nil && ir.stalled.Load() && ir.parentCtx.Err() == nil {
		return n, fmt.Errorf("body read stalled after %s", ir.timeout)
	}
	return n, err
}

type throttledReader struct {
	ctx context.Context
	r   io.Reader
	lim *rate.Limiter
}

func (tr *throttledReader) Read(p []byte) (int, error) {
	// Cap single read to limiter burst so WaitN never fails with "exceeds burst".
	maxChunk := tr.lim.Burst()
	if len(p) > maxChunk {
		p = p[:maxChunk]
	}
	n, err := tr.r.Read(p)
	if n > 0 {
		if waitErr := tr.lim.WaitN(tr.ctx, n); waitErr != nil {
			return n, waitErr
		}
	}
	return n, err
}
