package uploader

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jdeepd/arcxp-media/internal/config"
	"github.com/jdeepd/arcxp-media/internal/importer"
	"github.com/jdeepd/arcxp-media/internal/lockfile"
	"github.com/jdeepd/arcxp-media/internal/packer"
	"github.com/jdeepd/arcxp-media/internal/store"
)

// Options controls rolling pack -> VIP upload -> optional verify -> cleanup runs.
type Options struct {
	// Storage & site targeting
	PoolDir   string
	ZipsDir   string
	LogsDir   string
	Sites     []config.Site
	Multisite bool
	FromPool  bool // lazily pack completed pool assets into a single target site

	// Chunk sizing & run bounds
	ChunkSizeMB      int // target max zip size in MB (0 = unlimited when MaxFilesPerChunk > 0)
	MaxFilesPerChunk int // max files per zip chunk (0 = unlimited)
	MaxChunks        int // max total chunks to upload in this run (0 = unlimited)
	MaxTotalFiles    int // max total files to pack and upload in this run (0 = unlimited)
	Compression      int // 0 = Store, >0 = Deflate
	Validator        *packer.Validator

	// VIP import execution
	VIPApp              string
	VIPBin              string
	URLBase             string
	Force               bool
	Overwrite           bool
	SaveErrorLog        bool
	ExportErrorsJSON    bool
	ExtraArgs           []string
	MaxRetries          int
	RetryDelay          time.Duration
	ImportDelay         time.Duration
	RetryFailed         bool
	ContinueOnError     bool
	KeepZips            bool // false = delete zip after confirmed VIP import (+ optional verify)
	DryRun              bool
	SkipCompletionCheck bool
	Runner              importer.Runner

	// Optional post-upload HTTP HEAD spot-check
	VerifyURLBase    string // e.g. "https://example.com/wp-content/uploads"
	VerifySample     int    // files per chunk to check (defaults to 10 when VerifyURLBase is set)
	VerifyTimeout    time.Duration
	VerifyHTTPClient *http.Client

	LogFn func(format string, args ...any)
}

// Summary aggregates packing, VIP upload, verification, and cleanup outcomes.
type Summary struct {
	ChunksPacked   int
	ChunksResumed  int
	ChunksImported int
	ChunksFailed   int
	ChunksDeleted  int
	FilesPacked    int64
	FilesSkipped   int64
	FilesFailed    int
	BytesPacked    int64
	VerifyChecked  int
	VerifyOK       int
	VerifyFailed   int
	SkipReasons    map[string]int64
}

