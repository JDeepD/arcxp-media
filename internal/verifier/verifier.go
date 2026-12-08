package verifier

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "golang.org/x/image/webp"

	"github.com/jdeepd/arcxp-media/internal/config"
	"github.com/jdeepd/arcxp-media/internal/lockfile"
	"github.com/jdeepd/arcxp-media/internal/store"
)

// Mode controls how deeply each completed pool file is verified.
type Mode string

const (
	// ModeStat verifies file existence and exact byte size against media.db.
	ModeStat Mode = "stat"
	// ModeHash verifies existence, size, and bit-for-bit MD5 against S3/CloudFront ETag.
	ModeHash Mode = "hash"
	// ModeDecode verifies existence, size, MD5/ETag, and full end-to-end pixel decoding.
	ModeDecode Mode = "decode"
)

// ParseMode validates and normalizes a verification mode string.
func ParseMode(raw string) (Mode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(ModeHash):
		return ModeHash, nil
	case string(ModeStat):
		return ModeStat, nil
	case string(ModeDecode):
		return ModeDecode, nil
	default:
		return "", fmt.Errorf("invalid --mode %q (expected stat, hash, or decode)", raw)
	}
}

// Failure reason codes recorded in reports and requeue errors.
const (
	ReasonUnsafePath           = "unsafe_path"
	ReasonMissing              = "missing"
	ReasonNotFile              = "not_a_file"
	ReasonEmptyFile            = "empty_file"
	ReasonSizeMismatch         = "size_mismatch"
	ReasonReadError            = "read_error"
	ReasonMD5Mismatch          = "md5_mismatch"
	ReasonDecodeFailed         = "decode_failed"
	ReasonDecodeFailedUnverif  = "decode_failed_unverified"
)

// DefaultMaxRequeue is the safety circuit breaker for --requeue when not explicitly overridden.
const DefaultMaxRequeue = 1000

// Options configures a pool verification run.
type Options struct {
	PoolDir          string
	BlogIDs          []int
	SourceType       string
	Mode             Mode
	Sample           int   // 0 = full scan; >0 = random sample of N completed assets
	Limit            int   // 0 = unlimited; full scan cap (mutually exclusive with Sample)
	Seed             int64 // optional RNG seed for reproducible Sample runs
	Concurrency      int
	MaxDecodeMP      int // max megapixels to full-decode in ModeDecode (0 = unlimited)
	Requeue          bool
	MaxRequeue       int // max assets --requeue may reset before tripping circuit breaker (0 = unlimited)
	ReportPath       string
	BatchSize        int
	ProgressInterval time.Duration
	ProgressFn       func(Stats)
	IssueFn          func(Issue)
}

// Issue describes one asset that failed verification.
type Issue struct {
	RemoteID string `json:"remote_id"`
	PoolRel  string `json:"pool_rel"`
	Reason   string `json:"reason"`
	Detail   string `json:"detail"`
	DBSize   int64  `json:"db_size"`
	DiskSize int64  `json:"disk_size"`
	ETag     string `json:"etag,omitempty"`
	DiskMD5  string `json:"disk_md5,omitempty"`
	MimeType string `json:"mime_type,omitempty"`
	Requeued bool   `json:"requeued"`

	destPath string // resolved local path for safe quarantine/deletion on requeue
}

// Stats summarizes a verification run (live or final).
type Stats struct {
	Mode                  Mode          `json:"mode"`
	Sample                int           `json:"sample,omitempty"`
	Limit                 int           `json:"limit,omitempty"`
	StartedAt             time.Time     `json:"started_at"`
	Elapsed               time.Duration `json:"elapsed_ns"`
	ElapsedHuman          string        `json:"elapsed"`
	Checked               int64         `json:"checked"`
	OK                    int64         `json:"ok"`
	OKUnverified          int64         `json:"ok_unverified"`
	BytesRead             int64         `json:"bytes_read"`
	MD5Matched            int64         `json:"md5_matched"`
	MD5Mismatch           int64         `json:"md5_mismatch"`
	MultipartETag         int64         `json:"multipart_etag"`
	WeakETag              int64         `json:"weak_etag"`
	MissingETag           int64         `json:"missing_etag"`
	DecodeOK              int64         `json:"decode_ok"`
	DecodeFailed          int64         `json:"decode_failed"`
	DecodeUnsupported     int64         `json:"decode_unsupported"`
	DecodeSkippedNonImage int64         `json:"decode_skipped_non_image"`
	DecodeSkippedTooLarge int64         `json:"decode_skipped_too_large"`
	Missing               int64         `json:"missing"`
	EmptyFile             int64         `json:"empty_file"`
	SizeMismatch          int64         `json:"size_mismatch"`
	NotFile               int64         `json:"not_a_file"`
	UnsafePath            int64         `json:"unsafe_path"`
	ReadError             int64         `json:"read_error"`
	Requeued              int64         `json:"requeued"`
	RequeueSkipped        int64         `json:"requeue_skipped"`
	RequeueErrors         int64         `json:"requeue_errors"`
	Interrupted           bool          `json:"interrupted,omitempty"`
}

