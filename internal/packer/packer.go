package packer

import (
	"archive/zip"
	"context"
	"encoding/csv"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"

	"github.com/jdeepd/arcxp-media/internal/config"
	"github.com/jdeepd/arcxp-media/internal/lockfile"
	"github.com/jdeepd/arcxp-media/internal/store"
)

// Options controls VIP zip packing.
type Options struct {
	PoolDir          string
	ZipsDir          string
	Sites            []config.Site
	ChunkSizeMB      int    // target max zip size in MB (default 15360 = 15 GB when MaxFilesPerChunk == 0; 0 = size-unlimited when MaxFilesPerChunk > 0)
	MaxFilesPerChunk int    // optional cap on files per zip (0 = unlimited)
	MaxChunks        int    // optional cap on total chunks to pack in this call (0 = unlimited)
	MaxTotalFiles    int    // optional cap on total files to pack in this call (0 = unlimited)
	Compression      int    // 0 = zip.Store (recommended for images), >0 = zip.Deflate
	Jobs             int    // number of sites to pack concurrently
	Multisite        bool
	FromPool         bool   // pull completed assets directly from assets table when placements are absent (single target site)
	DryRun           bool
	SkipLock         bool   // caller already holds the pack lock
	PoolAfterRowID   *int64 // optional cursor updated as pool-direct rows are consumed
	Validator        *Validator
	LogFn            func(format string, args ...any)
}

// SitePackResult summarizes packing for one site.
type SitePackResult struct {
	BlogID       int
	SiteSlug     string
	ChunksPacked int
	FilesPacked  int64
	FilesSkipped int64
	BytesPacked  int64
	PackedChunks []store.ChunkRecord
	SkipReasons  map[string]int64
}

// Summary aggregates packing across all requested sites.
type Summary struct {
	Sites        []SitePackResult
	PackedChunks []store.ChunkRecord
	ChunksPacked int
	FilesPacked  int64
	FilesSkipped int64
	BytesPacked  int64
}

// Pack streams completed pool/ files into VIP-compliant zip chunks per site.
func Pack(ctx context.Context, st *store.Store, opts Options) (Summary, error) {
	if opts.ChunkSizeMB < 0 {
		return Summary{}, fmt.Errorf("invalid chunk size %d MB (must be >= 0)", opts.ChunkSizeMB)
	}
	if opts.MaxFilesPerChunk < 0 {
		return Summary{}, fmt.Errorf("invalid max files per chunk %d (must be >= 0)", opts.MaxFilesPerChunk)
	}
	if opts.ChunkSizeMB == 0 && opts.MaxFilesPerChunk == 0 {
		opts.ChunkSizeMB = 15360
	}
	if opts.FromPool && len(opts.Sites) > 1 {
		return Summary{}, fmt.Errorf("--from-pool requires a single target site (use --site to select one)")
	}
	if opts.Jobs <= 0 {
		opts.Jobs = 1
	}
	if opts.Validator == nil {
		opts.Validator = NewValidator(2048, DefaultAllowExt, "", false)
	}
	if opts.LogFn == nil {
		opts.LogFn = func(string, ...any) {}
	}
	if !opts.DryRun && !opts.SkipLock {
		lock, err := lockfile.AcquireForDB(st.Path(), "pack")
		if err != nil {
			return Summary{}, err
		}
		defer lock.Release()
	}
	if !opts.DryRun {
		if err := os.MkdirAll(opts.ZipsDir, 0o755); err != nil {
			return Summary{}, fmt.Errorf("create zips dir %q: %w", opts.ZipsDir, err)
		}
	}

	// When MaxChunks or MaxTotalFiles caps are active, process sites sequentially
	// so global caps are enforced deterministically without overshooting.
	if opts.MaxChunks > 0 || opts.MaxTotalFiles > 0 || opts.Jobs == 1 || len(opts.Sites) <= 1 {
		var sum Summary
		for _, site := range opts.Sites {
			if err := ctx.Err(); err != nil {
				return sum, err
			}
			siteOpts := opts
			if opts.MaxChunks > 0 {
				rem := opts.MaxChunks - sum.ChunksPacked
				if rem <= 0 {
					break
				}
				siteOpts.MaxChunks = rem
			}
			if opts.MaxTotalFiles > 0 {
				rem := opts.MaxTotalFiles - int(sum.FilesPacked)
				if rem <= 0 {
					break
				}
				siteOpts.MaxTotalFiles = rem
			}
			res, err := packSite(ctx, st, site, siteOpts)
			sum.Sites = append(sum.Sites, res)
			sum.PackedChunks = append(sum.PackedChunks, res.PackedChunks...)
			sum.ChunksPacked += res.ChunksPacked
			sum.FilesPacked += res.FilesPacked
			sum.FilesSkipped += res.FilesSkipped
			sum.BytesPacked += res.BytesPacked
			if err != nil {
				return sum, err
			}
		}
		return sum, nil
	}

	results := make([]SitePackResult, len(opts.Sites))
	errs := make([]error, len(opts.Sites))

	sem := make(chan struct{}, opts.Jobs)
	var wg sync.WaitGroup

	for i, site := range opts.Sites {
		wg.Add(1)
		go func(idx int, s config.Site) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				errs[idx] = ctx.Err()
				return
			}
			res, err := packSite(ctx, st, s, opts)
			results[idx] = res
			errs[idx] = err
		}(i, site)
	}
	wg.Wait()

	var sum Summary
	for i, res := range results {
		sum.Sites = append(sum.Sites, res)
		sum.PackedChunks = append(sum.PackedChunks, res.PackedChunks...)
		sum.ChunksPacked += res.ChunksPacked
		sum.FilesPacked += res.FilesPacked
		sum.FilesSkipped += res.FilesSkipped
		sum.BytesPacked += res.BytesPacked
		if errs[i] != nil {
			return sum, errs[i]
		}
	}
	return sum, nil
}

