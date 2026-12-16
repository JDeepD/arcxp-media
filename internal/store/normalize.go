package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// NormalizeAsset holds the fields needed to inspect and normalize a completed pool asset.
type NormalizeAsset struct {
	RemoteID   string
	SourceType string
	PoolRel    string
	MimeType   string
	ETag       string
	FileSize   int64
	Width      int
	Height     int
	CreatedAt  string
}

// AssetRewrite records one normalized (renamed or transcoded) asset in asset_rewrites.
type AssetRewrite struct {
	RemoteID     string `json:"remote_id"`
	OldPoolRel   string `json:"old_pool_rel"`
	NewPoolRel   string `json:"new_pool_rel"`
	Action       string `json:"action"` // "rename" | "transcode"
	OldMime      string `json:"old_mime,omitempty"`
	NewMime      string `json:"new_mime"`
	OldSize      int64  `json:"old_size,omitempty"`
	NewSize      int64  `json:"new_size"`
	OldETag      string `json:"old_etag,omitempty"`
	Width        int    `json:"width,omitempty"`
	Height       int    `json:"height,omitempty"`
	NormalizedAt string `json:"normalized_at"`
}

// ApplyRewriteOutcome summarizes the atomic DB update for one normalized asset.
type ApplyRewriteOutcome struct {
	Applied           bool
	SkipReason        string // empty if Applied; else "already_packed", "dest_collision", "shared_pool_rel", "changed_or_not_completed"
	PlacementsUpdated int64
}

// NormalizeCursor tracks keyset pagination position inside idx_assets_pool_rel.
type NormalizeCursor struct {
	PoolRel string
	RowID   int64
	Valid   bool
}

// ListNormalizeCandidates returns completed assets whose pool_rel extension is not in
// keepExts using a two-step covering-index scan:
//  1. Scans ONLY idx_assets_pool_rel (COVERING INDEX, never touching the main assets
//     table for the 99.9%+ already-compliant .jpg/.jpeg/.png/.gif/.webp/.mp4 rows).
//  2. Fetches full rows by direct rowid PK lookup ONLY for the matched non-VIP rows,
//     then filters by status='completed', optional sourceType, and optional blogIDs.
//
// Returns (matchedAssets, nextCursor, hasMore, err). Callers should continue while
// hasMore is true even if len(matchedAssets) < limit (some index hits may be failed/pending).
func (s *Store) ListNormalizeCandidates(
	ctx context.Context,
	blogIDs []int,
	sourceType string,
	keepExts []string,
	cursor NormalizeCursor,
	limit int,
) ([]NormalizeAsset, NormalizeCursor, bool, error) {
	if limit <= 0 {
		limit = 1000
	}

	// Step 1: covering index scan over idx_assets_pool_rel.
	var idxWhere []string
	var idxArgs []any
	if cursor.Valid {
		// pool_rel >= ? enables O(log N) B-tree seek in idx_assets_pool_rel while the
		// compound tie-breaker handles duplicate pool_rel values deterministically.
		idxWhere = append(idxWhere, `pool_rel >= ?`, `(pool_rel > ? OR (pool_rel = ? AND rowid > ?))`)
		idxArgs = append(idxArgs, cursor.PoolRel, cursor.PoolRel, cursor.PoolRel, cursor.RowID)
	}
	// SQLite LIKE is ASCII case-insensitive by default, avoiding per-row LOWER() allocations.
	for _, ext := range keepExts {
		if isASCIIAlnum(ext) {
			idxWhere = append(idxWhere, `pool_rel NOT LIKE ?`)
			idxArgs = append(idxArgs, "%."+strings.ToLower(ext))
		}
	}

	idxQ := `SELECT rowid, pool_rel FROM assets INDEXED BY idx_assets_pool_rel`
	if len(idxWhere) > 0 {
		idxQ += ` WHERE ` + strings.Join(idxWhere, " AND ")
	}
	idxQ += ` ORDER BY pool_rel ASC, rowid ASC LIMIT ?`
	idxArgs = append(idxArgs, limit)

	rows, err := s.db.QueryContext(ctx, idxQ, idxArgs...)
	if err != nil {
		return nil, cursor, false, fmt.Errorf("scan normalize candidate index: %w", err)
	}

	type idxHit struct {
		rowID   int64
		poolRel string
	}
	hits := make([]idxHit, 0, min(limit, 512))
	for rows.Next() {
		var h idxHit
		if err := rows.Scan(&h.rowID, &h.poolRel); err != nil {
			rows.Close()
			return nil, cursor, false, err
		}
		hits = append(hits, h)
	}
	if err := rows.Close(); err != nil {
		return nil, cursor, false, err
	}
	if err := rows.Err(); err != nil {
		return nil, cursor, false, err
	}
	if len(hits) == 0 {
		return nil, cursor, false, nil
	}

	last := hits[len(hits)-1]
	nextCursor := NormalizeCursor{
		PoolRel: last.poolRel,
		RowID:   last.rowID,
		Valid:   true,
	}
	hasMore := len(hits) == limit

	// Step 2: fetch full rows by direct rowid PK lookup in chunks of 500.
	const rowidChunk = 500
	out := make([]NormalizeAsset, 0, len(hits))
	for start := 0; start < len(hits); start += rowidChunk {
		end := start + rowidChunk
		if end > len(hits) {
			end = len(hits)
		}
		chunk := hits[start:end]

		where := []string{
			fmt.Sprintf(`a.rowid IN (%s)`, placeholders(len(chunk))),
			`a.status = 'completed'`,
		}
		args := make([]any, 0, len(chunk)+len(blogIDs)+1)
		for _, h := range chunk {
			args = append(args, h.rowID)
		}
		if sourceType != "" {
			where = append(where, `a.source_type = ?`)
			args = append(args, sourceType)
		}
		if len(blogIDs) > 0 {
			where = append(where, fmt.Sprintf(
				`EXISTS (SELECT 1 FROM placements p WHERE p.remote_id = a.remote_id AND p.blog_id IN (%s))`,
				placeholders(len(blogIDs)),
			))
			args = append(args, intArgs(blogIDs)...)
		}

		q := fmt.Sprintf(`
SELECT a.remote_id, a.source_type, a.pool_rel, COALESCE(a.mime_type, ''),
       COALESCE(a.etag, ''), COALESCE(a.file_size, 0),
       COALESCE(a.width, 0), COALESCE(a.height, 0), a.created_at
FROM assets a
WHERE %s
ORDER BY a.pool_rel ASC, a.rowid ASC
`, strings.Join(where, " AND "))

		dRows, err := s.db.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, nextCursor, false, fmt.Errorf("fetch normalize candidates: %w", err)
		}
		for dRows.Next() {
			var a NormalizeAsset
			if err := dRows.Scan(
				&a.RemoteID, &a.SourceType, &a.PoolRel, &a.MimeType,
				&a.ETag, &a.FileSize, &a.Width, &a.Height, &a.CreatedAt,
			); err != nil {
				dRows.Close()
				return nil, nextCursor, false, err
			}
			out = append(out, a)
		}
		if err := dRows.Close(); err != nil {
			return nil, nextCursor, false, err
		}
		if err := dRows.Err(); err != nil {
			return nil, nextCursor, false, err
		}
	}

	return out, nextCursor, hasMore, nil
}