// TransferCorruptionCount returns the count of storage/transfer failures
// (missing, empty, size mismatch, MD5 mismatch, not a file, unsafe path, or read error).
func (s Stats) TransferCorruptionCount() int64 {
	return s.Missing + s.EmptyFile + s.SizeMismatch + s.MD5Mismatch + s.NotFile + s.UnsafePath + s.ReadError
}

// TotalIssues returns all detected problems including image decode failures.
func (s Stats) TotalIssues() int64 {
	return s.TransferCorruptionCount() + s.DecodeFailed
}

// Verifier checks downloaded pool files against media.db metadata, S3 ETags,
// and (optionally) full image pixel decoders.
type Verifier struct {
	st           *store.Store
	opts         Options
	decodeBudget *pixelBudget

	checked               atomic.Int64
	ok                    atomic.Int64
	okUnverified          atomic.Int64
	bytesRead             atomic.Int64
	md5Matched            atomic.Int64
	md5Mismatch           atomic.Int64
	multipartETag         atomic.Int64
	weakETag              atomic.Int64
	missingETag           atomic.Int64
	decodeOK              atomic.Int64
	decodeFailed          atomic.Int64
	decodeUnsupported     atomic.Int64
	decodeSkippedNonImage atomic.Int64
	decodeSkippedTooLarge atomic.Int64
	missing               atomic.Int64
	emptyFile             atomic.Int64
	sizeMismatch          atomic.Int64
	notFile               atomic.Int64
	unsafePath            atomic.Int64
	readError             atomic.Int64
	requeued              atomic.Int64
	requeueSkipped        atomic.Int64
	requeueErrors         atomic.Int64
}

// New constructs a Verifier with sensible defaults.
func New(st *store.Store, opts Options) *Verifier {
	if opts.Mode == "" {
		opts.Mode = ModeHash
	}
	if opts.Concurrency <= 0 {
		if opts.Mode == ModeDecode {
			c := runtime.NumCPU()
			if c < 1 {
				c = 1
			}
			if c > 4 {
				c = 4
			}
			opts.Concurrency = c
		} else {
			c := runtime.NumCPU() * 2
			if c < 4 {
				c = 4
			}
			if c > 16 {
				c = 16
			}
			opts.Concurrency = c
		}
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = 2000
	}
	if opts.ProgressInterval <= 0 {
		opts.ProgressInterval = 5 * time.Second
	}

	// Bound total concurrent decoded pixels across all workers so progressive JPEGs
	// or 16-bit PNGs cannot spike memory even if --concurrency is raised.
	budgetPixels := int64(64_000_000)
	if opts.MaxDecodeMP > 0 && int64(opts.MaxDecodeMP)*1_000_000 > budgetPixels {
		budgetPixels = int64(opts.MaxDecodeMP) * 1_000_000
	}

	return &Verifier{
		st:           st,
		opts:         opts,
		decodeBudget: newPixelBudget(budgetPixels),
	}
}

type workResult struct {
	canceled bool
	issue    *Issue
}

