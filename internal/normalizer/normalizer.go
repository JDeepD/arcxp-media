package normalizer

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jdeepd/arcxp-media/internal/config"
	"github.com/jdeepd/arcxp-media/internal/lockfile"
	"github.com/jdeepd/arcxp-media/internal/store"
)

// Event actions emitted during normalization and written to CSV reports.
const (
	ActionRename    = "rename"
	ActionTranscode = "transcode"
	ActionSkip      = "skip"
	ActionError     = "error"
)

// Options configures a pool normalization run.
type Options struct {
	PoolDir          string
	BlogIDs          []int
	SourceType       string
	AllowExt         string
	PassthroughExt   string
	Quality          int
	Concurrency      int
	MaxDecodeMP      int
	Limit            int
	DryRun           bool
	QuarantineDir    string
	HEICTool         string
	ReportPath       string
	BatchSize        int
	ProgressInterval time.Duration
	ProgressFn       func(Stats)
	EventFn          func(Event)
}

// Event describes the outcome for one candidate asset.
type Event struct {
	RemoteID          string `json:"remote_id"`
	Action            string `json:"action"` // rename | transcode | skip | error
	Reason            string `json:"reason,omitempty"`
	Detail            string `json:"detail,omitempty"`
	SniffedFormat     string `json:"sniffed_format,omitempty"`
	OldPoolRel        string `json:"old_pool_rel"`
	NewPoolRel        string `json:"new_pool_rel,omitempty"`
	OldMime           string `json:"old_mime,omitempty"`
	NewMime           string `json:"new_mime,omitempty"`
	OldSize           int64  `json:"old_size"`
	NewSize           int64  `json:"new_size"`
	Width             int    `json:"width,omitempty"`
	Height            int    `json:"height,omitempty"`
	PlacementsUpdated int64  `json:"placements_updated,omitempty"`
	Applied           bool   `json:"applied"`
}

// Stats summarizes a normalization run (live or final).
type Stats struct {
	DryRun            bool          `json:"dry_run"`
	HEICTool          string        `json:"heic_tool,omitempty"`
	StartedAt         time.Time     `json:"started_at"`
	Elapsed           time.Duration `json:"elapsed_ns"`
	ElapsedHuman      string        `json:"elapsed"`
	Candidates        int64         `json:"candidates"`
	Renamed           int64         `json:"renamed"`
	Transcoded        int64         `json:"transcoded"`
	Skipped           int64         `json:"skipped"`
	SkippedNonImage   int64         `json:"skipped_non_image"`
	SkippedPacked     int64         `json:"skipped_packed"`
	SkippedCollision  int64         `json:"skipped_collision"`
	SkippedNoHEICTool int64         `json:"skipped_no_heic_tool"`
	SkippedUnsupported int64        `json:"skipped_unsupported"`
	SkippedMissing    int64         `json:"skipped_missing"`
	Errors            int64         `json:"errors"`
	PlacementsUpdated int64         `json:"placements_updated"`
	Interrupted       bool          `json:"interrupted,omitempty"`
}

// Normalizer inspects completed non-allowlisted pool files, renames JPEG-encoded
// files (e.g. .jfif, .jpglarge) losslessly to .jpg, transcodes TIFF/BMP/HEIC and
// malformed non-JPEG images to .jpg, and logs every change in asset_rewrites.
type Normalizer struct {
	st           *store.Store
	opts         Options
	keepExts     map[string]bool
	keepExtList  []string
	decodeBudget *pixelBudget
	heicConv     *HEICConverter

	candidates        atomic.Int64
	renamed           atomic.Int64
	transcoded        atomic.Int64
	skipped           atomic.Int64
	skippedNonImage   atomic.Int64
	skippedPacked     atomic.Int64
	skippedCollision  atomic.Int64
	skippedNoHEICTool atomic.Int64
	skippedUnsupported atomic.Int64
	skippedMissing    atomic.Int64
	errCount          atomic.Int64
	placementsUpdated atomic.Int64
}