// CheckRewriteEligibility performs a read-only pre-flight check for packed placements,
// destination path collisions, and shared pool_rel paths before any disk work.
func (s *Store) CheckRewriteEligibility(remoteID, oldPoolRel, newPoolRel string) (string, error) {
	var exists int
	if err := s.db.QueryRow(`
SELECT EXISTS(
    SELECT 1 FROM placements
    WHERE remote_id = ?
      AND zip_chunk IS NOT NULL
      AND zip_chunk NOT LIKE 'SKIPPED:%'
)
`, remoteID).Scan(&exists); err != nil {
		return "", fmt.Errorf("check packed placements %s: %w", remoteID, err)
	}
	if exists != 0 {
		return "already_packed", nil
	}

	if err := s.db.QueryRow(`
SELECT EXISTS(
    SELECT 1 FROM assets
    WHERE pool_rel = ?
      AND remote_id != ?
)
`, newPoolRel, remoteID).Scan(&exists); err != nil {
		return "", fmt.Errorf("check dest collision %s: %w", remoteID, err)
	}
	if exists != 0 {
		return "dest_collision", nil
	}

	if oldPoolRel != "" {
		if err := s.db.QueryRow(`
SELECT EXISTS(
    SELECT 1 FROM assets
    WHERE pool_rel = ?
      AND remote_id != ?
      AND status = 'completed'
)
`, oldPoolRel, remoteID).Scan(&exists); err != nil {
			return "", fmt.Errorf("check shared pool_rel %s: %w", remoteID, err)
		}
		if exists != 0 {
			return "shared_pool_rel", nil
		}
	}

	return "", nil
}