type plannedEntry struct {
	placementID int64  // > 0 for existing placement; 0 for --from-pool
	remoteID    string // used when placementID == 0
	destRel     string // cleanDest (relative to uploads/)
	poolPath    string
	zipEntry    string // e.g. "uploads/sites/2/myorg/<ID>.jpg"
	size        int64
}

type candidateItem struct {
	placementID int64
	rowID       int64 // > 0 when sourced from assets table via --from-pool
	remoteID    string
	poolRel     string
	destRel     string
}

func packSite(ctx context.Context, st *store.Store, site config.Site, opts Options) (SitePackResult, error) {
	res := SitePackResult{
		BlogID:      site.BlogID,
		SiteSlug:    site.Slug,
		SkipReasons: make(map[string]int64),
	}

	var maxChunkBytes int64
	if opts.ChunkSizeMB > 0 {
		maxChunkBytes = int64(opts.ChunkSizeMB) * 1024 * 1024
	}
	nextSeq, err := st.NextChunkSeq(site.BlogID)
	if err != nil {
		return res, err
	}

	// Tracks dest_rels already added to chunks in this call; existing DB duplicates
	// are checked per page via FindPackedDestRels to avoid loading millions of paths into RAM.
	seenDest := make(map[string]bool)

	var curEntries []plannedEntry
	var curBytes int64
	var pendingSkips []store.SkippedPlacementUpdate

	flushSkips := func() error {
		if len(pendingSkips) == 0 || opts.DryRun {
			pendingSkips = pendingSkips[:0]
			return nil
		}
		if err := st.MarkPlacementsSkipped(pendingSkips); err != nil {
			return err
		}
		pendingSkips = pendingSkips[:0]
		return nil
	}

	sealChunk := func() error {
		if len(curEntries) == 0 {
			return nil
		}
		var chunkName string
		if !opts.Multisite && site.BlogID == 1 && (site.Slug == "" || site.Slug == "main") {
			chunkName = fmt.Sprintf("chunk_%04d.zip", nextSeq)
		} else {
			chunkName = fmt.Sprintf("site%02d_%s_chunk_%04d.zip", site.BlogID, site.Slug, nextSeq)
		}
		chunkPath := filepath.Join(opts.ZipsDir, chunkName)

		rec := store.ChunkRecord{
			ChunkName:  chunkName,
			BlogID:     site.BlogID,
			SiteSlug:   site.Slug,
			ChunkSeq:   nextSeq,
			FilePath:   chunkPath,
			FileCount:  len(curEntries),
			TotalBytes: curBytes,
			Status:     store.ChunkPacked,
		}

		if opts.DryRun {
			opts.LogFn("[dry-run] would pack %s (%d files, %.2f MB)",
				chunkName, len(curEntries), float64(curBytes)/(1024*1024))
			res.ChunksPacked++
			res.FilesPacked += int64(len(curEntries))
			res.BytesPacked += curBytes
			res.PackedChunks = append(res.PackedChunks, rec)
			nextSeq++
			curEntries = curEntries[:0]
			curBytes = 0
			return nil
		}

		zipBytes, err := writeZipChunk(ctx, chunkPath, curEntries, opts.Compression)
		if err != nil {
			return fmt.Errorf("write chunk %s: %w", chunkName, err)
		}
		rec.ZipBytes = zipBytes

		refs := make([]store.ChunkPlacementRef, len(curEntries))
		for i, e := range curEntries {
			refs[i] = store.ChunkPlacementRef{
				PlacementID: e.placementID,
				RemoteID:    e.remoteID,
				DestRel:     e.destRel,
			}
		}

		if err := st.CommitChunkRefs(rec, refs); err != nil {
			// Remove uncommitted zip so re-run stays consistent.
			_ = os.Remove(chunkPath)
			return fmt.Errorf("commit chunk %s: %w", chunkName, err)
		}

		opts.LogFn("packed %s (%d files, %.2f MB)", chunkName, len(curEntries), float64(zipBytes)/(1024*1024))
		res.ChunksPacked++
		res.FilesPacked += int64(len(curEntries))
		res.BytesPacked += curBytes
		res.PackedChunks = append(res.PackedChunks, rec)
		nextSeq++
		curEntries = curEntries[:0]
		curBytes = 0
		return nil
	}

	budgetReached := func() bool {
		if opts.MaxChunks > 0 && res.ChunksPacked >= opts.MaxChunks {
			return true
		}
		if opts.MaxTotalFiles > 0 && int(res.FilesPacked)+len(curEntries) >= opts.MaxTotalFiles {
			return true
		}
		return false
	}

	// processBatch validates and packs a page of candidates, returning true if the
	// caller should stop immediately because MaxChunks or MaxTotalFiles was reached.
	processBatch := func(items []candidateItem, onPoolConsumed func(rowID int64)) (bool, error) {
		if len(items) == 0 {
			return false, nil
		}

		// Batch-check existing packed dest_rels in SQLite once per page.
		rawDests := make([]string, 0, len(items))
		cleanByIdx := make([]string, len(items))
		for i, c := range items {
			clean := config.SafeRelPath(c.destRel)
			cleanByIdx[i] = clean
			if clean != "" && !seenDest[clean] {
				rawDests = append(rawDests, clean)
			}
		}
		alreadyPacked, err := st.FindPackedDestRels(site.BlogID, rawDests)
		if err != nil {
			return false, err
		}

		for i, c := range items {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			if opts.MaxChunks > 0 && res.ChunksPacked >= opts.MaxChunks {
				return true, nil
			}
			if opts.MaxTotalFiles > 0 && int(res.FilesPacked)+len(curEntries) >= opts.MaxTotalFiles {
				return true, nil
			}

			cleanDest := cleanByIdx[i]
			poolPath, safeErr := config.SafeJoin(opts.PoolDir, c.poolRel)
			var size int64
			var skipReason string
			if cleanDest == "" {
				skipReason = "unsafe-dest-path"
			} else if safeErr != nil {
				skipReason = "unsafe-pool-path"
			} else {
				size, skipReason = opts.Validator.Validate(c.destRel, poolPath)
			}
			if skipReason == "" && (seenDest[cleanDest] || alreadyPacked[cleanDest]) {
				skipReason = "duplicate-dest"
			}
			if skipReason != "" {
				res.FilesSkipped++
				res.SkipReasons[skipReason]++
				pendingSkips = append(pendingSkips, store.SkippedPlacementUpdate{
					PlacementID: c.placementID,
					RemoteID:    c.remoteID,
					BlogID:      site.BlogID,
					SiteSlug:    site.Slug,
					DestRel:     cleanDest,
					Reason:      skipReason,
				})
				if onPoolConsumed != nil && c.rowID > 0 {
					onPoolConsumed(c.rowID)
				}
				if len(pendingSkips) >= 1000 {
					if err := flushSkips(); err != nil {
						return false, err
					}
				}
				continue
			}

			zipEntry := "uploads/" + cleanDest

			// Seal current chunk BEFORE adding this file if adding it would exceed max size.
			exceedsSize := maxChunkBytes > 0 && len(curEntries) > 0 && (curBytes+size) > maxChunkBytes
			exceedsCount := opts.MaxFilesPerChunk > 0 && len(curEntries) >= opts.MaxFilesPerChunk
			if exceedsSize || exceedsCount {
				if err := flushSkips(); err != nil {
					return false, err
				}
				if err := sealChunk(); err != nil {
					return false, err
				}
				// Re-check budgets BEFORE consuming this overflowing item so the next run picks it up.
				if opts.MaxChunks > 0 && res.ChunksPacked >= opts.MaxChunks {
					return true, nil
				}
				if opts.MaxTotalFiles > 0 && int(res.FilesPacked) >= opts.MaxTotalFiles {
					return true, nil
				}
			}

			seenDest[cleanDest] = true
			curEntries = append(curEntries, plannedEntry{
				placementID: c.placementID,
				remoteID:    c.remoteID,
				destRel:     cleanDest,
				poolPath:    poolPath,
				zipEntry:    zipEntry,
				size:        size,
			})
			curBytes += size
			if onPoolConsumed != nil && c.rowID > 0 {
				onPoolConsumed(c.rowID)
			}

			// Seal immediately when the exact per-chunk or total file cap is hit so we
			// never needlessly validate/skip the next item when our budget is full.
			hitChunkFileCap := opts.MaxFilesPerChunk > 0 && len(curEntries) >= opts.MaxFilesPerChunk
			hitTotalFileCap := opts.MaxTotalFiles > 0 && int(res.FilesPacked)+len(curEntries) >= opts.MaxTotalFiles
			if hitChunkFileCap || hitTotalFileCap {
				if err := flushSkips(); err != nil {
					return false, err
				}
				if err := sealChunk(); err != nil {
					return false, err
				}
				if budgetReached() {
					return true, nil
				}
			}
		}
		return false, nil
	}

	// Phase 1: Pack existing unpacked placements for this blog.
	var afterID int64
	const pageSize = 5000
	stoppedEarly := false

	for {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		cands, err := st.ListPackCandidates(site.BlogID, afterID, pageSize)
		if err != nil {
			return res, err
		}
		if len(cands) == 0 {
			break
		}

		items := make([]candidateItem, len(cands))
		for i, c := range cands {
			if c.PlacementID > afterID {
				afterID = c.PlacementID
			}
			items[i] = candidateItem{
				placementID: c.PlacementID,
				remoteID:    c.RemoteID,
				poolRel:     c.PoolRel,
				destRel:     c.DestRel,
			}
		}
		done, err := processBatch(items, nil)
		if err != nil {
			return res, err
		}
		if done {
			stoppedEarly = true
			break
		}
		if len(cands) < pageSize {
			break
		}
	}

	// Phase 2 (optional --from-pool): pull completed assets not yet in placements.
	if opts.FromPool && !stoppedEarly {
		var afterRowID int64
		if opts.PoolAfterRowID != nil {
			afterRowID = *opts.PoolAfterRowID
		}
		const poolPageSize = 2000

		for {
			if err := ctx.Err(); err != nil {
				return res, err
			}
			fetchLimit := poolPageSize
			if opts.MaxFilesPerChunk > 0 {
				need := opts.MaxFilesPerChunk - len(curEntries)
				if need > 0 && need < fetchLimit {
					// Fetch a small cushion in case a few rows are skipped, bounded cleanly.
					if need < 64 {
						fetchLimit = need + 16
					} else {
						fetchLimit = need
					}
				}
			}
			if opts.MaxTotalFiles > 0 {
				rem := opts.MaxTotalFiles - (int(res.FilesPacked) + len(curEntries))
				if rem <= 0 {
					stoppedEarly = true
					break
				}
				if rem < fetchLimit {
					if rem < 64 {
						fetchLimit = rem + 16
					} else {
						fetchLimit = rem
					}
				}
			}

			cands, err := st.ListPoolCandidatesForBlog(site.BlogID, afterRowID, fetchLimit)
			if err != nil {
				return res, err
			}
			if len(cands) == 0 {
				break
			}

			items := make([]candidateItem, len(cands))
			for i, c := range cands {
				items[i] = candidateItem{
					rowID:    c.RowID,
					remoteID: c.RemoteID,
					poolRel:  c.PoolRel,
					destRel:  config.DestRelForBlog(site.BlogID, c.PoolRel),
				}
			}
			done, err := processBatch(items, func(consumedRowID int64) {
				if consumedRowID > afterRowID {
					afterRowID = consumedRowID
				}
				if opts.PoolAfterRowID != nil && consumedRowID > *opts.PoolAfterRowID {
					*opts.PoolAfterRowID = consumedRowID
				}
			})
			if err != nil {
				return res, err
			}
			if done {
				stoppedEarly = true
				break
			}
			if len(cands) < fetchLimit {
				break
			}
		}
	}

	if err := flushSkips(); err != nil {
		return res, err
	}
	if !stoppedEarly || len(curEntries) > 0 {
		if opts.MaxChunks == 0 || res.ChunksPacked < opts.MaxChunks {
			if err := sealChunk(); err != nil {
				return res, err
			}
		}
	}

	return res, nil
}