// Run executes a bounded-disk rolling upload loop:
//  1. Resumes any already-packed chunks (and failed chunks if RetryFailed is set).
//  2. Packs one zip chunk at a time (bounded by ChunkSizeMB and/or MaxFilesPerChunk).
//  3. Uploads that chunk via `vip @<app> import media` and confirms Status: COMPLETED.
//  4. Optionally spot-checks uploaded URLs via HTTP HEAD when VerifyURLBase is set.
//  5. Deletes the local zip (unless KeepZips or per-file errors occurred) before moving on.
func Run(ctx context.Context, st *store.Store, opts Options) (Summary, error) {
	sum := Summary{
		SkipReasons: make(map[string]int64),
	}

	app := strings.TrimPrefix(strings.TrimSpace(opts.VIPApp), "@")
	if app == "" {
		return sum, fmt.Errorf("--app (or ARCXP_MEDIA_VIP_APP) is required, e.g. my-app.production")
	}
	if opts.ChunkSizeMB < 0 {
		return sum, fmt.Errorf("invalid --size-mb %d (must be >= 0)", opts.ChunkSizeMB)
	}
	if opts.MaxFilesPerChunk < 0 {
		return sum, fmt.Errorf("invalid --max-files %d (must be >= 0)", opts.MaxFilesPerChunk)
	}
	if opts.MaxChunks < 0 {
		return sum, fmt.Errorf("invalid --max-chunks %d (must be >= 0)", opts.MaxChunks)
	}
	if opts.MaxTotalFiles < 0 {
		return sum, fmt.Errorf("invalid --max-total-files %d (must be >= 0)", opts.MaxTotalFiles)
	}
	if opts.ChunkSizeMB == 0 && opts.MaxFilesPerChunk == 0 {
		opts.ChunkSizeMB = 15360
	}
	if opts.FromPool && len(opts.Sites) > 1 {
		return sum, fmt.Errorf("--from-pool requires a single target site (use --site to select one)")
	}
	if opts.LogsDir == "" {
		opts.LogsDir = "logs"
	}
	if opts.VIPBin == "" {
		opts.VIPBin = "vip"
	}
	if opts.Validator == nil {
		opts.Validator = packer.NewValidator(2048, packer.DefaultAllowExt, "", false)
	}
	if opts.LogFn == nil {
		opts.LogFn = func(string, ...any) {}
	}

	verifyBase := strings.TrimRight(strings.TrimSpace(opts.VerifyURLBase), "/")
	if verifyBase != "" {
		u, err := url.Parse(verifyBase)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return sum, fmt.Errorf("invalid --verify-url-base %q (expected http:// or https:// URL)", opts.VerifyURLBase)
		}
		if opts.VerifySample <= 0 {
			opts.VerifySample = 10
		}
		if opts.VerifyTimeout <= 0 {
			opts.VerifyTimeout = 15 * time.Second
		}
	}

	blogIDs := config.BlogIDs(opts.Sites)

	// Dry-run plans without acquiring locks or writing files/DB rows.
	if opts.DryRun {
		return runDryRun(ctx, st, app, blogIDs, opts)
	}

	if err := os.MkdirAll(opts.LogsDir, 0o755); err != nil {
		return sum, fmt.Errorf("create logs dir %q: %w", opts.LogsDir, err)
	}
	if err := os.MkdirAll(opts.ZipsDir, 0o755); err != nil {
		return sum, fmt.Errorf("create zips dir %q: %w", opts.ZipsDir, err)
	}

	packLock, err := lockfile.AcquireForDB(st.Path(), "pack")
	if err != nil {
		return sum, err
	}
	defer packLock.Release()

	importLock, err := importer.AcquireLock(filepath.Join(opts.LogsDir, "import.lock"))
	if err != nil {
		return sum, err
	}
	defer importLock.Release()

	httpClient := opts.VerifyHTTPClient
	if httpClient == nil && verifyBase != "" {
		httpClient = &http.Client{Timeout: opts.VerifyTimeout}
	}

	var firstErr error
	var failedChunks int
	chunksProcessed := 0

	uploadChunk := func(ch store.ChunkRecord) error {
		if chunksProcessed > 0 && opts.ImportDelay > 0 {
			if err := sleepCtx(ctx, opts.ImportDelay); err != nil {
				return err
			}
		}
		impSum, impErr := importer.Run(ctx, st, importer.Options{
			VIPApp:              app,
			VIPBin:              opts.VIPBin,
			URLBase:             opts.URLBase,
			LogsDir:             opts.LogsDir,
			ChunkName:           ch.ChunkName,
			Force:               opts.Force,
			Overwrite:           opts.Overwrite,
			SaveErrorLog:        opts.SaveErrorLog,
			ExportErrorsJSON:    opts.ExportErrorsJSON,
			ExtraArgs:           opts.ExtraArgs,
			MaxRetries:          opts.MaxRetries,
			RetryDelay:          opts.RetryDelay,
			ImportDelay:         0, // cooldown handled before subsequent chunks above
			RetryFailed:         opts.RetryFailed,
			ContinueOnError:     false,
			DeleteAfterImport:   false, // handled after optional HTTP verification
			DryRun:              false,
			SkipLock:            true,
			SkipCompletionCheck: opts.SkipCompletionCheck,
			Runner:              opts.Runner,
			LogFn:               opts.LogFn,
		})
		sum.FilesFailed += impSum.FilesFailed
		if impErr != nil {
			sum.ChunksFailed++
			failedChunks++
			return impErr
		}
		sum.ChunksImported++

		if verifyBase != "" && opts.VerifySample > 0 {
			checked, okCount, vErr := verifyChunkHTTP(ctx, st, httpClient, verifyBase, ch, opts.VerifySample, opts.LogFn)
			sum.VerifyChecked += checked
			sum.VerifyOK += okCount
			sum.VerifyFailed += checked - okCount
			if vErr != nil {
				failedChunks++
				opts.LogFn("preserving local archive %s due to verification failure", ch.FilePath)
				return vErr
			}
		}

		if !opts.KeepZips && impSum.FilesFailed == 0 && ch.FilePath != "" {
			if err := os.Remove(ch.FilePath); err == nil {
				if err := st.UpdateChunkStatus(ch.ChunkName, store.ChunkDeleted, false, "", ""); err != nil {
					return fmt.Errorf("mark chunk deleted %s: %w", ch.ChunkName, err)
				}
				sum.ChunksDeleted++
				opts.LogFn("deleted local archive %s", ch.FilePath)
			} else if !os.IsNotExist(err) {
				opts.LogFn("warning: could not delete %s: %v", ch.FilePath, err)
			}
		}
		return nil
	}

	// Phase 1: Upload any already-packed chunks (or failed chunks when --retry-failed)
	// before packing fresh archives so interrupted runs resume cleanly.
	existing, err := st.ListChunksForImport(blogIDs, "", opts.RetryFailed)
	if err != nil {
		return sum, err
	}
	for _, ch := range existing {
		if err := ctx.Err(); err != nil {
			return sum, err
		}
		if opts.MaxChunks > 0 && chunksProcessed >= opts.MaxChunks {
			break
		}
		sum.ChunksResumed++
		opts.LogFn("resuming existing chunk %s (%d files)", ch.ChunkName, ch.FileCount)
		if err := uploadChunk(ch); err != nil {
			if !opts.ContinueOnError {
				return sum, err
			}
			if firstErr == nil {
				firstErr = err
			}
			opts.LogFn("continuing after chunk %s failure: %v", ch.ChunkName, err)
		}
		chunksProcessed++
	}

	// Phase 2: Rolling pack-one -> upload -> verify -> delete loop.
	var poolAfterRowID int64
	var filesPackedTotal int64

	for {
		if err := ctx.Err(); err != nil {
			return sum, err
		}
		if opts.MaxChunks > 0 && chunksProcessed >= opts.MaxChunks {
			break
		}
		remFiles := 0
		if opts.MaxTotalFiles > 0 {
			remFiles = opts.MaxTotalFiles - int(filesPackedTotal)
			if remFiles <= 0 {
				break
			}
		}

		packSum, err := packer.Pack(ctx, st, packer.Options{
			PoolDir:          opts.PoolDir,
			ZipsDir:          opts.ZipsDir,
			Sites:            opts.Sites,
			ChunkSizeMB:      opts.ChunkSizeMB,
			MaxFilesPerChunk: opts.MaxFilesPerChunk,
			MaxChunks:        1,
			MaxTotalFiles:    remFiles,
			Compression:      opts.Compression,
			Jobs:             1,
			Multisite:        opts.Multisite,
			FromPool:         opts.FromPool,
			DryRun:           false,
			SkipLock:         true,
			PoolAfterRowID:   &poolAfterRowID,
			Validator:        opts.Validator,
			LogFn:            opts.LogFn,
		})
		sum.ChunksPacked += packSum.ChunksPacked
		sum.FilesPacked += packSum.FilesPacked
		sum.FilesSkipped += packSum.FilesSkipped
		sum.BytesPacked += packSum.BytesPacked
		filesPackedTotal += packSum.FilesPacked
		for _, sr := range packSum.Sites {
			for reason, cnt := range sr.SkipReasons {
				sum.SkipReasons[reason] += cnt
			}
		}
		if err != nil {
			return sum, err
		}
		if len(packSum.PackedChunks) == 0 {
			break
		}

		ch := packSum.PackedChunks[0]
		if err := uploadChunk(ch); err != nil {
			if !opts.ContinueOnError {
				return sum, err
			}
			if firstErr == nil {
				firstErr = err
			}
			opts.LogFn("continuing after chunk %s failure: %v", ch.ChunkName, err)
		}
		chunksProcessed++

		if opts.MaxChunks > 0 && chunksProcessed >= opts.MaxChunks {
			break
		}
		if opts.MaxTotalFiles > 0 && int(filesPackedTotal) >= opts.MaxTotalFiles {
			break
		}
	}

	if firstErr != nil {
		return sum, fmt.Errorf("%d chunk(s) failed upload or verification (first error: %w)", failedChunks, firstErr)
	}
	return sum, nil
}

