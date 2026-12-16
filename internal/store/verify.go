package store

import (
	"context"
	"fmt"
	"math/rand"
	"strings"
	"time"
)

// VerifyAsset holds the fields needed to verify a completed pool file against media.db.
type VerifyAsset struct {
	RemoteID   string
	SourceType string
	PoolRel    string
	FileSize   int64
	ETag       string
	MimeType   string
	CreatedAt  string
}

// RequeueAsset identifies a corrupt or missing asset to reset back to pending.
type RequeueAsset struct {
	RemoteID string
	PoolRel  string
	Reason   string
}

// RequeueOutcome reports the exact per-asset result of RequeueCorruptAssets.
type RequeueOutcome struct {
	RemoteID   string
	Requeued   bool
	SkipReason string // empty if Requeued; otherwise e.g. "already_packed", "shared_pool_rel", "not_completed"
}

// ListCompletedAssetsBatch returns up to `limit` completed assets ordered by (created_at, remote_id)
// using idx_assets_status_order or idx_assets_type_status_order (no temp B-tree).
func (s *Store) ListCompletedAssetsBatch(ctx context.Context, blogIDs []int, sourceType string, cursor ClaimCursor, limit int) ([]VerifyAsset, error) {
	if limit <= 0 {
		limit = 1000
	}

	where := []string{`a.status = 'completed'`}
	var args []any

	if sourceType != "" {
		where = append(where, `a.source_type = ?`)
		args = append(args, sourceType)
	}
	if cursor.CreatedAt != "" || cursor.RemoteID != "" {
		where = append(where, `(a.created_at, a.remote_id) > (?, ?)`)
		args = append(args, cursor.CreatedAt, cursor.RemoteID)
	}
	if len(blogIDs) > 0 {
		where = append(where, fmt.Sprintf(
			`EXISTS (SELECT 1 FROM placements p WHERE p.remote_id = a.remote_id AND p.blog_id IN (%s))`,
			placeholders(len(blogIDs)),
		))
		args = append(args, intArgs(blogIDs)...)
	}

	q := fmt.Sprintf(`
SELECT a.remote_id, a.source_type, a.pool_rel, COALESCE(a.file_size, 0),
       COALESCE(a.etag, ''), COALESCE(a.mime_type, ''), a.created_at
FROM assets a
WHERE %s
ORDER BY a.created_at ASC, a.remote_id ASC
LIMIT ?
`, strings.Join(where, " AND "))
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list completed assets: %w", err)
	}
	defer rows.Close()

	out := make([]VerifyAsset, 0, min(limit, 1024))
	for rows.Next() {
		var a VerifyAsset
		if err := rows.Scan(&a.RemoteID, &a.SourceType, &a.PoolRel, &a.FileSize, &a.ETag, &a.MimeType, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// SampleCompletedAssets returns up to `n` randomly sampled completed assets.
//
// When no blogIDs filter is specified on a large table, it performs fast direct
// B-tree rowid point lookups (WITHOUT status in the SQL WHERE clause, avoiding
// SQLite choosing idx_assets_status without ANALYZE statistics). When blogIDs
// are specified, it drives reservoir sampling from placements (indexed by
// blog_id) rather than scanning all assets. For small tables or sparse matches,
// it falls back cleanly to indexed streaming with Algorithm R reservoir sampling.
func (s *Store) SampleCompletedAssets(ctx context.Context, blogIDs []int, sourceType string, n int, seed int64) ([]VerifyAsset, error) {
	items, _, err := s.sampleCompletedAssetsWithMeta(ctx, blogIDs, sourceType, n, seed)
	return items, err
}

// sampleCompletedAssetsWithMeta returns the sampled assets and whether the fast
// rowid point-lookup path was used (exposed to tests in package store).
func (s *Store) sampleCompletedAssetsWithMeta(ctx context.Context, blogIDs []int, sourceType string, n int, seed int64) ([]VerifyAsset, bool, error) {
	if n <= 0 {
		return nil, false, nil
	}
	if seed == 0 {
		seed = time.Now().UnixNano()
	}
	rng := rand.New(rand.NewSource(seed))

	if len(blogIDs) == 0 {
		if fast, ok, err := s.sampleCompletedByRowID(ctx, sourceType, n, rng); err != nil {
			return nil, false, err
		} else if ok {
			return fast, true, nil
		}
	}

	if len(blogIDs) > 0 {
		items, err := s.sampleCompletedByPlacements(ctx, blogIDs, sourceType, n, rng)
		return items, false, err
	}

	// Reservoir sampling over the indexed completed stream (uniform, O(n) memory).
	reservoir := make([]VerifyAsset, 0, n)
	var seen int64
	var cursor ClaimCursor
	const batchSize = 2000

	for {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		batch, err := s.ListCompletedAssetsBatch(ctx, nil, sourceType, cursor, batchSize)
		if err != nil {
			return nil, false, err
		}
		if len(batch) == 0 {
			break
		}
		last := batch[len(batch)-1]
		cursor = ClaimCursor{CreatedAt: last.CreatedAt, RemoteID: last.RemoteID}

		for _, a := range batch {
			seen++
			if len(reservoir) < n {
				reservoir = append(reservoir, a)
			} else {
				j := rng.Int63n(seen)
				if j < int64(n) {
					reservoir[j] = a
				}
			}
		}
		if len(batch) < batchSize {
			break
		}
	}
	return reservoir, false, nil
}

// sampleCompletedByPlacements drives site-scoped sampling from placements
// (using blog_id index) instead of probing EXISTS across all 7M assets.
func (s *Store) sampleCompletedByPlacements(ctx context.Context, blogIDs []int, sourceType string, n int, rng *rand.Rand) ([]VerifyAsset, error) {
	where := []string{
		fmt.Sprintf(`p.blog_id IN (%s)`, placeholders(len(blogIDs))),
		`a.status = 'completed'`,
	}
	args := intArgs(blogIDs)
	if sourceType != "" {
		where = append(where, `a.source_type = ?`)
		args = append(args, sourceType)
	}

	// CROSS JOIN forces SQLite to drive from placements p (blog_id index) rather than
	// flipping join order to idx_assets_status / idx_assets_type_status_order without ANALYZE.
	q := fmt.Sprintf(`
SELECT a.remote_id, a.source_type, a.pool_rel, COALESCE(a.file_size, 0),
       COALESCE(a.etag, ''), COALESCE(a.mime_type, ''), a.created_at
FROM placements p
CROSS JOIN assets a ON a.remote_id = p.remote_id
WHERE %s
`, strings.Join(where, " AND "))

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("sample completed assets by placements: %w", err)
	}
	defer rows.Close()

	// Deduplicate across multiple blogIDs (one asset can be placed on several blogs).
	dedup := len(blogIDs) > 1
	var seenIDs map[string]struct{}
	if dedup {
		seenIDs = make(map[string]struct{})
	}

	reservoir := make([]VerifyAsset, 0, n)
	var seen int64
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var a VerifyAsset
		if err := rows.Scan(&a.RemoteID, &a.SourceType, &a.PoolRel, &a.FileSize, &a.ETag, &a.MimeType, &a.CreatedAt); err != nil {
			return nil, err
		}
		if dedup {
			if _, dup := seenIDs[a.RemoteID]; dup {
				continue
			}
			seenIDs[a.RemoteID] = struct{}{}
		}
		seen++
		if len(reservoir) < n {
			reservoir = append(reservoir, a)
		} else {
			j := rng.Int63n(seen)
			if j < int64(n) {
				reservoir[j] = a
			}
		}
	}
	return reservoir, rows.Err()
}