// Run executes the verification pass and returns final statistics.
func (v *Verifier) Run(ctx context.Context) (Stats, error) {
	started := time.Now()

	if _, err := ParseMode(string(v.opts.Mode)); err != nil {
		return Stats{}, err
	}
	if v.opts.Sample < 0 {
		return Stats{}, fmt.Errorf("--sample must be >= 0 (got %d)", v.opts.Sample)
	}
	if v.opts.Limit < 0 {
		return Stats{}, fmt.Errorf("--limit must be >= 0 (got %d)", v.opts.Limit)
	}
	if v.opts.Sample > 0 && v.opts.Limit > 0 {
		return Stats{}, fmt.Errorf("--sample and --limit are mutually exclusive")
	}
	if v.opts.MaxDecodeMP < 0 {
		return Stats{}, fmt.Errorf("--max-decode-mp must be >= 0 (got %d)", v.opts.MaxDecodeMP)
	}
	if v.opts.MaxRequeue < 0 {
		return Stats{}, fmt.Errorf("--max-requeue must be >= 0 (got %d)", v.opts.MaxRequeue)
	}

	if err := validatePoolDir(v.opts.PoolDir, v.opts.Requeue); err != nil {
		return Stats{}, err
	}

	// Only acquire exclusive locks when mutating disk/DB via --requeue so read-only
	// verification can run freely. Take both download and pack locks in fixed order
	// so verify --requeue can never race with an active download or pack run.
	if v.opts.Requeue {
		dlLock, err := lockfile.AcquireForDB(v.st.Path(), "download")
		if err != nil {
			return Stats{}, err
		}
		defer dlLock.Release()

		packLock, err := lockfile.AcquireForDB(v.st.Path(), "pack")
		if err != nil {
			return Stats{}, err
		}
		defer packLock.Release()
	}

	var reportFile *os.File
	var reportCSV *csv.Writer
	if strings.TrimSpace(v.opts.ReportPath) != "" {
		if dir := filepath.Dir(v.opts.ReportPath); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return Stats{}, fmt.Errorf("create report dir %q: %w", dir, err)
			}
		}
		f, err := os.Create(v.opts.ReportPath)
		if err != nil {
			return Stats{}, fmt.Errorf("create report file %q: %w", v.opts.ReportPath, err)
		}
		reportFile = f
		reportCSV = csv.NewWriter(f)
		if err := reportCSV.Write([]string{
			"remote_id", "pool_rel", "reason", "detail",
			"db_size", "disk_size", "etag", "disk_md5", "mime_type", "requeued",
		}); err != nil {
			_ = f.Close()
			return Stats{}, fmt.Errorf("write report header: %w", err)
		}
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	jobsCh := make(chan store.VerifyAsset, v.opts.Concurrency*4)
	resultsCh := make(chan workResult, v.opts.Concurrency*4)

	// Periodic progress reporter.
	progDone := make(chan struct{})
	if v.opts.ProgressFn != nil {
		go func() {
			defer close(progDone)
			t := time.NewTicker(v.opts.ProgressInterval)
			defer t.Stop()
			for {
				select {
				case <-t.C:
					v.opts.ProgressFn(v.snapshot(started, false))
				case <-runCtx.Done():
					return
				}
			}
		}()
	} else {
		close(progDone)
	}

	// Dedicated collector goroutine handles CSV reporting, IssueFn callbacks, and
	// atomic quarantine -> DB commit -> delete requeue batches.
	var collectorErr error
	collectorDone := make(chan struct{})
	go func() {
		defer close(collectorDone)
		collectorErr = v.runCollector(resultsCh, reportCSV, cancelRun)
	}()

	// Worker pool.
	var wg sync.WaitGroup
	for i := 0; i < v.opts.Concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, 256*1024)
			for asset := range jobsCh {
				res := v.verifyOne(runCtx, asset, buf)
				resultsCh <- res
			}
		}()
	}

	// Producer: either random sample or full keyset-paginated scan.
	producerErr := v.produce(runCtx, jobsCh)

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
	stats := v.snapshot(started, interrupted)
	if v.opts.ProgressFn != nil {
		v.opts.ProgressFn(stats)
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

func validatePoolDir(poolDir string, requeue bool) error {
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
	if requeue {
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
			return fmt.Errorf("refusing --requeue: pool directory %q is empty (wrong working directory or unmounted volume?)", poolDir)
		}
	}
	return nil
}