// New constructs a Normalizer with safe defaults.
func New(st *store.Store, opts Options) (*Normalizer, error) {
	if opts.Quality <= 0 {
		opts.Quality = DefaultQuality
	}
	if opts.Quality > 100 {
		return nil, fmt.Errorf("--quality must be between 1 and 100 (got %d)", opts.Quality)
	}
	if opts.MaxDecodeMP < 0 {
		return nil, fmt.Errorf("--max-decode-mp must be >= 0 (got %d)", opts.MaxDecodeMP)
	}
	if opts.Limit < 0 {
		return nil, fmt.Errorf("--limit must be >= 0 (got %d)", opts.Limit)
	}
	if opts.Concurrency <= 0 {
		c := runtime.NumCPU()
		if c < 1 {
			c = 1
		}
		if c > 4 {
			c = 4
		}
		opts.Concurrency = c
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = 1000
	}
	if opts.ProgressInterval <= 0 {
		opts.ProgressInterval = 5 * time.Second
	}

	heicConv, err := ResolveHEICConverter(opts.HEICTool)
	if err != nil {
		return nil, err
	}

	keepMap, keepList := BuildKeepExts(opts.AllowExt, opts.PassthroughExt)

	budgetPixels := int64(64_000_000)
	if opts.MaxDecodeMP > 0 && int64(opts.MaxDecodeMP)*1_000_000 > budgetPixels {
		budgetPixels = int64(opts.MaxDecodeMP) * 1_000_000
	}

	return &Normalizer{
		st:           st,
		opts:         opts,
		keepExts:     keepMap,
		keepExtList:  keepList,
		decodeBudget: newPixelBudget(budgetPixels),
		heicConv:     heicConv,
	}, nil
}

type workOutput struct {
	canceled bool
	event    Event
	asset    store.NormalizeAsset
	srcPath  string
	dstPath  string
	tmpPath  string // non-empty for prepared transcode outputs
	clearETag bool
}

// Run executes the normalization pass and returns final statistics.
func (n *Normalizer) Run(ctx context.Context) (Stats, error) {
	started := time.Now()

	if err := validatePoolDir(n.opts.PoolDir, !n.opts.DryRun); err != nil {
		return Stats{}, err
	}

	// Acquire download and pack locks in the exact same fixed order as verify --requeue
	// so normalize can never race with an active download or pack process.
	if !n.opts.DryRun {
		dlLock, err := lockfile.AcquireForDB(n.st.Path(), "download")
		if err != nil {
			return Stats{}, err
		}
		defer dlLock.Release()

		packLock, err := lockfile.AcquireForDB(n.st.Path(), "pack")
		if err != nil {
			return Stats{}, err
		}
		defer packLock.Release()

		if strings.TrimSpace(n.opts.QuarantineDir) != "" {
			if err := os.MkdirAll(n.opts.QuarantineDir, 0o755); err != nil {
				return Stats{}, fmt.Errorf("create quarantine dir %q: %w", n.opts.QuarantineDir, err)
			}
		}
	}

	var reportFile *os.File
	var reportCSV *csv.Writer
	if strings.TrimSpace(n.opts.ReportPath) != "" {
		if dir := filepath.Dir(n.opts.ReportPath); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return Stats{}, fmt.Errorf("create report dir %q: %w", dir, err)
			}
		}
		f, err := os.Create(n.opts.ReportPath)
		if err != nil {
			return Stats{}, fmt.Errorf("create report file %q: %w", n.opts.ReportPath, err)
		}
		reportFile = f
		reportCSV = csv.NewWriter(f)
		if err := reportCSV.Write([]string{
			"remote_id", "action", "reason", "detail", "sniffed_format",
			"old_pool_rel", "new_pool_rel", "old_mime", "new_mime",
			"old_size", "new_size", "width", "height", "placements_updated", "applied",
		}); err != nil {
			_ = f.Close()
			return Stats{}, fmt.Errorf("write report header: %w", err)
		}
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	jobsCh := make(chan store.NormalizeAsset, n.opts.Concurrency*4)
	resultsCh := make(chan workOutput, n.opts.Concurrency*4)

	progDone := make(chan struct{})
	if n.opts.ProgressFn != nil {
		go func() {
			defer close(progDone)
			t := time.NewTicker(n.opts.ProgressInterval)
			defer t.Stop()
			for {
				select {
				case <-t.C:
					n.opts.ProgressFn(n.snapshot(started, false))
				case <-runCtx.Done():
					return
				}
			}
		}()
	} else {
		close(progDone)
	}

	var collectorErr error
	collectorDone := make(chan struct{})
	go func() {
		defer close(collectorDone)
		collectorErr = n.runCollector(resultsCh, reportCSV, cancelRun)
	}()

	var tmpSeq atomic.Int64
	pid := os.Getpid()

	var wg sync.WaitGroup
	for i := 0; i < n.opts.Concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for asset := range jobsCh {
				out := n.prepareOne(runCtx, asset, pid, &tmpSeq)
				resultsCh <- out
			}
		}()
	}

	producerErr := n.produce(runCtx, jobsCh)

	close(jobsCh)
	wg.Wait()
	close(resultsCh)
	<-collectorDone
	cancelRun()
	<-progDone

	var closeErr error
	if reportCSV != nil {
		reportCSV.Flush()
		if err := reportCSV.Error(); err != nil {
			closeErr = fmt.Errorf("flush report csv: %w", err)
		}
		if err := reportFile.Close(); err != nil && closeErr == nil {
			closeErr = fmt.Errorf("close report file: %w", err)
		}
	}

	interrupted := errors.Is(ctx.Err(), context.Canceled) || errors.Is(ctx.Err(), context.DeadlineExceeded)
	stats := n.snapshot(started, interrupted)
	if n.opts.ProgressFn != nil {
		n.opts.ProgressFn(stats)
	}

	if collectorErr != nil {
		return stats, collectorErr
	}
	if closeErr != nil {
		return stats, closeErr
	}
	if producerErr != nil && !errors.Is(producerErr, context.Canceled) {
		return stats, producerErr
	}
	return stats, ctx.Err()
}

