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
	ChunkSizeMB      int // target max zip size in MB (default 15360 = 15 GB)
	MaxFilesPerChunk int // optional cap on files per zip (0 = unlimited)
	Compression      int // 0 = zip.Store (recommended for images), >0 = zip.Deflate
	Jobs             int // number of sites to pack concurrently
	Multisite        bool
	DryRun           bool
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
	SkipReasons  map[string]int64
}

// Summary aggregates packing across all requested sites.
type Summary struct {
	Sites        []SitePackResult
	ChunksPacked int
	FilesPacked  int64
	FilesSkipped int64
	BytesPacked  int64
}

// Pack streams completed pool/ files into VIP-compliant zip chunks per site.
func Pack(ctx context.Context, st *store.Store, opts Options) (Summary, error) {
	if opts.ChunkSizeMB <= 0 {
		opts.ChunkSizeMB = 15360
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
	if !opts.DryRun {
		lock, err := lockfile.AcquireForDB(st.Path(), "pack")
		if err != nil {
			return Summary{}, err
		}
		defer lock.Release()
		if err := os.MkdirAll(opts.ZipsDir, 0o755); err != nil {
			return Summary{}, fmt.Errorf("create zips dir %q: %w", opts.ZipsDir, err)
		}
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
	placementID int64
	poolPath    string
	zipEntry    string // e.g. "uploads/sites/2/myorg/<ID>.jpg"
	size        int64
}

func packSite(ctx context.Context, st *store.Store, site config.Site, opts Options) (SitePackResult, error) {
	res := SitePackResult{
		BlogID:      site.BlogID,
		SiteSlug:    site.Slug,
		SkipReasons: make(map[string]int64),
	}

	maxChunkBytes := int64(opts.ChunkSizeMB) * 1024 * 1024
	nextSeq, err := st.NextChunkSeq(site.BlogID)
	if err != nil {
		return res, err
	}

	rawPacked, err := st.ListPackedDestRels(site.BlogID)
	if err != nil {
		return res, err
	}
	seenDest := make(map[string]bool, len(rawPacked))
	for rel := range rawPacked {
		if clean := config.SafeRelPath(rel); clean != "" {
			seenDest[clean] = true
		}
	}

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

		if opts.DryRun {
			opts.LogFn("[dry-run] would pack %s (%d files, %.2f MB)",
				chunkName, len(curEntries), float64(curBytes)/(1024*1024))
			res.ChunksPacked++
			res.FilesPacked += int64(len(curEntries))
			res.BytesPacked += curBytes
			nextSeq++
			curEntries = curEntries[:0]
			curBytes = 0
			return nil
		}

		zipBytes, err := writeZipChunk(ctx, chunkPath, curEntries, opts.Compression)
		if err != nil {
			return fmt.Errorf("write chunk %s: %w", chunkName, err)
		}

		placementIDs := make([]int64, len(curEntries))
		for i, e := range curEntries {
			placementIDs[i] = e.placementID
		}

		rec := store.ChunkRecord{
			ChunkName:  chunkName,
			BlogID:     site.BlogID,
			SiteSlug:   site.Slug,
			ChunkSeq:   nextSeq,
			FilePath:   chunkPath,
			FileCount:  len(curEntries),
			TotalBytes: curBytes,
			ZipBytes:   zipBytes,
			Status:     store.ChunkPacked,
		}
		if err := st.CommitChunk(rec, placementIDs); err != nil {
			// Remove uncommitted zip so re-run stays consistent.
			_ = os.Remove(chunkPath)
			return fmt.Errorf("commit chunk %s: %w", chunkName, err)
		}

		opts.LogFn("packed %s (%d files, %.2f MB)", chunkName, len(curEntries), float64(zipBytes)/(1024*1024))
		res.ChunksPacked++
		res.FilesPacked += int64(len(curEntries))
		res.BytesPacked += curBytes
		nextSeq++
		curEntries = curEntries[:0]
		curBytes = 0
		return nil
	}

	var afterID int64
	const pageSize = 5000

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

		for _, c := range cands {
			if c.PlacementID > afterID {
				afterID = c.PlacementID
			}
			cleanDest := config.SafeRelPath(c.DestRel)
			poolPath, safeErr := config.SafeJoin(opts.PoolDir, c.PoolRel)
			var size int64
			var skipReason string
			if cleanDest == "" {
				skipReason = "unsafe-dest-path"
			} else if safeErr != nil {
				skipReason = "unsafe-pool-path"
			} else {
				size, skipReason = opts.Validator.Validate(c.DestRel, poolPath)
			}
			if skipReason == "" && seenDest[cleanDest] {
				skipReason = "duplicate-dest"
			}
			if skipReason != "" {
				res.FilesSkipped++
				res.SkipReasons[skipReason]++
				pendingSkips = append(pendingSkips, store.SkippedPlacementUpdate{
					PlacementID: c.PlacementID,
					Reason:      skipReason,
				})
				if len(pendingSkips) >= 1000 {
					if err := flushSkips(); err != nil {
						return res, err
					}
				}
				continue
			}

			zipEntry := "uploads/" + cleanDest

			// Seal current chunk if adding this file would exceed target size or file cap.
			exceedsSize := len(curEntries) > 0 && (curBytes+size) > maxChunkBytes
			exceedsCount := opts.MaxFilesPerChunk > 0 && len(curEntries) >= opts.MaxFilesPerChunk
			if exceedsSize || exceedsCount {
				if err := flushSkips(); err != nil {
					return res, err
				}
				if err := sealChunk(); err != nil {
					return res, err
				}
			}

			seenDest[cleanDest] = true
			curEntries = append(curEntries, plannedEntry{
				placementID: c.PlacementID,
				poolPath:    poolPath,
				zipEntry:    zipEntry,
				size:        size,
			})
			curBytes += size
		}

		if len(cands) < pageSize {
			break
		}
	}

	if err := flushSkips(); err != nil {
		return res, err
	}
	if err := sealChunk(); err != nil {
		return res, err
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