func (v *Verifier) produce(ctx context.Context, jobsCh chan<- store.VerifyAsset) error {
	if v.opts.Sample > 0 {
		items, err := v.st.SampleCompletedAssets(ctx, v.opts.BlogIDs, v.opts.SourceType, v.opts.Sample, v.opts.Seed)
		if err != nil {
			return err
		}
		for _, a := range items {
			select {
			case jobsCh <- a:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}

	var cursor store.ClaimCursor
	var dispatched int
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		fetchLimit := v.opts.BatchSize
		if v.opts.Limit > 0 {
			rem := v.opts.Limit - dispatched
			if rem <= 0 {
				return nil
			}
			if fetchLimit > rem {
				fetchLimit = rem
			}
		}

		batch, err := v.st.ListCompletedAssetsBatch(ctx, v.opts.BlogIDs, v.opts.SourceType, cursor, fetchLimit)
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

func (v *Verifier) runCollector(resultsCh <-chan workResult, reportCSV *csv.Writer, cancelRun context.CancelFunc) error {
	const requeueBatchSize = 100
	pending := make([]*Issue, 0, requeueBatchSize)
	var firstErr error
	var quarantineSeq int64
	pid := os.Getpid()

	emitIssue := func(iss *Issue) error {
		if reportCSV != nil {
			if err := reportCSV.Write([]string{
				iss.RemoteID,
				iss.PoolRel,
				iss.Reason,
				iss.Detail,
				strconv.FormatInt(iss.DBSize, 10),
				strconv.FormatInt(iss.DiskSize, 10),
				iss.ETag,
				iss.DiskMD5,
				iss.MimeType,
				strconv.FormatBool(iss.Requeued),
			}); err != nil {
				return fmt.Errorf("write report row for %s: %w", iss.RemoteID, err)
			}
		}
		if v.opts.IssueFn != nil {
			v.opts.IssueFn(*iss)
		}
		return nil
	}

	type stagedItem struct {
		issue    *Issue
		origPath string
		qPath    string
	}

	restoreStaged := func(staged []stagedItem) {
		for _, s := range staged {
			if s.qPath == "" {
				continue
			}
			if err := os.Rename(s.qPath, s.origPath); err != nil && !os.IsNotExist(err) {
				v.requeueErrors.Add(1)
			}
		}
	}

	flushPending := func() error {
		if len(pending) == 0 {
			return nil
		}
		defer func() { pending = pending[:0] }()

		if v.opts.MaxRequeue > 0 && v.requeued.Load()+int64(len(pending)) > int64(v.opts.MaxRequeue) {
			for _, iss := range pending {
				iss.Detail = fmt.Sprintf("%s (requeue aborted: --max-requeue=%d limit reached)", iss.Detail, v.opts.MaxRequeue)
				_ = emitIssue(iss)
			}
			return fmt.Errorf("requeue circuit breaker tripped: corrupt/missing count exceeds --max-requeue=%d (inspect issues before raising --max-requeue)", v.opts.MaxRequeue)
		}

		requeueItems := make([]store.RequeueAsset, 0, len(pending))
		staged := make([]stagedItem, 0, len(pending))

		// Step 1: Move corrupt files to a same-directory quarantine name (atomic rename)
		// rather than deleting before SQLite commit, so any DB error or per-row skip
		// can cleanly restore the original file.
		for _, iss := range pending {
			var qPath string
			if iss.Reason != ReasonMissing && iss.destPath != "" {
				quarantineSeq++
				cand := fmt.Sprintf("%s.verify-quarantine.%d.%d", iss.destPath, pid, quarantineSeq)
				if err := os.Rename(iss.destPath, cand); err != nil {
					if !os.IsNotExist(err) {
						v.requeueErrors.Add(1)
						iss.Detail = fmt.Sprintf("%s (requeue skipped: quarantine rename failed: %v)", iss.Detail, err)
						continue
					}
				} else {
					qPath = cand
				}
			}
			requeueItems = append(requeueItems, store.RequeueAsset{
				RemoteID: iss.RemoteID,
				PoolRel:  iss.PoolRel,
				Reason:   fmt.Sprintf("%s: %s", iss.Reason, iss.Detail),
			})
			staged = append(staged, stagedItem{
				issue:    iss,
				origPath: iss.destPath,
				qPath:    qPath,
			})
		}

		// Step 2: Commit DB transition with packed-placement and shared-pool_rel guards.
		if len(requeueItems) > 0 {
			outcomes, err := v.st.RequeueCorruptAssets(requeueItems)
			if err != nil {
				restoreStaged(staged)
				for _, iss := range pending {
					_ = emitIssue(iss)
				}
				return err
			}

			// Step 3: Unlink quarantined files for committed rows; restore skipped rows.
			for i, out := range outcomes {
				s := staged[i]
				if out.Requeued {
					s.issue.Requeued = true
					v.requeued.Add(1)
					if s.qPath != "" {
						if err := os.Remove(s.qPath); err != nil && !os.IsNotExist(err) {
							v.requeueErrors.Add(1)
						}
					}
				} else {
					v.requeueSkipped.Add(1)
					if s.qPath != "" {
						if err := os.Rename(s.qPath, s.origPath); err != nil && !os.IsNotExist(err) {
							v.requeueErrors.Add(1)
						}
					}
					if out.SkipReason != "" {
						s.issue.Detail = fmt.Sprintf("%s (requeue skipped: %s)", s.issue.Detail, out.SkipReason)
					}
				}
			}
		}

		for _, iss := range pending {
			if err := emitIssue(iss); err != nil {
				return err
			}
		}
		return nil
	}

	drain := func() error {
		for range resultsCh {
		}
		return firstErr
	}

	for res := range resultsCh {
		if res.canceled || res.issue == nil {
			continue
		}
		iss := res.issue
		if v.opts.Requeue && isRequeueableReason(iss.Reason) {
			pending = append(pending, iss)
			if len(pending) >= requeueBatchSize || (v.opts.MaxRequeue > 0 && v.requeued.Load()+int64(len(pending)) > int64(v.opts.MaxRequeue)) {
				if err := flushPending(); err != nil {
					firstErr = err
					cancelRun()
					return drain()
				}
			}
			continue
		}
		if err := emitIssue(iss); err != nil {
			firstErr = err
			cancelRun()
			return drain()
		}
	}

	if err := flushPending(); err != nil {
		firstErr = err
	}
	return firstErr
}

func isRequeueableReason(reason string) bool {
	switch reason {
	case ReasonMissing, ReasonEmptyFile, ReasonSizeMismatch, ReasonMD5Mismatch:
		return true
	default:
		return false
	}
}

func (v *Verifier) verifyOne(ctx context.Context, asset store.VerifyAsset, buf []byte) workResult {
	if ctx.Err() != nil {
		return workResult{canceled: true}
	}

	destPath, err := config.SafeJoin(v.opts.PoolDir, asset.PoolRel)
	if err != nil {
		v.checked.Add(1)
		v.unsafePath.Add(1)
		return workResult{issue: &Issue{
			RemoteID: asset.RemoteID,
			PoolRel:  asset.PoolRel,
			Reason:   ReasonUnsafePath,
			Detail:   err.Error(),
			DBSize:   asset.FileSize,
			ETag:     asset.ETag,
			MimeType: asset.MimeType,
		}}
	}

	info, err := os.Stat(destPath)
	if err != nil {
		v.checked.Add(1)
		if os.IsNotExist(err) {
			v.missing.Add(1)
			return workResult{issue: &Issue{
				RemoteID: asset.RemoteID,
				PoolRel:  asset.PoolRel,
				Reason:   ReasonMissing,
				Detail:   "file not found in pool",
				DBSize:   asset.FileSize,
				ETag:     asset.ETag,
				MimeType: asset.MimeType,
				destPath: destPath,
			}}
		}
		v.readError.Add(1)
		return workResult{issue: &Issue{
			RemoteID: asset.RemoteID,
			PoolRel:  asset.PoolRel,
			Reason:   ReasonReadError,
			Detail:   fmt.Sprintf("stat failed: %v", err),
			DBSize:   asset.FileSize,
			ETag:     asset.ETag,
			MimeType: asset.MimeType,
		}}
	}

	if info.IsDir() {
		v.checked.Add(1)
		v.notFile.Add(1)
		return workResult{issue: &Issue{
			RemoteID: asset.RemoteID,
			PoolRel:  asset.PoolRel,
			Reason:   ReasonNotFile,
			Detail:   "pool path is a directory, not a regular file",
			DBSize:   asset.FileSize,
			ETag:     asset.ETag,
			MimeType: asset.MimeType,
		}}
	}

	diskSize := info.Size()
	if diskSize == 0 {
		v.checked.Add(1)
		v.emptyFile.Add(1)
		return workResult{issue: &Issue{
			RemoteID: asset.RemoteID,
			PoolRel:  asset.PoolRel,
			Reason:   ReasonEmptyFile,
			Detail:   "0-byte file on disk",
			DBSize:   asset.FileSize,
			DiskSize: 0,
			ETag:     asset.ETag,
			MimeType: asset.MimeType,
			destPath: destPath,
		}}
	}

	if asset.FileSize > 0 && diskSize != asset.FileSize {
		v.checked.Add(1)
		v.sizeMismatch.Add(1)
		return workResult{issue: &Issue{
			RemoteID: asset.RemoteID,
			PoolRel:  asset.PoolRel,
			Reason:   ReasonSizeMismatch,
			Detail:   fmt.Sprintf("disk=%d bytes != db=%d bytes", diskSize, asset.FileSize),
			DBSize:   asset.FileSize,
			DiskSize: diskSize,
			ETag:     asset.ETag,
			MimeType: asset.MimeType,
			destPath: destPath,
		}}
	}

	if v.opts.Mode == ModeStat {
		v.checked.Add(1)
		v.ok.Add(1)
		if asset.FileSize <= 0 {
			v.okUnverified.Add(1)
		}
		return workResult{}
	}

	f, err := os.Open(destPath)
	if err != nil {
		if ctx.Err() != nil {
			return workResult{canceled: true}
		}
		v.checked.Add(1)
		v.readError.Add(1)
		return workResult{issue: &Issue{
			RemoteID: asset.RemoteID,
			PoolRel:  asset.PoolRel,
			Reason:   ReasonReadError,
			Detail:   fmt.Sprintf("open failed: %v", err),
			DBSize:   asset.FileSize,
			DiskSize: diskSize,
			ETag:     asset.ETag,
			MimeType: asset.MimeType,
		}}
	}
	defer f.Close()

	hasher := md5.New()
	nRead, header, err := hashFileWithContext(ctx, f, hasher, buf)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			return workResult{canceled: true}
		}
		v.checked.Add(1)
		v.readError.Add(1)
		return workResult{issue: &Issue{
			RemoteID: asset.RemoteID,
			PoolRel:  asset.PoolRel,
			Reason:   ReasonReadError,
			Detail:   fmt.Sprintf("read failed: %v", err),
			DBSize:   asset.FileSize,
			DiskSize: diskSize,
			ETag:     asset.ETag,
			MimeType: asset.MimeType,
		}}
	}
	v.bytesRead.Add(nRead)

	if asset.FileSize > 0 && nRead != asset.FileSize {
		v.checked.Add(1)
		v.sizeMismatch.Add(1)
		return workResult{issue: &Issue{
			RemoteID: asset.RemoteID,
			PoolRel:  asset.PoolRel,
			Reason:   ReasonSizeMismatch,
			Detail:   fmt.Sprintf("read=%d bytes != db=%d bytes", nRead, asset.FileSize),
			DBSize:   asset.FileSize,
			DiskSize: nRead,
			ETag:     asset.ETag,
			MimeType: asset.MimeType,
			destPath: destPath,
		}}
	}

	diskMD5 := hex.EncodeToString(hasher.Sum(nil))
	etagKind, etagNorm := classifyETag(asset.ETag)
	md5Verified := false

	switch etagKind {
	case etagMissing:
		v.missingETag.Add(1)
	case etagWeak:
		v.weakETag.Add(1)
	case etagMultipart:
		v.multipartETag.Add(1)
	case etagMD5:
		if diskMD5 != etagNorm {
			v.checked.Add(1)
			v.md5Mismatch.Add(1)
			return workResult{issue: &Issue{
				RemoteID: asset.RemoteID,
				PoolRel:  asset.PoolRel,
				Reason:   ReasonMD5Mismatch,
				Detail:   fmt.Sprintf("md5=%s != etag=%s", diskMD5, etagNorm),
				DBSize:   asset.FileSize,
				DiskSize: nRead,
				ETag:     etagNorm,
				DiskMD5:  diskMD5,
				MimeType: asset.MimeType,
				destPath: destPath,
			}}
		}
		v.md5Matched.Add(1)
		md5Verified = true
	}

	if v.opts.Mode == ModeHash {
		v.checked.Add(1)
		v.ok.Add(1)
		if !md5Verified {
			v.okUnverified.Add(1)
		}
		return workResult{}
	}

	// ModeDecode: full end-to-end pixel decode for supported image formats.
	if !shouldDecode(asset.MimeType, header) {
		v.checked.Add(1)
		v.decodeSkippedNonImage.Add(1)
		v.ok.Add(1)
		if !md5Verified {
			v.okUnverified.Add(1)
		}
		return workResult{}
	}

	// golang.org/x/image/webp does not decode animated WebP frames (VP8X animation bit 0x02).
	if isAnimatedWebP(header) {
		v.checked.Add(1)
		v.decodeUnsupported.Add(1)
		v.ok.Add(1)
		if !md5Verified {
			v.okUnverified.Add(1)
		}
		return workResult{}
	}

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		v.checked.Add(1)
		v.readError.Add(1)
		return workResult{issue: &Issue{
			RemoteID: asset.RemoteID,
			PoolRel:  asset.PoolRel,
			Reason:   ReasonReadError,
			Detail:   fmt.Sprintf("seek failed: %v", err),
			DBSize:   asset.FileSize,
			DiskSize: nRead,
			ETag:     etagNorm,
			DiskMD5:  diskMD5,
			MimeType: asset.MimeType,
		}}
	}

	imgCfg, _, err := image.DecodeConfig(f)
	if err != nil {
		if isUnsupportedImageErr(err) {
			v.checked.Add(1)
			v.decodeUnsupported.Add(1)
			v.ok.Add(1)
			if !md5Verified {
				v.okUnverified.Add(1)
			}
			return workResult{}
		}
		return v.recordDecodeFailure(asset, etagNorm, diskMD5, nRead, md5Verified, fmt.Sprintf("decode header failed: %v", err))
	}
	if imgCfg.Width <= 0 || imgCfg.Height <= 0 {
		return v.recordDecodeFailure(asset, etagNorm, diskMD5, nRead, md5Verified, "invalid image header (zero dimensions)")
	}

	pixels := int64(imgCfg.Width) * int64(imgCfg.Height)
	if v.opts.MaxDecodeMP > 0 {
		maxPixels := int64(v.opts.MaxDecodeMP) * 1_000_000
		if pixels > maxPixels {
			v.checked.Add(1)
			v.decodeSkippedTooLarge.Add(1)
			v.ok.Add(1)
			if !md5Verified {
				v.okUnverified.Add(1)
			}
			return workResult{}
		}
	}

	acquired, err := v.decodeBudget.Acquire(ctx, pixels)
	if err != nil {
		return workResult{canceled: true}
	}
	defer v.decodeBudget.Release(acquired)

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		v.checked.Add(1)
		v.readError.Add(1)
		return workResult{issue: &Issue{
			RemoteID: asset.RemoteID,
			PoolRel:  asset.PoolRel,
			Reason:   ReasonReadError,
			Detail:   fmt.Sprintf("seek before decode failed: %v", err),
			DBSize:   asset.FileSize,
			DiskSize: nRead,
			ETag:     etagNorm,
			DiskMD5:  diskMD5,
			MimeType: asset.MimeType,
		}}
	}

	if _, _, err := image.Decode(f); err != nil {
		if isUnsupportedImageErr(err) {
			v.checked.Add(1)
			v.decodeUnsupported.Add(1)
			v.ok.Add(1)
			if !md5Verified {
				v.okUnverified.Add(1)
			}
			return workResult{}
		}
		return v.recordDecodeFailure(asset, etagNorm, diskMD5, nRead, md5Verified, fmt.Sprintf("pixel decode failed: %v", err))
	}

	v.checked.Add(1)
	v.decodeOK.Add(1)
	v.ok.Add(1)
	if !md5Verified {
		v.okUnverified.Add(1)
	}
	return workResult{}
}