func runDryRun(ctx context.Context, st *store.Store, app string, blogIDs []int, opts Options) (Summary, error) {
	sum := Summary{SkipReasons: make(map[string]int64)}
	planned := 0

	existing, err := st.ListChunksForImport(blogIDs, "", opts.RetryFailed)
	if err != nil {
		return sum, err
	}
	for _, ch := range existing {
		if opts.MaxChunks > 0 && planned >= opts.MaxChunks {
			break
		}
		sum.ChunksResumed++
		opts.LogFn("[dry-run] would upload existing %s (%d files) via: %s",
			ch.ChunkName, ch.FileCount, formatDryRunVIPCmd(app, ch, opts))
		planned++
	}

	remChunks := 0
	if opts.MaxChunks > 0 {
		remChunks = opts.MaxChunks - planned
		if remChunks <= 0 {
			return sum, nil
		}
	}

	packSum, err := packer.Pack(ctx, st, packer.Options{
		PoolDir:          opts.PoolDir,
		ZipsDir:          opts.ZipsDir,
		Sites:            opts.Sites,
		ChunkSizeMB:      opts.ChunkSizeMB,
		MaxFilesPerChunk: opts.MaxFilesPerChunk,
		MaxChunks:        remChunks,
		MaxTotalFiles:    opts.MaxTotalFiles,
		Compression:      opts.Compression,
		Jobs:             1,
		Multisite:        opts.Multisite,
		FromPool:         opts.FromPool,
		DryRun:           true,
		SkipLock:         true,
		Validator:        opts.Validator,
		LogFn:            opts.LogFn,
	})
	sum.ChunksPacked = packSum.ChunksPacked
	sum.FilesPacked = packSum.FilesPacked
	sum.FilesSkipped = packSum.FilesSkipped
	sum.BytesPacked = packSum.BytesPacked
	for _, sr := range packSum.Sites {
		for reason, cnt := range sr.SkipReasons {
			sum.SkipReasons[reason] += cnt
		}
	}
	if err != nil {
		return sum, err
	}
	for _, ch := range packSum.PackedChunks {
		opts.LogFn("[dry-run] would upload %s (%d files, %.2f MB) via: %s",
			ch.ChunkName, ch.FileCount, float64(ch.TotalBytes)/(1024*1024),
			formatDryRunVIPCmd(app, ch, opts))
	}
	return sum, nil
}

