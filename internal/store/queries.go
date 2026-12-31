package store

import (
	"fmt"
	"strings"
	"time"
)

// SeedItem is a single (asset + site placement) record produced by a seeder.
type SeedItem struct {
	RemoteID   string
	SourceType string // defaults to "photo"
	URL        string
	PoolRel    string
	MimeType   string
	Width      int
	Height     int
	RmtCreated string
	RmtMod     string

	BlogID   int
	SiteSlug string
	WPPostID int64  // optional; 0 if unknown
	DestRel  string // relative to /wp-content/uploads/
}

// SeedStats summarizes one UpsertSeedBatch transaction.
type SeedStats struct {
	AssetsSeen     int
	AssetsInserted int
	PlacementsSeen int
	PlacementsNew  int
}

// UpsertSeedBatch idempotently inserts or updates a batch of assets and placements
// in a single SQLite transaction. Existing asset download status and placement
// zip_chunk are NEVER overwritten or reset.
func (s *Store) UpsertSeedBatch(items []SeedItem) (SeedStats, error) {
	var stats SeedStats
	if len(items) == 0 {
		return stats, nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return stats, fmt.Errorf("begin seed tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	assetStmt, err := tx.Prepare(`
INSERT INTO assets (
    remote_id, source_type, url, pool_rel, status, mime_type, width, height, rmt_created, rmt_modified, created_at, updated_at
) VALUES (?, ?, ?, ?, 'pending', ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(remote_id) DO UPDATE SET
    source_type  = COALESCE(NULLIF(excluded.source_type, ''), assets.source_type),
    url          = COALESCE(NULLIF(excluded.url, ''), assets.url),
    pool_rel     = CASE
        WHEN assets.status IN ('pending', 'failed') AND excluded.pool_rel != ''
        THEN excluded.pool_rel
        ELSE assets.pool_rel
    END,
    mime_type    = COALESCE(NULLIF(assets.mime_type, ''), excluded.mime_type),
    width        = COALESCE(NULLIF(assets.width, 0), excluded.width),
    height       = COALESCE(NULLIF(assets.height, 0), excluded.height),
    rmt_created  = COALESCE(NULLIF(assets.rmt_created, ''), excluded.rmt_created),
    rmt_modified = CASE
        WHEN excluded.rmt_modified != '' AND (assets.rmt_modified IS NULL OR excluded.rmt_modified > assets.rmt_modified)
        THEN excluded.rmt_modified
        ELSE assets.rmt_modified
    END,
    updated_at   = excluded.updated_at
`)
	if err != nil {
		return stats, fmt.Errorf("prepare asset upsert: %w", err)
	}
	defer assetStmt.Close()

	placeStmt, err := tx.Prepare(`
INSERT INTO placements (
    remote_id, blog_id, site_slug, wp_post_id, dest_rel, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(blog_id, remote_id) DO UPDATE SET
    site_slug  = COALESCE(NULLIF(excluded.site_slug, ''), placements.site_slug),
    wp_post_id = COALESCE(NULLIF(excluded.wp_post_id, 0), placements.wp_post_id),
    dest_rel   = CASE
        WHEN (placements.zip_chunk IS NULL OR placements.zip_chunk LIKE 'SKIPPED:%') AND excluded.dest_rel != ''
        THEN excluded.dest_rel
        ELSE placements.dest_rel
    END,
    updated_at = excluded.updated_at
`)
	if err != nil {
		return stats, fmt.Errorf("prepare placement upsert: %w", err)
	}
	defer placeStmt.Close()

	checkAssetStmt, err := tx.Prepare(`SELECT 1 FROM assets WHERE remote_id = ?`)
	if err != nil {
		return stats, err
	}
	defer checkAssetStmt.Close()

	checkPlaceStmt, err := tx.Prepare(`SELECT 1 FROM placements WHERE blog_id = ? AND remote_id = ?`)
	if err != nil {
		return stats, err
	}
	defer checkPlaceStmt.Close()

	checkRewriteStmt, err := tx.Prepare(`SELECT old_pool_rel, new_pool_rel FROM asset_rewrites WHERE remote_id = ?`)
	if err != nil {
		return stats, err
	}
	defer checkRewriteStmt.Close()

	now := nowUTC()
	seenAssets := make(map[string]bool, len(items))
	type rewritePair struct {
		oldRel string
		newRel string
		found  bool
	}
	rewriteCache := make(map[string]rewritePair)

	for _, it := range items {
		srcType := it.SourceType
		if srcType == "" {
			srcType = "photo"
		}

		if !seenAssets[it.RemoteID] {
			seenAssets[it.RemoteID] = true
			stats.AssetsSeen++
			var dummy int
			existed := checkAssetStmt.QueryRow(it.RemoteID).Scan(&dummy) == nil
			if _, err := assetStmt.Exec(
				it.RemoteID, srcType, it.URL, it.PoolRel,
				nullIfEmpty(it.MimeType), nullIfZero(it.Width), nullIfZero(it.Height),
				nullIfEmpty(it.RmtCreated), nullIfEmpty(it.RmtMod),
				now, now,
			); err != nil {
				return stats, fmt.Errorf("upsert asset %s: %w", it.RemoteID, err)
			}
			if !existed {
				stats.AssetsInserted++
			}
		}

		if it.BlogID > 0 && it.DestRel != "" {
			stats.PlacementsSeen++
			destRel := it.DestRel
			rp, cached := rewriteCache[it.RemoteID]
			if !cached {
				if err := checkRewriteStmt.QueryRow(it.RemoteID).Scan(&rp.oldRel, &rp.newRel); err == nil {
					rp.found = true
				}
				rewriteCache[it.RemoteID] = rp
			}
			if rp.found {
				destRel = RewriteDestRelWithPool(destRel, rp.oldRel, rp.newRel)
			}
			var dummy int
			existed := checkPlaceStmt.QueryRow(it.BlogID, it.RemoteID).Scan(&dummy) == nil
			var wpPost any
			if it.WPPostID > 0 {
				wpPost = it.WPPostID
			}
			if _, err := placeStmt.Exec(
				it.RemoteID, it.BlogID, it.SiteSlug, wpPost, destRel, now, now,
			); err != nil {
				return stats, fmt.Errorf("upsert placement blog=%d remote=%s: %w", it.BlogID, it.RemoteID, err)
			}
			if !existed {
				stats.PlacementsNew++
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return stats, fmt.Errorf("commit seed tx: %w", err)
	}
	return stats, nil
}

// RequeueInProgress resets stale in_progress rows back to pending after a crash or Ctrl-C.
func (s *Store) RequeueInProgress() (int64, error) {
	res, err := s.db.Exec(`
UPDATE assets
SET status = 'pending', updated_at = ?
WHERE status = 'in_progress'
`, nowUTC())
	if err != nil {
		return 0, fmt.Errorf("requeue in_progress: %w", err)
	}
	return res.RowsAffected()
}

// DownloadJob is one asset claimed for download into pool/.
type DownloadJob struct {
	RemoteID   string
	SourceType string
	URL        string
	PoolRel    string
	Attempts   int
	CreatedAt  string
	PrevStatus string
}

// ClaimCursor identifies the last claimed asset in (created_at, remote_id) order
// so a single download run walks forward without re-claiming already-processed rows.
type ClaimCursor struct {
	CreatedAt string
	RemoteID  string
}

// ClaimDownloadBatch selects up to `limit` assets to download and marks them `in_progress`.
// When blogIDs is non-empty, only assets referenced by placements in those blogs are claimed.
// When cursor is non-empty, only assets strictly after (cursor.CreatedAt, cursor.RemoteID) are claimed.
func (s *Store) ClaimDownloadBatch(blogIDs []int, sourceType string, maxAttempts int, retryFailed, force bool, cursor ClaimCursor, limit int) ([]DownloadJob, error) {
	if limit <= 0 {
		limit = 200
	}

	q, args := buildClaimQuery(blogIDs, sourceType, maxAttempts, retryFailed, force, cursor, limit)

	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("begin claim tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("query claim batch: %w", err)
	}

	var jobs []DownloadJob
	for rows.Next() {
		var j DownloadJob
		if err := rows.Scan(&j.RemoteID, &j.SourceType, &j.URL, &j.PoolRel, &j.Attempts, &j.CreatedAt, &j.PrevStatus); err != nil {
			rows.Close()
			return nil, err
		}
		jobs = append(jobs, j)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(jobs) == 0 {
		return nil, nil
	}

	updStmt, err := tx.Prepare(`UPDATE assets SET status = 'in_progress', updated_at = ? WHERE remote_id = ?`)
	if err != nil {
		return nil, err
	}
	defer updStmt.Close()

	now := nowUTC()
	for _, j := range jobs {
		if _, err := updStmt.Exec(now, j.RemoteID); err != nil {
			return nil, fmt.Errorf("mark in_progress %s: %w", j.RemoteID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit claim tx: %w", err)
	}
	return jobs, nil
}

// buildClaimQuery builds an index-backed SQLite query ordered by (created_at, remote_id):
//   - Normal pending: single index range scan on idx_assets_(type_)status_order (no temp B-tree).
//   - Force: scans idx_assets_order in order (+a.status prevents multi-range IN sort).
//   - RetryFailed: bounded UNION ALL of two index range scans (pending + failed<maxAttempts),
//     each capped at LIMIT so the outer merge sorts at most 2*LIMIT rows instead of the whole table.
func buildClaimQuery(blogIDs []int, sourceType string, maxAttempts int, retryFailed, force bool, cursor ClaimCursor, limit int) (string, []any) {
	commonFilters := func() ([]string, []any) {
		var w []string
		var a []any
		if sourceType != "" {
			w = append(w, `a.source_type = ?`)
			a = append(a, sourceType)
		}
		if cursor.CreatedAt != "" || cursor.RemoteID != "" {
			w = append(w, `(a.created_at, a.remote_id) > (?, ?)`)
			a = append(a, cursor.CreatedAt, cursor.RemoteID)
		}
		if len(blogIDs) > 0 {
			w = append(w, fmt.Sprintf(
				`EXISTS (SELECT 1 FROM placements p WHERE p.remote_id = a.remote_id AND p.blog_id IN (%s))`,
				placeholders(len(blogIDs)),
			))
			a = append(a, intArgs(blogIDs)...)
		}
		return w, a
	}

	switch {
	case force:
		// Use +a.status so SQLite walks idx_assets_order (created_at, remote_id) directly
		// without a TEMP B-TREE sort across all 3 statuses.
		where, args := commonFilters()
		where = append([]string{`+a.status IN ('pending', 'failed', 'completed')`}, where...)
		q := fmt.Sprintf(`
SELECT a.remote_id, a.source_type, a.url, a.pool_rel, a.attempts, a.created_at, a.status
FROM assets a
WHERE %s
ORDER BY a.created_at ASC, a.remote_id ASC
LIMIT ?
`, strings.Join(where, " AND "))
		args = append(args, limit)
		return q, args

	case retryFailed:
		// Streaming MERGE (UNION ALL) of two index range scans on idx_assets_(type_)status_order:
		// SQLite merges both sorted index streams directly and stops at LIMIT with zero TEMP B-TREE.
		w1, a1 := commonFilters()
		w1 = append([]string{`a.status = 'pending'`}, w1...)

		w2, a2 := commonFilters()
		w2 = append([]string{`a.status = 'failed'`, `a.attempts < ?`}, w2...)
		a2 = append([]any{maxAttempts}, a2...)

		q := fmt.Sprintf(`
SELECT a.remote_id, a.source_type, a.url, a.pool_rel, a.attempts, a.created_at, a.status
FROM assets a
WHERE %s
UNION ALL
SELECT a.remote_id, a.source_type, a.url, a.pool_rel, a.attempts, a.created_at, a.status
FROM assets a
WHERE %s
ORDER BY 6 ASC, 1 ASC
LIMIT ?
`, strings.Join(w1, " AND "), strings.Join(w2, " AND "))
		args := append(a1, a2...)
		args = append(args, limit)
		return q, args

	default:
		where, args := commonFilters()
		where = append([]string{`a.status = 'pending'`}, where...)
		q := fmt.Sprintf(`
SELECT a.remote_id, a.source_type, a.url, a.pool_rel, a.attempts, a.created_at, a.status
FROM assets a
WHERE %s
ORDER BY a.created_at ASC, a.remote_id ASC
LIMIT ?
`, strings.Join(where, " AND "))
		args = append(args, limit)
		return q, args
	}
}

// DownloadResult records the outcome of downloading one asset.
type DownloadResult struct {
	RemoteID      string
	Status        string // completed | failed | pending (re-queued on shutdown)
	HTTPStatus    int
	FileSize      int64
	Width         int
	Height        int
	MimeType      string
	ETag          string
	ErrMsg        string
	IncAttempt    bool
	RestoreStatus bool // only restore status + updated_at without touching file_size/error/attempts
}

// ApplyDownloadResults persists a batch of completed/failed downloads in one transaction.
func (s *Store) ApplyDownloadResults(results []DownloadResult) error {
	if len(results) == 0 {
		return nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin result tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmtCompleted, err := tx.Prepare(`
UPDATE assets
SET status = 'completed',
    attempts = attempts + ?,
    http_status = COALESCE(NULLIF(?, 0), http_status),
    file_size = CASE WHEN ? > 0 THEN ? ELSE file_size END,
    width = CASE WHEN ? > 0 THEN ? ELSE width END,
    height = CASE WHEN ? > 0 THEN ? ELSE height END,
    mime_type = COALESCE(NULLIF(?, ''), mime_type),
    etag = COALESCE(NULLIF(?, ''), etag),
    error = NULL,
    downloaded_at = ?,
    updated_at = ?
WHERE remote_id = ?
`)
	if err != nil {
		return err
	}
	defer stmtCompleted.Close()

	stmtFailed, err := tx.Prepare(`
UPDATE assets
SET status = ?,
    attempts = attempts + ?,
    http_status = COALESCE(NULLIF(?, 0), http_status),
    error = ?,
    updated_at = ?
WHERE remote_id = ?
`)
	if err != nil {
		return err
	}
	defer stmtFailed.Close()

	stmtRestore, err := tx.Prepare(`
UPDATE assets
SET status = ?,
    updated_at = ?
WHERE remote_id = ?
`)
	if err != nil {
		return err
	}
	defer stmtRestore.Close()

	now := nowUTC()
	for _, r := range results {
		if r.RestoreStatus {
			st := r.Status
			if st == "" {
				st = AssetPending
			}
			if _, err := stmtRestore.Exec(st, now, r.RemoteID); err != nil {
				return fmt.Errorf("restore %s %s: %w", st, r.RemoteID, err)
			}
			continue
		}
		inc := 0
		if r.IncAttempt {
			inc = 1
		}
		if r.Status == AssetCompleted {
			if _, err := stmtCompleted.Exec(
				inc, r.HTTPStatus, r.FileSize, r.FileSize,
				r.Width, r.Width, r.Height, r.Height,
				r.MimeType, r.ETag, now, now, r.RemoteID,
			); err != nil {
				return fmt.Errorf("update completed %s: %w", r.RemoteID, err)
			}
		} else {
			if _, err := stmtFailed.Exec(
				r.Status, inc, r.HTTPStatus, nullIfEmpty(r.ErrMsg), now, r.RemoteID,
			); err != nil {
				return fmt.Errorf("update %s %s: %w", r.Status, r.RemoteID, err)
			}
		}
	}

	return tx.Commit()
}

// PackCandidate is an unpacked placement whose underlying asset is completed.
type PackCandidate struct {
	PlacementID int64
	RemoteID    string
	BlogID      int
	SiteSlug    string
	PoolRel     string
	DestRel     string
	FileSize    int64
}

// PoolCandidate is a completed asset not yet present in placements for a blog.
type PoolCandidate struct {
	RowID    int64
	RemoteID string
	PoolRel  string
	FileSize int64
}

// ListPoolCandidatesForBlog returns completed assets (ordered by rowid) that do
// not yet have a placement row for blogID.
func (s *Store) ListPoolCandidatesForBlog(blogID int, afterRowID int64, limit int) ([]PoolCandidate, error) {
	if limit <= 0 {
		limit = 2000
	}
	rows, err := s.db.Query(`
SELECT a.rowid, a.remote_id, a.pool_rel, COALESCE(a.file_size, 0)
FROM assets a
WHERE a.rowid > ?
  AND a.status = 'completed'
  AND NOT EXISTS (
    SELECT 1 FROM placements p
    WHERE p.blog_id = ? AND p.remote_id = a.remote_id
  )
ORDER BY a.rowid ASC
LIMIT ?
`, afterRowID, blogID, limit)
	if err != nil {
		return nil, fmt.Errorf("list pool candidates blog=%d: %w", blogID, err)
	}
	defer rows.Close()

	var out []PoolCandidate
	for rows.Next() {
		var c PoolCandidate
		if err := rows.Scan(&c.RowID, &c.RemoteID, &c.PoolRel, &c.FileSize); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// FindPackedDestRels checks which dest_rel values in destRels are already packed
// into a non-skipped zip chunk for blogID. Uses idx_placements_dest_rel in
// bounded batches so memory usage stays small even at millions of placements.
func (s *Store) FindPackedDestRels(blogID int, destRels []string) (map[string]bool, error) {
	out := make(map[string]bool)
	if len(destRels) == 0 {
		return out, nil
	}

	const batchSize = 500
	for start := 0; start < len(destRels); start += batchSize {
		end := start + batchSize
		if end > len(destRels) {
			end = len(destRels)
		}
		batch := destRels[start:end]
		args := make([]any, 0, len(batch)+1)
		args = append(args, blogID)
		for _, rel := range batch {
			args = append(args, rel)
		}
		q := fmt.Sprintf(`
SELECT dest_rel
FROM placements
WHERE blog_id = ?
  AND dest_rel IN (%s)
  AND zip_chunk IS NOT NULL
  AND zip_chunk NOT LIKE 'SKIPPED:%%'
`, placeholders(len(batch)))
		rows, err := s.db.Query(q, args...)
		if err != nil {
			return nil, fmt.Errorf("find packed dest_rels blog=%d: %w", blogID, err)
		}
		for rows.Next() {
			var rel string
			if err := rows.Scan(&rel); err != nil {
				rows.Close()
				return nil, err
			}
			out[rel] = true
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ListChunkDestRels returns up to limit non-skipped dest_rel paths belonging to
// chunkName on blogID (evenly sampled across the chunk when it has more than limit files).
func (s *Store) ListChunkDestRels(blogID int, chunkName string, limit int) ([]string, error) {
	rows, err := s.db.Query(`
SELECT dest_rel
FROM placements
WHERE blog_id = ?
  AND zip_chunk = ?
ORDER BY id ASC
`, blogID, chunkName)
	if err != nil {
		return nil, fmt.Errorf("list chunk dest_rels %s: %w", chunkName, err)
	}
	defer rows.Close()

	var all []string
	for rows.Next() {
		var rel string
		if err := rows.Scan(&rel); err != nil {
			return nil, err
		}
		all = append(all, rel)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if limit <= 0 || len(all) <= limit {
		return all, nil
	}
	if limit == 1 {
		return []string{all[0]}, nil
	}
	// Evenly pick limit items spanning first through last entry.
	out := make([]string, 0, limit)
	for i := 0; i < limit; i++ {
		idx := i * (len(all) - 1) / (limit - 1)
		out = append(out, all[idx])
	}
	return out, nil
}

// ListPackCandidates returns unpacked placements for blogID whose assets are downloaded.
func (s *Store) ListPackCandidates(blogID int, afterPlacementID int64, limit int) ([]PackCandidate, error) {
	if limit <= 0 {
		limit = 10000
	}
	rows, err := s.db.Query(`
SELECT p.id, p.remote_id, p.blog_id, p.site_slug, a.pool_rel, p.dest_rel, COALESCE(a.file_size, 0)
FROM placements p
INNER JOIN assets a ON a.remote_id = p.remote_id
WHERE p.blog_id = ?
  AND p.zip_chunk IS NULL
  AND a.status = 'completed'
  AND p.id > ?
ORDER BY p.id ASC
LIMIT ?
`, blogID, afterPlacementID, limit)
	if err != nil {
		return nil, fmt.Errorf("list pack candidates blog=%d: %w", blogID, err)
	}
	defer rows.Close()

	var out []PackCandidate
	for rows.Next() {
		var c PackCandidate
		if err := rows.Scan(&c.PlacementID, &c.RemoteID, &c.BlogID, &c.SiteSlug, &c.PoolRel, &c.DestRel, &c.FileSize); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ListPackedDestRels returns the set of dest_rel paths already packed into a
// non-skipped zip chunk for blogID so duplicate dest_rel placements are never
// packed across chunks.
func (s *Store) ListPackedDestRels(blogID int) (map[string]bool, error) {
	rows, err := s.db.Query(`
SELECT dest_rel
FROM placements
WHERE blog_id = ?
  AND zip_chunk IS NOT NULL
  AND zip_chunk NOT LIKE 'SKIPPED:%'
`, blogID)
	if err != nil {
		return nil, fmt.Errorf("list packed dest_rels blog=%d: %w", blogID, err)
	}
	defer rows.Close()

	out := make(map[string]bool)
	for rows.Next() {
		var rel string
		if err := rows.Scan(&rel); err != nil {
			return nil, err
		}
		out[rel] = true
	}
	return out, rows.Err()
}

// NextChunkSeq returns the next monotonically increasing chunk number for blogID.
func (s *Store) NextChunkSeq(blogID int) (int, error) {
	var maxSeq int
	if err := s.db.QueryRow(`SELECT COALESCE(MAX(chunk_seq), 0) FROM chunks WHERE blog_id = ?`, blogID).Scan(&maxSeq); err != nil {
		return 0, fmt.Errorf("max chunk_seq blog=%d: %w", blogID, err)
	}
	return maxSeq + 1, nil
}

// ChunkRecord tracks one sealed zip archive.
type ChunkRecord struct {
	ChunkName  string
	BlogID     int
	SiteSlug   string
	ChunkSeq   int
	FilePath   string
	FileCount  int
	TotalBytes int64
	ZipBytes   int64
	Status     string
	Attempts   int
	Error      string
	VIPLogPath string
	PackedAt   string
	ImportedAt string
}

// ChunkPlacementRef identifies a placement included in a sealed chunk.
// When PlacementID > 0, the existing placement row is updated; when PlacementID == 0
// (pool-direct packing), the placement row is inserted atomically with zip_chunk set.
type ChunkPlacementRef struct {
	PlacementID int64
	RemoteID    string
	DestRel     string
}

// CommitChunk atomically inserts a packed chunk and marks all included placements.
func (s *Store) CommitChunk(c ChunkRecord, placementIDs []int64) error {
	refs := make([]ChunkPlacementRef, len(placementIDs))
	for i, id := range placementIDs {
		refs[i] = ChunkPlacementRef{PlacementID: id}
	}
	return s.CommitChunkRefs(c, refs)
}

// CommitChunkRefs atomically inserts a packed chunk and updates or inserts all included placements.
func (s *Store) CommitChunkRefs(c ChunkRecord, refs []ChunkPlacementRef) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin commit chunk tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	now := nowUTC()
	if c.PackedAt == "" {
		c.PackedAt = now
	}
	if c.Status == "" {
		c.Status = ChunkPacked
	}

	if _, err := tx.Exec(`
INSERT INTO chunks (
    chunk_name, blog_id, site_slug, chunk_seq, file_path, file_count, total_bytes, zip_bytes,
    status, attempts, packed_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?)
`, c.ChunkName, c.BlogID, c.SiteSlug, c.ChunkSeq, c.FilePath, c.FileCount, c.TotalBytes, c.ZipBytes, c.Status, c.PackedAt, now); err != nil {
		return fmt.Errorf("insert chunk %s: %w", c.ChunkName, err)
	}

	updStmt, err := tx.Prepare(`UPDATE placements SET zip_chunk = ?, updated_at = ? WHERE id = ?`)
	if err != nil {
		return err
	}
	defer updStmt.Close()

	insStmt, err := tx.Prepare(`
INSERT INTO placements (
    remote_id, blog_id, site_slug, dest_rel, zip_chunk, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(blog_id, remote_id) DO UPDATE SET
    dest_rel   = excluded.dest_rel,
    zip_chunk  = excluded.zip_chunk,
    updated_at = excluded.updated_at
WHERE placements.zip_chunk IS NULL
`)
	if err != nil {
		return err
	}
	defer insStmt.Close()

	for _, ref := range refs {
		if ref.PlacementID > 0 {
			if _, err := updStmt.Exec(c.ChunkName, now, ref.PlacementID); err != nil {
				return fmt.Errorf("mark placement %d chunk %s: %w", ref.PlacementID, c.ChunkName, err)
			}
			continue
		}
		if _, err := insStmt.Exec(ref.RemoteID, c.BlogID, c.SiteSlug, ref.DestRel, c.ChunkName, now, now); err != nil {
			return fmt.Errorf("insert pool placement %s chunk %s: %w", ref.RemoteID, c.ChunkName, err)
		}
	}

	return tx.Commit()
}

// SkippedPlacementUpdate pairs a placement ID (or pool-direct remote_id/dest_rel)
// with its SKIPPED:<reason> code.
type SkippedPlacementUpdate struct {
	PlacementID int64
	RemoteID    string // used when PlacementID == 0 (pool-direct skip)
	BlogID      int    // used when PlacementID == 0
	SiteSlug    string // used when PlacementID == 0
	DestRel     string // used when PlacementID == 0
	Reason      string // without "SKIPPED:" prefix, e.g. "disallowed-ext:.jfif"
}

// MarkPlacementsSkipped records VIP compliance rejections in one transaction.
func (s *Store) MarkPlacementsSkipped(skips []SkippedPlacementUpdate) error {
	if len(skips) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	updStmt, err := tx.Prepare(`UPDATE placements SET zip_chunk = ?, updated_at = ? WHERE id = ?`)
	if err != nil {
		return err
	}
	defer updStmt.Close()

	insStmt, err := tx.Prepare(`
INSERT INTO placements (
    remote_id, blog_id, site_slug, dest_rel, zip_chunk, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(blog_id, remote_id) DO NOTHING
`)
	if err != nil {
		return err
	}
	defer insStmt.Close()

	now := nowUTC()
	for _, sk := range skips {
		val := sk.Reason
		if !strings.HasPrefix(val, "SKIPPED:") {
			val = "SKIPPED:" + val
		}
		if sk.PlacementID > 0 {
			if _, err := updStmt.Exec(val, now, sk.PlacementID); err != nil {
				return fmt.Errorf("mark skipped placement %d: %w", sk.PlacementID, err)
			}
			continue
		}
		if _, err := insStmt.Exec(sk.RemoteID, sk.BlogID, sk.SiteSlug, sk.DestRel, val, now, now); err != nil {
			return fmt.Errorf("insert skipped pool placement %s: %w", sk.RemoteID, err)
		}
	}
	return tx.Commit()
}

// SkippedReportRow is exported for operator/client review of rejected files.
type SkippedReportRow struct {
	BlogID   int
	SiteSlug string
	WPPostID int64
	RemoteID string
	Reason   string
	DestRel  string
	URL      string
	MimeType string
	FileSize int64
}

// ListSkippedPlacements returns all placements marked SKIPPED:* for optional blogIDs.
func (s *Store) ListSkippedPlacements(blogIDs []int) ([]SkippedReportRow, error) {
	q := `
SELECT p.blog_id, p.site_slug, COALESCE(p.wp_post_id, 0), p.remote_id,
       p.zip_chunk, p.dest_rel, a.url, COALESCE(a.mime_type, ''), COALESCE(a.file_size, 0)
FROM placements p
INNER JOIN assets a ON a.remote_id = p.remote_id
WHERE p.zip_chunk LIKE 'SKIPPED:%'`
	var args []any
	if len(blogIDs) > 0 {
		q += fmt.Sprintf(` AND p.blog_id IN (%s)`, placeholders(len(blogIDs)))
		args = append(args, intArgs(blogIDs)...)
	}
	q += ` ORDER BY p.blog_id ASC, p.zip_chunk ASC, p.id ASC`

	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("list skipped placements: %w", err)
	}
	defer rows.Close()

	var out []SkippedReportRow
	for rows.Next() {
		var r SkippedReportRow
		if err := rows.Scan(&r.BlogID, &r.SiteSlug, &r.WPPostID, &r.RemoteID, &r.Reason, &r.DestRel, &r.URL, &r.MimeType, &r.FileSize); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListChunksForImport returns chunks eligible for VIP media import.
func (s *Store) ListChunksForImport(blogIDs []int, chunkName string, retryFailed bool) ([]ChunkRecord, error) {
	var where []string
	var args []any

	if chunkName != "" {
		where = append(where, `chunk_name = ?`)
		args = append(args, chunkName)
	} else if retryFailed {
		where = append(where, `status IN ('packed', 'failed', 'importing')`)
	} else {
		where = append(where, `status = 'packed'`)
	}

	if len(blogIDs) > 0 {
		where = append(where, fmt.Sprintf(`blog_id IN (%s)`, placeholders(len(blogIDs))))
		args = append(args, intArgs(blogIDs)...)
	}

	q := fmt.Sprintf(`
SELECT chunk_name, blog_id, site_slug, chunk_seq, file_path, file_count, total_bytes, zip_bytes,
       status, attempts, COALESCE(error, ''), COALESCE(vip_log_path, ''), packed_at, COALESCE(imported_at, '')
FROM chunks
WHERE %s
ORDER BY blog_id ASC, chunk_seq ASC
`, strings.Join(where, " AND "))

	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("list chunks for import: %w", err)
	}
	defer rows.Close()

	var out []ChunkRecord
	for rows.Next() {
		var c ChunkRecord
		if err := rows.Scan(
			&c.ChunkName, &c.BlogID, &c.SiteSlug, &c.ChunkSeq, &c.FilePath,
			&c.FileCount, &c.TotalBytes, &c.ZipBytes, &c.Status, &c.Attempts,
			&c.Error, &c.VIPLogPath, &c.PackedAt, &c.ImportedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// UpdateChunkStatus transitions a chunk's import status.
func (s *Store) UpdateChunkStatus(chunkName, status string, incAttempt bool, errMsg, vipLogPath string) error {
	now := nowUTC()
	inc := 0
	if incAttempt {
		inc = 1
	}

	if status == ChunkImported {
		_, err := s.db.Exec(`
UPDATE chunks
SET status = 'imported',
    attempts = attempts + ?,
    error = ?,
    vip_log_path = COALESCE(NULLIF(?, ''), vip_log_path),
    imported_at = ?,
    updated_at = ?
WHERE chunk_name = ?
`, inc, nullIfEmpty(errMsg), vipLogPath, now, now, chunkName)
		return err
	}

	_, err := s.db.Exec(`
UPDATE chunks
SET status = ?,
    attempts = attempts + ?,
    error = ?,
    vip_log_path = COALESCE(NULLIF(?, ''), vip_log_path),
    updated_at = ?
WHERE chunk_name = ?
`, status, inc, nullIfEmpty(errMsg), vipLogPath, now, chunkName)
	return err
}

// MarkChunkPlacementsImportFailed atomically marks specific placements inside
// chunkName as SKIPPED:vip-import-error so export-backfill never clears stubs
// for files that failed during VIP media import.
//
// If requireAllMatched is true and not every unique destRel matched a placement
// in chunkName (or matchedPaths < minExpected), the transaction is rolled back
// with zero mutations so the caller can fail closed cleanly.
func (s *Store) MarkChunkPlacementsImportFailed(chunkName string, destRels []string, minExpected int, requireAllMatched bool) (matchedPaths int, rowsUpdated int64, committed bool, err error) {
	seen := make(map[string]bool, len(destRels))
	unique := make([]string, 0, len(destRels))
	for _, rel := range destRels {
		rel = strings.TrimSpace(rel)
		if rel == "" || seen[rel] {
			continue
		}
		seen[rel] = true
		unique = append(unique, rel)
	}
	if len(unique) == 0 {
		return 0, 0, false, nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return 0, 0, false, fmt.Errorf("begin mark import failed tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.Prepare(`
UPDATE placements
SET zip_chunk = 'SKIPPED:vip-import-error',
    updated_at = ?
WHERE zip_chunk = ? AND dest_rel = ?
`)
	if err != nil {
		return 0, 0, false, err
	}
	defer stmt.Close()

	now := nowUTC()
	for _, rel := range unique {
		res, execErr := stmt.Exec(now, chunkName, rel)
		if execErr != nil {
			return 0, 0, false, fmt.Errorf("mark import failed placement %q in %s: %w", rel, chunkName, execErr)
		}
		n, _ := res.RowsAffected()
		if n > 0 {
			matchedPaths++
			rowsUpdated += n
		}
	}

	if requireAllMatched && (matchedPaths != len(unique) || (minExpected > 0 && matchedPaths < minExpected)) {
		return matchedPaths, 0, false, nil
	}

	if err := tx.Commit(); err != nil {
		return 0, 0, false, fmt.Errorf("commit mark import failed tx: %w", err)
	}
	return matchedPaths, rowsUpdated, true, nil
}

// BackfillRow is one imported placement exported for WordPress stub cleanup.
type BackfillRow struct {
	BlogID     int    `json:"blog_id"`
	SiteSlug   string `json:"site_slug"`
	WPPostID   int64  `json:"wp_post_id,omitempty"`
	RemoteID   string `json:"remote_id"`
	DestRel    string `json:"dest_rel"`
	FileSize   int64  `json:"file_size"`
	Width      int    `json:"width,omitempty"`
	Height     int    `json:"height,omitempty"`
	MimeType   string `json:"mime_type,omitempty"`
	ChunkName  string `json:"chunk_name"`
	ImportedAt string `json:"imported_at"`
}

// NormalizeSinceUTC parses an RFC3339/RFC3339Nano or YYYY-MM-DD timestamp and
// returns its canonical UTC RFC3339 representation for comparing against chunks.imported_at.
func NormalizeSinceUTC(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if len(s) == 10 {
		if t, err := time.Parse("2006-01-02", s); err == nil {
			return t.UTC().Format(time.RFC3339), nil
		}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			u := t.UTC()
			if u.Nanosecond() > 0 {
				// chunks.imported_at has second precision; round fractional --since up so
				// timestamps strictly before the fractional instant are excluded.
				u = u.Truncate(time.Second).Add(time.Second)
			}
			return u.Format(time.RFC3339), nil
		}
	}
	return "", fmt.Errorf("invalid --since timestamp %q (expected RFC3339 or YYYY-MM-DD)", raw)
}

// StreamBackfillRows invokes fn for every placement whose chunk has been imported.
func (s *Store) StreamBackfillRows(blogIDs []int, since string, fn func(BackfillRow) error) (int64, error) {
	normSince, err := NormalizeSinceUTC(since)
	if err != nil {
		return 0, err
	}

	q := `
SELECT p.blog_id, p.site_slug, COALESCE(p.wp_post_id, 0), p.remote_id, p.dest_rel,
       COALESCE(a.file_size, 0), COALESCE(a.width, 0), COALESCE(a.height, 0),
       COALESCE(a.mime_type, ''), c.chunk_name, COALESCE(c.imported_at, '')
FROM placements p
INNER JOIN assets a ON a.remote_id = p.remote_id
INNER JOIN chunks c ON c.chunk_name = p.zip_chunk
WHERE c.status IN ('imported', 'deleted')`
	var args []any

	if len(blogIDs) > 0 {
		q += fmt.Sprintf(` AND p.blog_id IN (%s)`, placeholders(len(blogIDs)))
		args = append(args, intArgs(blogIDs)...)
	}
	if normSince != "" {
		q += ` AND c.imported_at >= ?`
		args = append(args, normSince)
	}
	q += ` ORDER BY p.blog_id ASC, p.id ASC`

	rows, err := s.db.Query(q, args...)
	if err != nil {
		return 0, fmt.Errorf("query backfill rows: %w", err)
	}
	defer rows.Close()

	var n int64
	for rows.Next() {
		var r BackfillRow
		if err := rows.Scan(
			&r.BlogID, &r.SiteSlug, &r.WPPostID, &r.RemoteID, &r.DestRel,
			&r.FileSize, &r.Width, &r.Height, &r.MimeType, &r.ChunkName, &r.ImportedAt,
		); err != nil {
			return n, err
		}
		if err := fn(r); err != nil {
			return n, err
		}
		n++
	}
	return n, rows.Err()
}

// SiteStatus holds aggregated metrics for one blog.
type SiteStatus struct {
	BlogID           int    `json:"blog_id"`
	SiteSlug         string `json:"site_slug"`
	PlacementsTotal  int64  `json:"placements_total"`
	AssetsPending    int64  `json:"assets_pending"`
	AssetsCompleted  int64  `json:"assets_completed"`
	AssetsFailed     int64  `json:"assets_failed"`
	PlacementsReady  int64  `json:"placements_ready_to_pack"`
	PlacementsPacked int64  `json:"placements_packed"`
	PlacementsSkip   int64  `json:"placements_skipped"`
	ChunksPacked     int64  `json:"chunks_packed"`
	ChunksImported   int64  `json:"chunks_imported"`
	ChunksFailed     int64  `json:"chunks_failed"`
	TotalBytes       int64  `json:"total_bytes"`
}

// SkipCount groups skipped placements by reason.
type SkipCount struct {
	Reason string `json:"reason"`
	Count  int64  `json:"count"`
}

// StatusSummary is the full operator dashboard snapshot.
type StatusSummary struct {
	UniqueAssetsTotal     int64        `json:"unique_assets_total"`
	UniqueAssetsPending   int64        `json:"unique_assets_pending"`
	UniqueAssetsInProg    int64        `json:"unique_assets_in_progress"`
	UniqueAssetsCompleted int64        `json:"unique_assets_completed"`
	UniqueAssetsFailed    int64        `json:"unique_assets_failed"`
	UniqueAssetsRewritten int64        `json:"unique_assets_rewritten,omitempty"`
	PoolBytes             int64        `json:"pool_bytes"`
	Sites                 []SiteStatus `json:"sites"`
	SkippedReasons        []SkipCount  `json:"skipped_reasons"`
}

// GetStatus aggregates global asset counts, per-site placement/chunk stats, and skip reasons.
func (s *Store) GetStatus(blogIDs []int) (StatusSummary, error) {
	var sum StatusSummary

	// Global unique asset breakdown (scoped to blogIDs if specified).
	assetQ := `
SELECT
  COUNT(*),
  COALESCE(SUM(CASE WHEN status = 'pending' THEN 1 ELSE 0 END), 0),
  COALESCE(SUM(CASE WHEN status = 'in_progress' THEN 1 ELSE 0 END), 0),
  COALESCE(SUM(CASE WHEN status = 'completed' THEN 1 ELSE 0 END), 0),
  COALESCE(SUM(CASE WHEN status = 'failed' THEN 1 ELSE 0 END), 0),
  COALESCE(SUM(CASE WHEN status = 'completed' THEN COALESCE(file_size, 0) ELSE 0 END), 0)
FROM assets a`
	var assetArgs []any
	if len(blogIDs) > 0 {
		assetQ += fmt.Sprintf(` WHERE EXISTS (SELECT 1 FROM placements p WHERE p.remote_id = a.remote_id AND p.blog_id IN (%s))`, placeholders(len(blogIDs)))
		assetArgs = append(assetArgs, intArgs(blogIDs)...)
	}
	if err := s.db.QueryRow(assetQ, assetArgs...).Scan(
		&sum.UniqueAssetsTotal,
		&sum.UniqueAssetsPending,
		&sum.UniqueAssetsInProg,
		&sum.UniqueAssetsCompleted,
		&sum.UniqueAssetsFailed,
		&sum.PoolBytes,
	); err != nil {
		return sum, fmt.Errorf("query asset summary: %w", err)
	}

	rwQ := `SELECT COUNT(*) FROM asset_rewrites r`
	var rwArgs []any
	if len(blogIDs) > 0 {
		rwQ += fmt.Sprintf(` WHERE EXISTS (SELECT 1 FROM placements p WHERE p.remote_id = r.remote_id AND p.blog_id IN (%s))`, placeholders(len(blogIDs)))
		rwArgs = append(rwArgs, intArgs(blogIDs)...)
	}
	if err := s.db.QueryRow(rwQ, rwArgs...).Scan(&sum.UniqueAssetsRewritten); err != nil {
		return sum, fmt.Errorf("query rewrite summary: %w", err)
	}

	// Per-site placement breakdown.
	siteQ := `
SELECT
  p.blog_id,
  p.site_slug,
  COUNT(*) AS total,
  COALESCE(SUM(CASE WHEN a.status IN ('pending','in_progress') THEN 1 ELSE 0 END), 0),
  COALESCE(SUM(CASE WHEN a.status = 'completed' THEN 1 ELSE 0 END), 0),
  COALESCE(SUM(CASE WHEN a.status = 'failed' THEN 1 ELSE 0 END), 0),
  COALESCE(SUM(CASE WHEN a.status = 'completed' AND p.zip_chunk IS NULL THEN 1 ELSE 0 END), 0),
  COALESCE(SUM(CASE WHEN p.zip_chunk IS NOT NULL AND p.zip_chunk NOT LIKE 'SKIPPED:%' THEN 1 ELSE 0 END), 0),
  COALESCE(SUM(CASE WHEN p.zip_chunk LIKE 'SKIPPED:%' THEN 1 ELSE 0 END), 0),
  COALESCE(SUM(CASE WHEN a.status = 'completed' THEN COALESCE(a.file_size, 0) ELSE 0 END), 0)
FROM placements p
INNER JOIN assets a ON a.remote_id = p.remote_id`
	var siteArgs []any
	if len(blogIDs) > 0 {
		siteQ += fmt.Sprintf(` WHERE p.blog_id IN (%s)`, placeholders(len(blogIDs)))
		siteArgs = append(siteArgs, intArgs(blogIDs)...)
	}
	siteQ += ` GROUP BY p.blog_id, p.site_slug ORDER BY p.blog_id ASC`

	rows, err := s.db.Query(siteQ, siteArgs...)
	if err != nil {
		return sum, fmt.Errorf("query site summary: %w", err)
	}
	byBlog := make(map[int]int)
	for rows.Next() {
		var st SiteStatus
		if err := rows.Scan(
			&st.BlogID, &st.SiteSlug, &st.PlacementsTotal,
			&st.AssetsPending, &st.AssetsCompleted, &st.AssetsFailed,
			&st.PlacementsReady, &st.PlacementsPacked, &st.PlacementsSkip, &st.TotalBytes,
		); err != nil {
			rows.Close()
			return sum, err
		}
		byBlog[st.BlogID] = len(sum.Sites)
		sum.Sites = append(sum.Sites, st)
	}
	if err := rows.Close(); err != nil {
		return sum, err
	}

	// Merge chunk counts into per-site status.
	chunkQ := `
SELECT
  blog_id,
  COALESCE(SUM(CASE WHEN status IN ('packed','importing') THEN 1 ELSE 0 END), 0),
  COALESCE(SUM(CASE WHEN status IN ('imported','deleted') THEN 1 ELSE 0 END), 0),
  COALESCE(SUM(CASE WHEN status = 'failed' THEN 1 ELSE 0 END), 0)
FROM chunks`
	var chunkArgs []any
	if len(blogIDs) > 0 {
		chunkQ += fmt.Sprintf(` WHERE blog_id IN (%s)`, placeholders(len(blogIDs)))
		chunkArgs = append(chunkArgs, intArgs(blogIDs)...)
	}
	chunkQ += ` GROUP BY blog_id`

	cRows, err := s.db.Query(chunkQ, chunkArgs...)
	if err != nil {
		return sum, fmt.Errorf("query chunk summary: %w", err)
	}
	for cRows.Next() {
		var blogID int
		var packed, imported, failed int64
		if err := cRows.Scan(&blogID, &packed, &imported, &failed); err != nil {
			cRows.Close()
			return sum, err
		}
		if idx, ok := byBlog[blogID]; ok {
			sum.Sites[idx].ChunksPacked = packed
			sum.Sites[idx].ChunksImported = imported
			sum.Sites[idx].ChunksFailed = failed
		}
	}
	if err := cRows.Close(); err != nil {
		return sum, err
	}

	// Skipped reasons breakdown.
	skipQ := `SELECT zip_chunk, COUNT(*) FROM placements WHERE zip_chunk LIKE 'SKIPPED:%'`
	var skipArgs []any
	if len(blogIDs) > 0 {
		skipQ += fmt.Sprintf(` AND blog_id IN (%s)`, placeholders(len(blogIDs)))
		skipArgs = append(skipArgs, intArgs(blogIDs)...)
	}
	skipQ += ` GROUP BY zip_chunk ORDER BY COUNT(*) DESC, zip_chunk ASC`

	sRows, err := s.db.Query(skipQ, skipArgs...)
	if err != nil {
		return sum, fmt.Errorf("query skipped summary: %w", err)
	}
	for sRows.Next() {
		var sc SkipCount
		if err := sRows.Scan(&sc.Reason, &sc.Count); err != nil {
			sRows.Close()
			return sum, err
		}
		sum.SkippedReasons = append(sum.SkippedReasons, sc)
	}
	if err := sRows.Close(); err != nil {
		return sum, err
	}

	return sum, nil
}

// SeededSite identifies a blog present in the placements table.
type SeededSite struct {
	BlogID   int
	SiteSlug string
}

// ListSeededSites returns distinct (blog_id, site_slug) pairs currently in placements.
func (s *Store) ListSeededSites() ([]SeededSite, error) {
	rows, err := s.db.Query(`
SELECT DISTINCT blog_id, site_slug
FROM placements
ORDER BY blog_id ASC
`)
	if err != nil {
		return nil, fmt.Errorf("list seeded sites: %w", err)
	}
	defer rows.Close()

	var out []SeededSite
	for rows.Next() {
		var ss SeededSite
		if err := rows.Scan(&ss.BlogID, &ss.SiteSlug); err != nil {
			return nil, err
		}
		out = append(out, ss)
	}
	return out, rows.Err()
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullIfZero(n int) any {
	if n <= 0 {
		return nil
	}
	return n
}