func (v *Verifier) recordDecodeFailure(asset store.VerifyAsset, etag, diskMD5 string, diskSize int64, md5Verified bool, detail string) workResult {
	v.checked.Add(1)
	v.decodeFailed.Add(1)
	reason := ReasonDecodeFailed
	if !md5Verified {
		reason = ReasonDecodeFailedUnverif
	}
	return workResult{issue: &Issue{
		RemoteID: asset.RemoteID,
		PoolRel:  asset.PoolRel,
		Reason:   reason,
		Detail:   detail,
		DBSize:   asset.FileSize,
		DiskSize: diskSize,
		ETag:     etag,
		DiskMD5:  diskMD5,
		MimeType: asset.MimeType,
	}}
}

func (v *Verifier) snapshot(started time.Time, interrupted bool) Stats {
	elapsed := time.Since(started)
	return Stats{
		Mode:                  v.opts.Mode,
		Sample:                v.opts.Sample,
		Limit:                 v.opts.Limit,
		StartedAt:             started,
		Elapsed:               elapsed,
		ElapsedHuman:          elapsed.Round(time.Millisecond).String(),
		Checked:               v.checked.Load(),
		OK:                    v.ok.Load(),
		OKUnverified:          v.okUnverified.Load(),
		BytesRead:             v.bytesRead.Load(),
		MD5Matched:            v.md5Matched.Load(),
		MD5Mismatch:           v.md5Mismatch.Load(),
		MultipartETag:         v.multipartETag.Load(),
		WeakETag:              v.weakETag.Load(),
		MissingETag:           v.missingETag.Load(),
		DecodeOK:              v.decodeOK.Load(),
		DecodeFailed:          v.decodeFailed.Load(),
		DecodeUnsupported:     v.decodeUnsupported.Load(),
		DecodeSkippedNonImage: v.decodeSkippedNonImage.Load(),
		DecodeSkippedTooLarge: v.decodeSkippedTooLarge.Load(),
		Missing:               v.missing.Load(),
		EmptyFile:             v.emptyFile.Load(),
		SizeMismatch:          v.sizeMismatch.Load(),
		NotFile:               v.notFile.Load(),
		UnsafePath:            v.unsafePath.Load(),
		ReadError:             v.readError.Load(),
		Requeued:              v.requeued.Load(),
		RequeueSkipped:        v.requeueSkipped.Load(),
		RequeueErrors:         v.requeueErrors.Load(),
		Interrupted:           interrupted,
	}
}