func writeZipChunk(ctx context.Context, finalPath string, entries []plannedEntry, compression int) (int64, error) {
	outFile, err := os.CreateTemp(filepath.Dir(finalPath), filepath.Base(finalPath)+".*.tmp")
	if err != nil {
		return 0, fmt.Errorf("create temp zip for %q: %w", finalPath, err)
	}
	tmpPath := outFile.Name()

	cleanup := func() {
		_ = outFile.Close()
		_ = os.Remove(tmpPath)
	}

	zw := zip.NewWriter(outFile)
	method := zip.Store
	if compression > 0 {
		method = zip.Deflate
	}

	buf := make([]byte, 256*1024)
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			_ = zw.Close()
			cleanup()
			return 0, err
		}

		info, err := os.Stat(e.poolPath)
		if err != nil {
			_ = zw.Close()
			cleanup()
			return 0, fmt.Errorf("stat %q: %w", e.poolPath, err)
		}
		hdr, err := zip.FileInfoHeader(info)
		if err != nil {
			_ = zw.Close()
			cleanup()
			return 0, err
		}
		hdr.Name = e.zipEntry
		hdr.Method = method

		w, err := zw.CreateHeader(hdr)
		if err != nil {
			_ = zw.Close()
			cleanup()
			return 0, fmt.Errorf("create zip header %q: %w", e.zipEntry, err)
		}

		in, err := os.Open(e.poolPath)
		if err != nil {
			_ = zw.Close()
			cleanup()
			return 0, fmt.Errorf("open %q: %w", e.poolPath, err)
		}
		_, copyErr := io.CopyBuffer(w, in, buf)
		_ = in.Close()
		if copyErr != nil {
			_ = zw.Close()
			cleanup()
			return 0, fmt.Errorf("stream %q into zip: %w", e.poolPath, copyErr)
		}
	}

	if err := zw.Close(); err != nil {
		cleanup()
		return 0, fmt.Errorf("close zip writer: %w", err)
	}
	if err := outFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return 0, fmt.Errorf("close zip file: %w", err)
	}

	_ = os.Chmod(tmpPath, 0o644)
	if err := os.Rename(tmpPath, finalPath); err != nil {
		_ = os.Remove(tmpPath)
		return 0, fmt.Errorf("rename zip to %q: %w", finalPath, err)
	}

	info, err := os.Stat(finalPath)
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// WriteSkippedCSV writes all SKIPPED:* placements to a CSV file for operator/client review.
func WriteSkippedCSV(st *store.Store, blogIDs []int, csvPath string) (int, error) {
	rows, err := st.ListSkippedPlacements(blogIDs)
	if err != nil {
		return 0, err
	}
	if dir := filepath.Dir(csvPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return 0, err
		}
	}

	f, err := os.Create(csvPath)
	if err != nil {
		return 0, fmt.Errorf("create skipped report %q: %w", csvPath, err)
	}
	defer f.Close()

	cw := csv.NewWriter(f)
	if err := cw.Write([]string{
		"blog_id", "site_slug", "wp_post_id", "remote_id", "reason", "dest_rel", "url", "mime_type", "file_size",
	}); err != nil {
		return 0, err
	}

	for _, r := range rows {
		if err := cw.Write([]string{
			strconv.Itoa(r.BlogID),
			r.SiteSlug,
			strconv.FormatInt(r.WPPostID, 10),
			r.RemoteID,
			r.Reason,
			r.DestRel,
			r.URL,
			r.MimeType,
			strconv.FormatInt(r.FileSize, 10),
		}); err != nil {
			return 0, err
		}
	}
	cw.Flush()
	return len(rows), cw.Error()
}