func (n *Normalizer) produce(ctx context.Context, jobsCh chan<- store.NormalizeAsset) error {
	var cursor store.ClaimCursor
	var dispatched int
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		fetchLimit := n.opts.BatchSize
		if n.opts.Limit > 0 {
			rem := n.opts.Limit - dispatched
			if rem <= 0 {
				return nil
			}
			if fetchLimit > rem {
				fetchLimit = rem
			}
		}

		batch, err := n.st.ListNormalizeCandidates(ctx, n.opts.BlogIDs, n.opts.SourceType, n.keepExtList, cursor, fetchLimit)
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		last := batch[len(batch)-1]
		cursor = store.ClaimCursor{CreatedAt: last.CreatedAt, RemoteID: last.RemoteID}

		for _, a := range batch {
			select {
			case jobsCh <- a:
				dispatched++
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if len(batch) < fetchLimit {
			return nil
		}
	}
}

func (n *Normalizer) prepareOne(ctx context.Context, asset store.NormalizeAsset, pid int, tmpSeq *atomic.Int64) workOutput {
	if ctx.Err() != nil {
		return workOutput{canceled: true}
	}

	ev := Event{
		RemoteID:   asset.RemoteID,
		OldPoolRel: asset.PoolRel,
		OldMime:    asset.MimeType,
		OldSize:    asset.FileSize,
		Width:      asset.Width,
		Height:     asset.Height,
	}

	newPoolRel, changed, err := NormalizePoolRel(asset.PoolRel, n.keepExts)
	if err != nil {
		ev.Action = ActionSkip
		ev.Reason = "unsafe_path"
		ev.Detail = err.Error()
		return workOutput{event: ev, asset: asset}
	}
	if !changed {
		// Already compliant (SQL filter might pass edge cases); ignore silently.
		return workOutput{canceled: true}
	}
	ev.NewPoolRel = newPoolRel

	srcPath, err := config.SafeJoin(n.opts.PoolDir, asset.PoolRel)
	if err != nil {
		ev.Action = ActionSkip
		ev.Reason = "unsafe_path"
		ev.Detail = err.Error()
		return workOutput{event: ev, asset: asset}
	}
	dstPath, err := config.SafeJoin(n.opts.PoolDir, newPoolRel)
	if err != nil {
		ev.Action = ActionSkip
		ev.Reason = "unsafe_path"
		ev.Detail = err.Error()
		return workOutput{event: ev, asset: asset}
	}

	// Read-only DB eligibility pre-flight (re-checked atomically in ApplyAssetRewrite).
	if skipReason, err := n.st.CheckRewriteEligibility(asset.RemoteID, asset.PoolRel, newPoolRel); err != nil {
		ev.Action = ActionError
		ev.Reason = "db_check_failed"
		ev.Detail = err.Error()
		return workOutput{event: ev, asset: asset}
	} else if skipReason != "" {
		ev.Action = ActionSkip
		ev.Reason = skipReason
		return workOutput{event: ev, asset: asset}
	}

	srcInfo, err := os.Stat(srcPath)
	if err != nil {
		ev.Action = ActionSkip
		if os.IsNotExist(err) {
			ev.Reason = "missing_on_disk"
			ev.Detail = "source file not found in pool"
		} else {
			ev.Reason = "stat_error"
			ev.Detail = err.Error()
		}
		return workOutput{event: ev, asset: asset}
	}
	if srcInfo.IsDir() || srcInfo.Size() <= 0 {
		ev.Action = ActionSkip
		ev.Reason = "empty_or_dir"
		ev.Detail = "source path is empty or a directory"
		return workOutput{event: ev, asset: asset}
	}
	ev.OldSize = srcInfo.Size()

	// Check destination path does not already exist on disk.
	if _, err := os.Stat(dstPath); err == nil {
		ev.Action = ActionSkip
		ev.Reason = "dest_collision"
		ev.Detail = "target path already exists on disk"
		return workOutput{event: ev, asset: asset}
	} else if !os.IsNotExist(err) {
		ev.Action = ActionError
		ev.Reason = "stat_error"
		ev.Detail = err.Error()
		return workOutput{event: ev, asset: asset}
	}

	header, err := readHeader(srcPath, 512)
	if err != nil {
		ev.Action = ActionError
		ev.Reason = "read_error"
		ev.Detail = err.Error()
		return workOutput{event: ev, asset: asset}
	}

	kind := SniffFormat(header)
	ev.SniffedFormat = string(kind)

	switch kind {
	case FormatJPEG:
		ev.Action = ActionRename
		ev.NewMime = "image/jpeg"
		ev.NewSize = srcInfo.Size()
		if ev.Width <= 0 || ev.Height <= 0 {
			if w, h, pErr := probeDimensions(srcPath); pErr == nil {
				ev.Width = w
				ev.Height = h
			}
		}
		return workOutput{
			event:     ev,
			asset:     asset,
			srcPath:   srcPath,
			dstPath:   dstPath,
			clearETag: false,
		}

	case FormatPNG, FormatGIF, FormatWebP, FormatTIFF, FormatBMP:
		if kind == FormatWebP && isAnimatedWebP(header) {
			ev.Action = ActionSkip
			ev.Reason = "unsupported_format"
			ev.Detail = "animated WebP is not supported by pure-Go decoder"
			return workOutput{event: ev, asset: asset}
		}
		ev.Action = ActionTranscode
		ev.NewMime = "image/jpeg"
		if n.opts.DryRun {
			return workOutput{event: ev, asset: asset, srcPath: srcPath, dstPath: dstPath, clearETag: true}
		}

		seq := tmpSeq.Add(1)
		tmpPath := fmt.Sprintf("%s.normalize.%d.%d.jpg", dstPath, pid, seq)
		w, h, sz, tErr := transcodePureGoToJPEG(ctx, srcPath, tmpPath, kind, n.opts.Quality, n.opts.MaxDecodeMP, n.decodeBudget)
		if tErr != nil {
			_ = os.Remove(tmpPath)
			if errors.Is(tErr, context.Canceled) || ctx.Err() != nil {
				return workOutput{canceled: true}
			}
			if errors.Is(tErr, errImageTooLarge) {
				ev.Action = ActionSkip
				ev.Reason = "too_large_to_decode"
				ev.Detail = tErr.Error()
			} else {
				ev.Action = ActionError
				ev.Reason = "transcode_failed"
				ev.Detail = tErr.Error()
			}
			return workOutput{event: ev, asset: asset}
		}
		ev.Width = w
		ev.Height = h
		ev.NewSize = sz
		return workOutput{
			event:     ev,
			asset:     asset,
			srcPath:   srcPath,
			dstPath:   dstPath,
			tmpPath:   tmpPath,
			clearETag: true,
		}

	case FormatHEIC:
		if n.heicConv == nil {
			ev.Action = ActionSkip
			ev.Reason = "no_heic_tool"
			ev.Detail = "no HEIC converter installed (install libheif-examples, imagemagick, or ffmpeg)"
			return workOutput{event: ev, asset: asset}
		}
		ev.Action = ActionTranscode
		ev.NewMime = "image/jpeg"
		if n.opts.DryRun {
			return workOutput{event: ev, asset: asset, srcPath: srcPath, dstPath: dstPath, clearETag: true}
		}

		seq := tmpSeq.Add(1)
		tmpPath := fmt.Sprintf("%s.normalize.%d.%d.jpg", dstPath, pid, seq)
		w, h, sz, tErr := n.heicConv.ConvertToJPEG(ctx, srcPath, tmpPath, n.opts.Quality)
		if tErr != nil {
			_ = os.Remove(tmpPath)
			if errors.Is(tErr, context.Canceled) || ctx.Err() != nil {
				return workOutput{canceled: true}
			}
			ev.Action = ActionError
			ev.Reason = "heic_transcode_failed"
			ev.Detail = tErr.Error()
			return workOutput{event: ev, asset: asset}
		}
		ev.Width = w
		ev.Height = h
		ev.NewSize = sz
		return workOutput{
			event:     ev,
			asset:     asset,
			srcPath:   srcPath,
			dstPath:   dstPath,
			tmpPath:   tmpPath,
			clearETag: true,
		}

	case FormatMP4:
		ev.Action = ActionSkip
		ev.Reason = "non_image"
		ev.Detail = "detected MP4 video stream; not an image"
		return workOutput{event: ev, asset: asset}

	case FormatAVIF, FormatSVG:
		ev.Action = ActionSkip
		ev.Reason = "unsupported_format"
		ev.Detail = fmt.Sprintf("format %s requires manual handling", kind)
		return workOutput{event: ev, asset: asset}

	default:
		ev.Action = ActionSkip
		ev.Reason = "unreadable_format"
		ev.Detail = "file magic bytes do not match a supported image format"
		return workOutput{event: ev, asset: asset}
	}
}

func (n *Normalizer) runCollector(resultsCh <-chan workOutput, reportCSV *csv.Writer, cancelRun context.CancelFunc) error {
	var firstErr error
	var stageSeq int64
	pid := os.Getpid()

	emit := func(ev Event) error {
		n.recordStats(ev)
		if reportCSV != nil {
			if err := reportCSV.Write([]string{
				ev.RemoteID,
				ev.Action,
				ev.Reason,
				ev.Detail,
				ev.SniffedFormat,
				ev.OldPoolRel,
				ev.NewPoolRel,
				ev.OldMime,
				ev.NewMime,
				strconv.FormatInt(ev.OldSize, 10),
				strconv.FormatInt(ev.NewSize, 10),
				strconv.Itoa(ev.Width),
				strconv.Itoa(ev.Height),
				strconv.FormatInt(ev.PlacementsUpdated, 10),
				strconv.FormatBool(ev.Applied),
			}); err != nil {
				return fmt.Errorf("write report row for %s: %w", ev.RemoteID, err)
			}
		}
		if n.opts.EventFn != nil {
			n.opts.EventFn(ev)
		}
		return nil
	}

	drain := func() error {
		for res := range resultsCh {
			if res.tmpPath != "" {
				_ = os.Remove(res.tmpPath)
			}
		}
		return firstErr
	}

	for res := range resultsCh {
		if res.canceled {
			if res.tmpPath != "" {
				_ = os.Remove(res.tmpPath)
			}
			continue
		}

		ev := res.event

		if !n.opts.DryRun && (ev.Action == ActionRename || ev.Action == ActionTranscode) {
			stageSeq++
			ev = n.commitOne(res, pid, stageSeq)
		}

		if err := emit(ev); err != nil {
			firstErr = err
			cancelRun()
			return drain()
		}
	}
	return firstErr
}

func (n *Normalizer) commitOne(res workOutput, pid int, seq int64) Event {
	ev := res.event
	defer func() {
		if res.tmpPath != "" {
			_ = os.Remove(res.tmpPath)
		}
	}()

	// Re-check destination collision on disk in single-writer collector to prevent
	// two concurrent workers racing onto the same target path.
	if _, err := os.Stat(res.dstPath); err == nil {
		ev.Action = ActionSkip
		ev.Reason = "dest_collision"
		ev.Detail = "target path already exists on disk"
		return ev
	}

	now := time.Now().UTC().Format(time.RFC3339)
	rec := store.AssetRewrite{
		RemoteID:     res.asset.RemoteID,
		OldPoolRel:   res.asset.PoolRel,
		NewPoolRel:   ev.NewPoolRel,
		Action:       ev.Action,
		OldMime:      res.asset.MimeType,
		NewMime:      ev.NewMime,
		OldSize:      ev.OldSize,
		NewSize:      ev.NewSize,
		OldETag:      res.asset.ETag,
		Width:        ev.Width,
		Height:       ev.Height,
		NormalizedAt: now,
	}

	if ev.Action == ActionRename {
		// Optional quarantine backup before moving (hardlink first, copy fallback).
		if strings.TrimSpace(n.opts.QuarantineDir) != "" {
			if err := archiveOriginal(res.srcPath, n.opts.QuarantineDir, res.asset.PoolRel, true); err != nil {
				ev.Action = ActionError
				ev.Reason = "quarantine_failed"
				ev.Detail = err.Error()
				return ev
			}
		}

		if err := os.Rename(res.srcPath, res.dstPath); err != nil {
			ev.Action = ActionError
			ev.Reason = "rename_failed"
			ev.Detail = err.Error()
			return ev
		}

		outcome, err := n.st.ApplyAssetRewrite(rec, false)
		if err != nil || !outcome.Applied {
			// Roll back filesystem rename if DB commit failed or was skipped.
			_ = os.Rename(res.dstPath, res.srcPath)
			if err != nil {
				ev.Action = ActionError
				ev.Reason = "db_commit_failed"
				ev.Detail = err.Error()
			} else {
				ev.Action = ActionSkip
				ev.Reason = outcome.SkipReason
			}
			return ev
		}

		ev.Applied = true
		ev.PlacementsUpdated = outcome.PlacementsUpdated
		return ev
	}

	// ActionTranscode: publish verified tmpPath -> dstPath, stage old file, commit DB,
	// then quarantine or remove staged old file.
	if res.tmpPath == "" {
		ev.Action = ActionError
		ev.Reason = "missing_tmp_output"
		ev.Detail = "transcode produced no temporary file"
		return ev
	}

	stagedOld := fmt.Sprintf("%s.normalize-old.%d.%d", res.srcPath, pid, seq)
	if err := os.Rename(res.srcPath, stagedOld); err != nil {
		ev.Action = ActionError
		ev.Reason = "stage_old_failed"
		ev.Detail = err.Error()
		return ev
	}

	if err := os.Rename(res.tmpPath, res.dstPath); err != nil {
		_ = os.Rename(stagedOld, res.srcPath)
		ev.Action = ActionError
		ev.Reason = "publish_failed"
		ev.Detail = err.Error()
		return ev
	}
	res.tmpPath = "" // ownership transferred to dstPath

	outcome, err := n.st.ApplyAssetRewrite(rec, true)
	if err != nil || !outcome.Applied {
		// Roll back both files cleanly.
		_ = os.Remove(res.dstPath)
		_ = os.Rename(stagedOld, res.srcPath)
		if err != nil {
			ev.Action = ActionError
			ev.Reason = "db_commit_failed"
			ev.Detail = err.Error()
		} else {
			ev.Action = ActionSkip
			ev.Reason = outcome.SkipReason
		}
		return ev
	}

	if strings.TrimSpace(n.opts.QuarantineDir) != "" {
		if qErr := archiveOriginal(stagedOld, n.opts.QuarantineDir, res.asset.PoolRel, false); qErr != nil {
			// DB and new file are already committed; leave a warning detail and keep staged file out of pool.
			ev.Detail = fmt.Sprintf("committed, but quarantine failed: %v", qErr)
		}
	} else {
		_ = os.Remove(stagedOld)
	}

	ev.Applied = true
	ev.PlacementsUpdated = outcome.PlacementsUpdated
	return ev
}

func (n *Normalizer) recordStats(ev Event) {
	n.candidates.Add(1)
	if ev.PlacementsUpdated > 0 {
		n.placementsUpdated.Add(ev.PlacementsUpdated)
	}
	switch ev.Action {
	case ActionRename:
		n.renamed.Add(1)
	case ActionTranscode:
		n.transcoded.Add(1)
	case ActionError:
		n.errCount.Add(1)
	case ActionSkip:
		n.skipped.Add(1)
		switch ev.Reason {
		case "non_image":
			n.skippedNonImage.Add(1)
		case "already_packed":
			n.skippedPacked.Add(1)
		case "dest_collision", "shared_pool_rel":
			n.skippedCollision.Add(1)
		case "no_heic_tool":
			n.skippedNoHEICTool.Add(1)
		case "missing_on_disk", "empty_or_dir":
			n.skippedMissing.Add(1)
		default:
			n.skippedUnsupported.Add(1)
		}
	}
}

func (n *Normalizer) snapshot(started time.Time, interrupted bool) Stats {
	elapsed := time.Since(started)
	heicTool := ""
	if n.heicConv != nil {
		heicTool = n.heicConv.Kind
	}
	return Stats{
		DryRun:             n.opts.DryRun,
		HEICTool:           heicTool,
		StartedAt:          started,
		Elapsed:            elapsed,
		ElapsedHuman:       elapsed.Round(time.Millisecond).String(),
		Candidates:         n.candidates.Load(),
		Renamed:            n.renamed.Load(),
		Transcoded:         n.transcoded.Load(),
		Skipped:            n.skipped.Load(),
		SkippedNonImage:    n.skippedNonImage.Load(),
		SkippedPacked:      n.skippedPacked.Load(),
		SkippedCollision:   n.skippedCollision.Load(),
		SkippedNoHEICTool:  n.skippedNoHEICTool.Load(),
		SkippedUnsupported: n.skippedUnsupported.Load(),
		SkippedMissing:     n.skippedMissing.Load(),
		Errors:             n.errCount.Load(),
		PlacementsUpdated:  n.placementsUpdated.Load(),
		Interrupted:        interrupted,
	}
}

func validatePoolDir(poolDir string, requireNonEmpty bool) error {
	if strings.TrimSpace(poolDir) == "" {
		return fmt.Errorf("pool directory path is empty")
	}
	info, err := os.Stat(poolDir)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("pool directory %q does not exist (wrong working directory or unmounted volume?)", poolDir)
		}
		return fmt.Errorf("stat pool directory %q: %w", poolDir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("pool path %q is not a directory", poolDir)
	}
	if requireNonEmpty {
		f, err := os.Open(poolDir)
		if err != nil {
			return fmt.Errorf("open pool directory %q: %w", poolDir, err)
		}
		entries, err := f.Readdirnames(1)
		_ = f.Close()
		if err != nil && !errors.Is(err, io.EOF) {
			return fmt.Errorf("read pool directory %q: %w", poolDir, err)
		}
		if len(entries) == 0 {
			return fmt.Errorf("refusing to normalize: pool directory %q is empty (wrong working directory or unmounted volume?)", poolDir)
		}
	}
	return nil
}

func readHeader(path string, maxBytes int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, maxBytes)
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, err
	}
	return buf[:n], nil
}

func archiveOriginal(srcPath, quarantineDir, oldPoolRel string, keepSrc bool) error {
	destPath, err := config.SafeJoin(quarantineDir, oldPoolRel)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return fmt.Errorf("mkdir quarantine %q: %w", filepath.Dir(destPath), err)
	}
	if _, err := os.Stat(destPath); err == nil {
		// Already archived; remove staged copy if not keeping src.
		if !keepSrc {
			_ = os.Remove(srcPath)
		}
		return nil
	}

	if keepSrc {
		// Hardlink first (instant, zero extra bytes on same filesystem); fallback to copy.
		if err := os.Link(srcPath, destPath); err == nil {
			return nil
		}
		return copyFileAtomic(srcPath, destPath)
	}

	if err := os.Rename(srcPath, destPath); err == nil {
		return nil
	}
	if err := copyFileAtomic(srcPath, destPath); err != nil {
		return err
	}
	return os.Remove(srcPath)
}

func copyFileAtomic(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	tmp, err := os.CreateTemp(filepath.Dir(dst), ".copy-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	_ = os.Chmod(tmpPath, 0o644)
	if err := os.Rename(tmpPath, dst); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}