func hashFileWithContext(ctx context.Context, r io.Reader, dst io.Writer, buf []byte) (int64, []byte, error) {
	var total int64
	header := make([]byte, 0, 32)
	for {
		if err := ctx.Err(); err != nil {
			return total, header, err
		}
		n, readErr := r.Read(buf)
		if n > 0 {
			if len(header) < 32 {
				need := 32 - len(header)
				if n < need {
					need = n
				}
				header = append(header, buf[:need]...)
			}
			if _, wErr := dst.Write(buf[:n]); wErr != nil {
				return total, header, wErr
			}
			total += int64(n)
		}
		if readErr == io.EOF {
			return total, header, nil
		}
		if readErr != nil {
			return total, header, readErr
		}
	}
}

type etagClass int

const (
	etagMissing etagClass = iota
	etagMD5
	etagWeak
	etagMultipart
)

func classifyETag(raw string) (etagClass, string) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return etagMissing, ""
	}
	if strings.HasPrefix(s, "W/") || strings.HasPrefix(s, "w/") {
		return etagWeak, s
	}
	trimmed := strings.Trim(s, `"`)
	if trimmed == "" {
		return etagMissing, ""
	}
	if isMD5Hex(trimmed) {
		return etagMD5, strings.ToLower(trimmed)
	}
	return etagMultipart, trimmed
}