// ApplyAssetRewrite atomically updates assets, records the rewrite audit row in
// asset_rewrites, and updates any unpacked/skipped placements for rec.RemoteID.
//
// When clearETag is true (transcoded bytes differ from the S3 original), assets.etag
// is cleared while the original ETag is preserved in asset_rewrites.old_etag.
func (s *Store) ApplyAssetRewrite(rec AssetRewrite, clearETag bool) (ApplyRewriteOutcome, error) {
	var out ApplyRewriteOutcome

	tx, err := s.db.Begin()
	if err != nil {
		return out, fmt.Errorf("begin apply rewrite tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Verify asset is still completed at the expected old_pool_rel.
	var curStatus, curPoolRel string
	err = tx.QueryRow(`SELECT status, pool_rel FROM assets WHERE remote_id = ?`, rec.RemoteID).Scan(&curStatus, &curPoolRel)
	if err == sql.ErrNoRows || (err == nil && (curStatus != AssetCompleted || curPoolRel != rec.OldPoolRel)) {
		out.SkipReason = "changed_or_not_completed"
		return out, nil
	}
	if err != nil {
		return out, fmt.Errorf("read asset %s: %w", rec.RemoteID, err)
	}

	// Guard 1: never mutate an asset that already has a packed/imported placement.
	var hasPacked int
	if err := tx.QueryRow(`
SELECT EXISTS(
    SELECT 1 FROM placements
    WHERE remote_id = ?
      AND zip_chunk IS NOT NULL
      AND zip_chunk NOT LIKE 'SKIPPED:%'
)
`, rec.RemoteID).Scan(&hasPacked); err != nil {
		return out, fmt.Errorf("check packed placements %s: %w", rec.RemoteID, err)
	}
	if hasPacked != 0 {
		out.SkipReason = "already_packed"
		return out, nil
	}

	// Guard 2: ensure no other asset already claims new_pool_rel.
	var hasCollision int
	if err := tx.QueryRow(`
SELECT EXISTS(
    SELECT 1 FROM assets
    WHERE pool_rel = ?
      AND remote_id != ?
)
`, rec.NewPoolRel, rec.RemoteID).Scan(&hasCollision); err != nil {
		return out, fmt.Errorf("check dest collision %s: %w", rec.RemoteID, err)
	}
	if hasCollision != 0 {
		out.SkipReason = "dest_collision"
		return out, nil
	}

	// Guard 3: ensure no sibling completed asset shares old_pool_rel.
	var hasShared int
	if err := tx.QueryRow(`
SELECT EXISTS(
    SELECT 1 FROM assets
    WHERE pool_rel = ?
      AND remote_id != ?
      AND status = 'completed'
)
`, rec.OldPoolRel, rec.RemoteID).Scan(&hasShared); err != nil {
		return out, fmt.Errorf("check shared pool_rel %s: %w", rec.RemoteID, err)
	}
	if hasShared != 0 {
		out.SkipReason = "shared_pool_rel"
		return out, nil
	}

	now := rec.NormalizedAt
	if now == "" {
		now = nowUTC()
	}

	clearInt := 0
	if clearETag {
		clearInt = 1
	}
	if _, err := tx.Exec(`
UPDATE assets
SET pool_rel = ?,
    mime_type = ?,
    file_size = ?,
    width = CASE WHEN ? > 0 THEN ? ELSE width END,
    height = CASE WHEN ? > 0 THEN ? ELSE height END,
    etag = CASE WHEN ? = 1 THEN NULL ELSE etag END,
    updated_at = ?
WHERE remote_id = ?
`,
		rec.NewPoolRel,
		rec.NewMime,
		rec.NewSize,
		rec.Width, rec.Width,
		rec.Height, rec.Height,
		clearInt,
		now,
		rec.RemoteID,
	); err != nil {
		return out, fmt.Errorf("update asset %s: %w", rec.RemoteID, err)
	}

	if _, err := tx.Exec(`
INSERT INTO asset_rewrites (
    remote_id, old_pool_rel, new_pool_rel, action, old_mime, new_mime,
    old_size, new_size, old_etag, width, height, normalized_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(remote_id) DO UPDATE SET
    new_pool_rel  = excluded.new_pool_rel,
    action        = excluded.action,
    new_mime      = excluded.new_mime,
    new_size      = excluded.new_size,
    width         = COALESCE(NULLIF(excluded.width, 0), asset_rewrites.width),
    height        = COALESCE(NULLIF(excluded.height, 0), asset_rewrites.height),
    normalized_at = excluded.normalized_at
`,
		rec.RemoteID,
		rec.OldPoolRel,
		rec.NewPoolRel,
		rec.Action,
		nullIfEmpty(rec.OldMime),
		rec.NewMime,
		nullIfZeroInt64(rec.OldSize),
		rec.NewSize,
		nullIfEmpty(rec.OldETag),
		nullIfZero(rec.Width),
		nullIfZero(rec.Height),
		now,
	); err != nil {
		return out, fmt.Errorf("insert asset_rewrite %s: %w", rec.RemoteID, err)
	}

	// Update unpacked or skipped placements so pack picks up the normalized path.
	type placeRow struct {
		id       int64
		destRel  string
		zipChunk string
	}
	rows, err := tx.Query(`
SELECT id, dest_rel, COALESCE(zip_chunk, '')
FROM placements
WHERE remote_id = ?
  AND (zip_chunk IS NULL OR zip_chunk LIKE 'SKIPPED:%')
`, rec.RemoteID)
	if err != nil {
		return out, fmt.Errorf("query placements for rewrite %s: %w", rec.RemoteID, err)
	}
	var toUpdate []placeRow
	for rows.Next() {
		var pr placeRow
		if err := rows.Scan(&pr.id, &pr.destRel, &pr.zipChunk); err != nil {
			rows.Close()
			return out, err
		}
		toUpdate = append(toUpdate, pr)
	}
	if err := rows.Close(); err != nil {
		return out, err
	}
	if err := rows.Err(); err != nil {
		return out, err
	}

	for _, pr := range toUpdate {
		newDest := RewriteDestRelWithPool(pr.destRel, rec.OldPoolRel, rec.NewPoolRel)
		resetSkip := strings.HasPrefix(pr.zipChunk, "SKIPPED:disallowed-ext:") || pr.zipChunk == "SKIPPED:no-extension"
		if newDest == pr.destRel && !resetSkip {
			continue
		}
		var newChunk any = pr.zipChunk
		if pr.zipChunk == "" || resetSkip {
			newChunk = nil
		}
		if _, err := tx.Exec(`
UPDATE placements
SET dest_rel = ?,
    zip_chunk = ?,
    updated_at = ?
WHERE id = ?
`, newDest, newChunk, now, pr.id); err != nil {
			return out, fmt.Errorf("update placement %d for rewrite %s: %w", pr.id, rec.RemoteID, err)
		}
		out.PlacementsUpdated++
	}

	if err := tx.Commit(); err != nil {
		return out, fmt.Errorf("commit apply rewrite tx: %w", err)
	}
	out.Applied = true
	return out, nil
}

// StreamAssetRewrites streams recorded normalization rewrites ordered by
// (normalized_at, remote_id), optionally filtered by blogIDs, action, and since.
func (s *Store) StreamAssetRewrites(blogIDs []int, action, since string, fn func(AssetRewrite) error) (int64, error) {
	normSince, err := NormalizeSinceUTC(since)
	if err != nil {
		return 0, err
	}

	var where []string
	var args []any

	if strings.TrimSpace(action) != "" {
		where = append(where, `r.action = ?`)
		args = append(args, strings.ToLower(strings.TrimSpace(action)))
	}
	if normSince != "" {
		where = append(where, `r.normalized_at >= ?`)
		args = append(args, normSince)
	}
	if len(blogIDs) > 0 {
		where = append(where, fmt.Sprintf(
			`EXISTS (SELECT 1 FROM placements p WHERE p.remote_id = r.remote_id AND p.blog_id IN (%s))`,
			placeholders(len(blogIDs)),
		))
		args = append(args, intArgs(blogIDs)...)
	}

	q := `
SELECT r.remote_id, r.old_pool_rel, r.new_pool_rel, r.action,
       COALESCE(r.old_mime, ''), r.new_mime,
       COALESCE(r.old_size, 0), r.new_size,
       COALESCE(r.old_etag, ''), COALESCE(r.width, 0), COALESCE(r.height, 0),
       r.normalized_at
FROM asset_rewrites r`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	q += ` ORDER BY r.normalized_at ASC, r.remote_id ASC`

	rows, err := s.db.Query(q, args...)
	if err != nil {
		return 0, fmt.Errorf("query asset_rewrites: %w", err)
	}
	defer rows.Close()

	var n int64
	for rows.Next() {
		var r AssetRewrite
		if err := rows.Scan(
			&r.RemoteID, &r.OldPoolRel, &r.NewPoolRel, &r.Action,
			&r.OldMime, &r.NewMime,
			&r.OldSize, &r.NewSize,
			&r.OldETag, &r.Width, &r.Height,
			&r.NormalizedAt,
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

// RewriteDestRelWithPool replaces oldPoolRel with newPoolRel inside destRel while
// preserving any multisite prefix (e.g. "sites/2/org/ID.jfif" -> "sites/2/org/ID.jpg").
func RewriteDestRelWithPool(destRel, oldPoolRel, newPoolRel string) string {
	if destRel == "" || oldPoolRel == "" || newPoolRel == "" {
		return destRel
	}
	if destRel == oldPoolRel {
		return newPoolRel
	}
	suffix := "/" + oldPoolRel
	if strings.HasSuffix(destRel, suffix) {
		return strings.TrimSuffix(destRel, suffix) + "/" + newPoolRel
	}
	return destRel
}

func isASCIIAlnum(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !ok {
			return false
		}
	}
	return true
}

func nullIfZeroInt64(n int64) any {
	if n <= 0 {
		return nil
	}
	return n
}