func formatDryRunVIPCmd(app string, ch store.ChunkRecord, opts Options) string {
	src := ch.FilePath
	if opts.URLBase != "" {
		src = strings.TrimRight(opts.URLBase, "/") + "/" + ch.ChunkName
	}
	args := []string{opts.VIPBin, "@" + app, "import", "media", src}
	if opts.Force {
		args = append(args, "--force")
	}
	if opts.Overwrite {
		args = append(args, "--overwriteExistingFiles")
	}
	if opts.SaveErrorLog {
		args = append(args, "--saveErrorLog")
	}
	if opts.ExportErrorsJSON {
		args = append(args, "--exportFileErrorsToJson")
	}
	args = append(args, opts.ExtraArgs...)
	return strings.Join(args, " ")
}

func verifyChunkHTTP(
	ctx context.Context,
	st *store.Store,
	client *http.Client,
	verifyBase string,
	ch store.ChunkRecord,
	sample int,
	logFn func(string, ...any),
) (checked int, okCount int, err error) {
	rels, err := st.ListChunkDestRels(ch.BlogID, ch.ChunkName, sample)
	if err != nil {
		return 0, 0, fmt.Errorf("list files to verify in %s: %w", ch.ChunkName, err)
	}
	if len(rels) == 0 {
		return 0, 0, nil
	}

	var failures []string
	for _, rel := range rels {
		if err := ctx.Err(); err != nil {
			return checked, okCount, err
		}
		checked++
		targetURL := joinURLPath(verifyBase, rel)
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodHead, targetURL, nil)
		if reqErr != nil {
			failures = append(failures, fmt.Sprintf("%s (%v)", targetURL, reqErr))
			continue
		}
		req.Header.Set("User-Agent", "arcxp-media-verify")
		resp, doErr := client.Do(req)
		if doErr != nil {
			failures = append(failures, fmt.Sprintf("%s (%v)", targetURL, doErr))
			continue
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			failures = append(failures, fmt.Sprintf("%s (HTTP %d)", targetURL, resp.StatusCode))
			continue
		}
		okCount++
	}

	if len(failures) > 0 {
		shown := failures
		if len(shown) > 5 {
			shown = shown[:5]
		}
		return checked, okCount, fmt.Errorf("post-upload HTTP verification failed for %s: %d/%d checks failed (first: %s)",
			ch.ChunkName, len(failures), checked, strings.Join(shown, "; "))
	}

	logFn("verified %d/%d uploaded files from %s on %s", okCount, checked, ch.ChunkName, verifyBase)
	return checked, okCount, nil
}

func joinURLPath(base, rel string) string {
	parts := strings.Split(strings.TrimLeft(strings.ReplaceAll(rel, "\\", "/"), "/"), "/")
	escaped := make([]string, len(parts))
	for i, p := range parts {
		escaped[i] = url.PathEscape(p)
	}
	return strings.TrimRight(base, "/") + "/" + strings.Join(escaped, "/")
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