func isMD5Hex(s string) bool {
	if len(s) != 32 {
		return false
	}
	for i := 0; i < 32; i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

var pngSignature = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

func shouldDecode(mimeType string, header []byte) bool {
	mime := strings.ToLower(strings.TrimSpace(strings.Split(mimeType, ";")[0]))
	switch mime {
	case "image/jpeg", "image/jpg", "image/pjpeg", "image/png", "image/x-png", "image/gif", "image/webp":
		return true
	case "", "application/octet-stream":
		return isDecodableMagic(header)
	default:
		return false
	}
}

func isDecodableMagic(header []byte) bool {
	if len(header) >= 3 && header[0] == 0xff && header[1] == 0xd8 && header[2] == 0xff {
		return true
	}
	if len(header) >= 8 && bytes.Equal(header[:8], pngSignature) {
		return true
	}
	if len(header) >= 6 && (bytes.Equal(header[:6], []byte("GIF87a")) || bytes.Equal(header[:6], []byte("GIF89a"))) {
		return true
	}
	if len(header) >= 12 && bytes.Equal(header[:4], []byte("RIFF")) && bytes.Equal(header[8:12], []byte("WEBP")) {
		return true
	}
	return false
}

// isAnimatedWebP detects WebP extended format (VP8X) files with the animation bit set.
func isAnimatedWebP(header []byte) bool {
	return len(header) >= 21 &&
		bytes.Equal(header[:4], []byte("RIFF")) &&
		bytes.Equal(header[8:12], []byte("WEBP")) &&
		bytes.Equal(header[12:16], []byte("VP8X")) &&
		(header[20]&0x02) != 0
}

func isUnsupportedImageErr(err error) bool {
	var jpgUnsup jpeg.UnsupportedError
	if errors.As(err, &jpgUnsup) {
		return true
	}
	var pngUnsup png.UnsupportedError
	if errors.As(err, &pngUnsup) {
		return true
	}
	return false
}

// pixelBudget is a context-aware weighted semaphore capping total concurrent
// decoded image pixels across all worker goroutines to prevent OOM spikes.
type pixelBudget struct {
	mu     sync.Mutex
	limit  int64
	avail  int64
	notify chan struct{}
}

func newPixelBudget(limit int64) *pixelBudget {
	if limit <= 0 {
		limit = 64_000_000
	}
	return &pixelBudget{
		limit:  limit,
		avail:  limit,
		notify: make(chan struct{}),
	}
}

func (b *pixelBudget) Acquire(ctx context.Context, cost int64) (int64, error) {
	if cost <= 0 {
		cost = 1
	}
	if cost > b.limit {
		cost = b.limit
	}
	for {
		b.mu.Lock()
		if b.avail >= cost {
			b.avail -= cost
			b.mu.Unlock()
			return cost, nil
		}
		ch := b.notify
		b.mu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
}

func (b *pixelBudget) Release(cost int64) {
	if cost <= 0 {
		return
	}
	b.mu.Lock()
	b.avail += cost
	if b.avail > b.limit {
		b.avail = b.limit
	}
	close(b.notify)
	b.notify = make(chan struct{})
	b.mu.Unlock()
}