func (s *Store) sampleCompletedByRowID(ctx context.Context, sourceType string, n int, rng *rand.Rand) ([]VerifyAsset, bool, error) {
	// Separate scalar subqueries let SQLite use O(log N) B-tree endpoint SEARCH
	// instead of a full covering index SCAN triggered by combining MIN+MAX in one SELECT.
	var minID, maxID int64
	if err := s.db.QueryRowContext(ctx, `
SELECT COALESCE((SELECT MIN(rowid) FROM assets), 0),
       COALESCE((SELECT MAX(rowid) FROM assets), 0)
`).Scan(&minID, &maxID); err != nil {
		return nil, false, fmt.Errorf("query asset rowid bounds: %w", err)
	}
	if maxID == 0 || maxID < minID {
		return nil, true, nil
	}
	span := maxID - minID + 1
	// Small table or very large sample relative to table size: use reservoir sampling
	// so we avoid spinning on duplicate random draws or allocating a huge seen map.
	const maxFastSample = 250_000
	if n > maxFastSample || span <= int64(n)*2 {
		return nil, false, nil
	}

	maxProbes := int64(n) * 4
	if maxProbes < 2000 {
		maxProbes = 2000
	}
	if maxProbes > span {
		maxProbes = span
	}

	seen := make(map[int64]struct{}, min(maxProbes, 16384))
	out := make([]VerifyAsset, 0, n)
	var probed int64

	const chunkSize = 500
	for len(out) < n && probed < maxProbes {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		want := int64(n-len(out)) + int64(n-len(out))/5 + 32
		if want > chunkSize {
			want = chunkSize
		}
		if probed+want > maxProbes {
			want = maxProbes - probed
		}

		ids := make([]any, 0, want)
		for int64(len(ids)) < want && int64(len(seen)) < span {
			id := minID + rng.Int63n(span)
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
		if len(ids) == 0 {
			break
		}
		probed += int64(len(ids))

		// Intentionally query by rowid ONLY so SQLite always uses direct PK B-tree lookups.
		q := fmt.Sprintf(`
SELECT remote_id, source_type, pool_rel, COALESCE(file_size, 0),
       COALESCE(etag, ''), COALESCE(mime_type, ''), created_at, status
FROM assets
WHERE rowid IN (%s)
`, placeholders(len(ids)))

		rows, err := s.db.QueryContext(ctx, q, ids...)
		if err != nil {
			return nil, false, fmt.Errorf("sample assets by rowid: %w", err)
		}
		var batchMatches []VerifyAsset
		for rows.Next() {
			var a VerifyAsset
			var status string
			if err := rows.Scan(&a.RemoteID, &a.SourceType, &a.PoolRel, &a.FileSize, &a.ETag, &a.MimeType, &a.CreatedAt, &status); err != nil {
				rows.Close()
				return nil, false, err
			}
			if status != AssetCompleted {
				continue
			}
			if sourceType != "" && a.SourceType != sourceType {
				continue
			}
			batchMatches = append(batchMatches, a)
		}
		if err := rows.Close(); err != nil {
			return nil, false, err
		}
		if err := rows.Err(); err != nil {
			return nil, false, err
		}

		// SQLite returns rowid IN (...) in ascending rowid order; shuffle each batch
		// before trimming to n so the final batch has no bias toward lower rowids.
		if len(out)+len(batchMatches) > n {
			rng.Shuffle(len(batchMatches), func(i, j int) {
				batchMatches[i], batchMatches[j] = batchMatches[j], batchMatches[i]
			})
			batchMatches = batchMatches[:n-len(out)]
		}
		out = append(out, batchMatches...)
	}

	if len(out) < n {
		// Completed rows are sparse relative to rowid span; fall back to indexed reservoir sample.
		return nil, false, nil
	}
	return out, true, nil
}

// RequeueCorruptAssets resets verified-corrupt or missing completed assets back to pending
// in a single SQLite transaction so the next download run re-fetches them cleanly.
//
// Safety guards:
//   - Skips any asset that already has a packed/imported placement (zip_chunk IS NOT NULL
//     and NOT LIKE 'SKIPPED:%') because re-downloading alone will not repack those chunks.
//   - Skips any asset whose pool_rel is shared with another completed asset so deleting
//     the pool file cannot break a sibling asset.
//   - Preserves existing file_size, width, height, and etag metadata (fresh HTTP downloads
//     overwrite them; preserving them prevents permanent ETag loss on os.Stat fast-path
//     recovery and prevents zero-dimension exports during interim backfill).
func (s *Store) RequeueCorruptAssets(items []RequeueAsset) ([]RequeueOutcome, error) {
	if len(items) == 0 {
		return nil, nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("begin requeue corrupt tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	checkPackedStmt, err := tx.Prepare(`
SELECT EXISTS(
    SELECT 1 FROM placements
    WHERE remote_id = ?
      AND zip_chunk IS NOT NULL
      AND zip_chunk NOT LIKE 'SKIPPED:%'
)
`)
	if err != nil {
		return nil, err
	}
	defer checkPackedStmt.Close()

	checkSharedStmt, err := tx.Prepare(`
SELECT EXISTS(
    SELECT 1 FROM assets
    WHERE pool_rel = ?
      AND remote_id != ?
      AND status = 'completed'
)
`)
	if err != nil {
		return nil, err
	}
	defer checkSharedStmt.Close()

	updStmt, err := tx.Prepare(`
UPDATE assets
SET status = 'pending',
    attempts = 0,
    http_status = NULL,
    error = ?,
    downloaded_at = NULL,
    updated_at = ?
WHERE remote_id = ? AND status = 'completed'
`)
	if err != nil {
		return nil, err
	}
	defer updStmt.Close()

	// If an asset was previously normalized (renamed or transcoded), revert
	// pool_rel / mime_type / etag / file_size to its raw Arc source attributes
	// and delete its asset_rewrites row so re-download fetches the original Arc
	// bytes into old_pool_rel and normalize can re-run cleanly afterwards.
	getRewriteStmt, err := tx.Prepare(`
SELECT old_pool_rel, COALESCE(old_mime, ''), COALESCE(old_etag, ''), COALESCE(old_size, 0)
FROM asset_rewrites
WHERE remote_id = ?
`)
	if err != nil {
		return nil, err
	}
	defer getRewriteStmt.Close()

	updRewrittenStmt, err := tx.Prepare(`
UPDATE assets
SET status = 'pending',
    pool_rel = ?,
    mime_type = COALESCE(NULLIF(?, ''), mime_type),
    etag = COALESCE(NULLIF(?, ''), etag),
    file_size = CASE WHEN ? > 0 THEN ? ELSE file_size END,
    attempts = 0,
    http_status = NULL,
    error = ?,
    downloaded_at = NULL,
    updated_at = ?
WHERE remote_id = ? AND status = 'completed'
`)
	if err != nil {
		return nil, err
	}
	defer updRewrittenStmt.Close()

	delRewriteStmt, err := tx.Prepare(`DELETE FROM asset_rewrites WHERE remote_id = ?`)
	if err != nil {
		return nil, err
	}
	defer delRewriteStmt.Close()

	now := nowUTC()
	outcomes := make([]RequeueOutcome, len(items))
	for i, it := range items {
		outcomes[i].RemoteID = it.RemoteID

		var hasPacked int
		if err := checkPackedStmt.QueryRow(it.RemoteID).Scan(&hasPacked); err != nil {
			return nil, fmt.Errorf("check packed placements %s: %w", it.RemoteID, err)
		}
		if hasPacked != 0 {
			outcomes[i].SkipReason = "already_packed"
			continue
		}

		if it.PoolRel != "" {
			var hasShared int
			if err := checkSharedStmt.QueryRow(it.PoolRel, it.RemoteID).Scan(&hasShared); err != nil {
				return nil, fmt.Errorf("check shared pool_rel %s: %w", it.RemoteID, err)
			}
			if hasShared != 0 {
				outcomes[i].SkipReason = "shared_pool_rel"
				continue
			}
		}

		errMsg := strings.TrimSpace(it.Reason)
		if errMsg != "" && !strings.HasPrefix(errMsg, "verify:") {
			errMsg = "verify: " + errMsg
		}

		var oldPoolRel, oldMime, oldETag string
		var oldSize int64
		hasRewrite := getRewriteStmt.QueryRow(it.RemoteID).Scan(&oldPoolRel, &oldMime, &oldETag, &oldSize) == nil

		var n int64
		if hasRewrite && oldPoolRel != "" {
			res, err := updRewrittenStmt.Exec(oldPoolRel, oldMime, oldETag, oldSize, oldSize, nullIfEmpty(errMsg), now, it.RemoteID)
			if err != nil {
				return nil, fmt.Errorf("requeue rewritten asset %s: %w", it.RemoteID, err)
			}
			n, _ = res.RowsAffected()
			if n > 0 {
				if _, err := delRewriteStmt.Exec(it.RemoteID); err != nil {
					return nil, fmt.Errorf("delete asset_rewrite %s: %w", it.RemoteID, err)
				}
			}
		} else {
			res, err := updStmt.Exec(nullIfEmpty(errMsg), now, it.RemoteID)
			if err != nil {
				return nil, fmt.Errorf("requeue corrupt asset %s: %w", it.RemoteID, err)
			}
			n, _ = res.RowsAffected()
		}
		if n > 0 {
			outcomes[i].Requeued = true
		} else {
			outcomes[i].SkipReason = "not_completed"
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit requeue corrupt tx: %w", err)
	}
	return outcomes, nil
}
