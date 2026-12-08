package store

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func explainPlan(t *testing.T, st *Store, query string, args ...any) string {
	t.Helper()
	rows, err := st.DB().Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v\nquery: %s", err, query)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(lines, " | ")
}

func TestVerifyStoreQueriesAndSampling(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "media.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Seed 120 assets across two blogs and two source types.
	var items []SeedItem
	for i := 1; i <= 120; i++ {
		srcType := "photo"
		if i%10 == 0 {
			srcType = "avatar"
		}
		blogID := 1
		if i%3 == 0 {
			blogID = 2
		}
		rid := fmt.Sprintf("ASSET_%04d", i)
		items = append(items, SeedItem{
			RemoteID:   rid,
			SourceType: srcType,
			URL:        "https://cdn.example/org/" + rid + ".jpg",
			PoolRel:    "org/" + rid + ".jpg",
			BlogID:     blogID,
			SiteSlug:   fmt.Sprintf("site-%d", blogID),
			DestRel:    "org/" + rid + ".jpg",
		})
	}
	// Also add a sibling asset sharing ASSET_0003's pool_rel to test shared_pool_rel guard.
	items = append(items, SeedItem{
		RemoteID:   "ASSET_SHARED_SIBLING",
		SourceType: "photo",
		URL:        "https://cdn.example/org/ASSET_0003.jpg",
		PoolRel:    "org/ASSET_0003.jpg",
		BlogID:     1,
		SiteSlug:   "site-1",
		DestRel:    "org/ASSET_0003_copy.jpg",
	})
	if _, err := st.UpsertSeedBatch(items); err != nil {
		t.Fatalf("UpsertSeedBatch: %v", err)
	}

	// Mark 100 + sibling as completed, leave 10 pending and 10 failed.
	var results []DownloadResult
	for i := 1; i <= 100; i++ {
		results = append(results, DownloadResult{
			RemoteID:   fmt.Sprintf("ASSET_%04d", i),
			Status:     AssetCompleted,
			HTTPStatus: 200,
			FileSize:   int64(1000 + i),
			Width:      800,
			Height:     600,
			MimeType:   "image/jpeg",
			ETag:       "d41d8cd98f00b204e9800998ecf8427e",
			IncAttempt: true,
		})
	}
	results = append(results, DownloadResult{
		RemoteID:   "ASSET_SHARED_SIBLING",
		Status:     AssetCompleted,
		HTTPStatus: 200,
		FileSize:   1003,
		Width:      800,
		Height:     600,
		MimeType:   "image/jpeg",
		ETag:       "d41d8cd98f00b204e9800998ecf8427e",
		IncAttempt: true,
	})
	for i := 101; i <= 110; i++ {
		results = append(results, DownloadResult{
			RemoteID:   fmt.Sprintf("ASSET_%04d", i),
			Status:     AssetFailed,
			HTTPStatus: 403,
			ErrMsg:     "HTTP 403 Forbidden",
			IncAttempt: true,
		})
	}
	if err := st.ApplyDownloadResults(results); err != nil {
		t.Fatalf("ApplyDownloadResults: %v", err)
	}

	// Pack ASSET_0004's placement into a chunk so we can test the already_packed guard.
	var pID int64
	if err := st.DB().QueryRow(`SELECT id FROM placements WHERE remote_id = 'ASSET_0004' LIMIT 1`).Scan(&pID); err != nil {
		t.Fatalf("find ASSET_0004 placement: %v", err)
	}
	if err := st.CommitChunk(ChunkRecord{
		ChunkName: "chunk_0001.zip", BlogID: 1, SiteSlug: "site-1", ChunkSeq: 1,
		FilePath: "/tmp/chunk_0001.zip", FileCount: 1, TotalBytes: 1004, ZipBytes: 1100,
	}, []int64{pID}); err != nil {
		t.Fatalf("CommitChunk: %v", err)
	}

	ctx := context.Background()

	// 1. Keyset pagination over all completed assets yields all 101 without duplicates.
	seen := make(map[string]bool)
	var cursor ClaimCursor
	for {
		batch, err := st.ListCompletedAssetsBatch(ctx, nil, "", cursor, 23)
		if err != nil {
			t.Fatalf("ListCompletedAssetsBatch: %v", err)
		}
		if len(batch) == 0 {
			break
		}
		for _, a := range batch {
			if seen[a.RemoteID] {
				t.Fatalf("duplicate remote_id in pagination: %s", a.RemoteID)
			}
			seen[a.RemoteID] = true
		}
		last := batch[len(batch)-1]
		cursor = ClaimCursor{CreatedAt: last.CreatedAt, RemoteID: last.RemoteID}
	}
	if len(seen) != 101 {
		t.Fatalf("expected 101 completed assets via pagination, got %d", len(seen))
	}

	// 2. Verify SQLite query plans without ANALYZE (guards against M1 & full-table scans).
	planFull := explainPlan(t, st, `
SELECT a.remote_id, a.source_type, a.pool_rel, COALESCE(a.file_size, 0),
       COALESCE(a.etag, ''), COALESCE(a.mime_type, ''), a.created_at
FROM assets a
WHERE a.status = 'completed' AND (a.created_at, a.remote_id) > ('', '')
ORDER BY a.created_at ASC, a.remote_id ASC
LIMIT 100`)
	if strings.Contains(strings.ToUpper(planFull), "TEMP B-TREE") || !strings.Contains(planFull, "idx_assets_status_order") {
		t.Fatalf("bad full-scan query plan: %s", planFull)
	}

	planType := explainPlan(t, st, `
SELECT a.remote_id, a.source_type, a.pool_rel, COALESCE(a.file_size, 0),
       COALESCE(a.etag, ''), COALESCE(a.mime_type, ''), a.created_at
FROM assets a
WHERE a.status = 'completed' AND a.source_type = 'avatar' AND (a.created_at, a.remote_id) > ('', '')
ORDER BY a.created_at ASC, a.remote_id ASC
LIMIT 100`)
	if strings.Contains(strings.ToUpper(planType), "TEMP B-TREE") || !strings.Contains(planType, "idx_assets_type_status_order") {
		t.Fatalf("bad source-type query plan: %s", planType)
	}

	planMinMax := explainPlan(t, st, `
SELECT COALESCE((SELECT MIN(rowid) FROM assets), 0),
       COALESCE((SELECT MAX(rowid) FROM assets), 0)`)
	if strings.Contains(strings.ToUpper(planMinMax), "SCAN ASSETS") || strings.Count(strings.ToUpper(planMinMax), "SEARCH ASSETS") != 2 {
		t.Fatalf("MIN/MAX rowid plan must use two O(log N) SEARCH assets subqueries: %s", planMinMax)
	}

	planRowID := explainPlan(t, st, `SELECT remote_id FROM assets WHERE rowid IN (1, 2, 3)`)
	if !strings.Contains(strings.ToUpper(planRowID), "INTEGER PRIMARY KEY") {
		t.Fatalf("rowid IN plan must use INTEGER PRIMARY KEY: %s", planRowID)
	}

	// Verify placement-driven sampling ALWAYS drives from placements p (never flips to
	// idx_assets_status / idx_assets_type_status_order) for multi-blog and source_type combos.
	for _, tc := range []struct {
		name  string
		query string
	}{
		{
			name: "multi-blog",
			query: `
SELECT a.remote_id FROM placements p
CROSS JOIN assets a ON a.remote_id = p.remote_id
WHERE p.blog_id IN (1, 2, 3) AND a.status = 'completed'`,
		},
		{
			name: "blog-plus-source-type",
			query: `
SELECT a.remote_id FROM placements p
CROSS JOIN assets a ON a.remote_id = p.remote_id
WHERE p.blog_id IN (2) AND a.status = 'completed' AND a.source_type = 'photo'`,
		},
	} {
		planPlace := explainPlan(t, st, tc.query)
		firstStep := strings.SplitN(planPlace, " | ", 2)[0]
		if !strings.HasPrefix(strings.ToUpper(firstStep), "SEARCH P ") {
			t.Fatalf("placement-driven sample plan (%s) must drive from SEARCH p, got: %s", tc.name, planPlace)
		}
	}

	// 3. Fast rowid sampling path is actually taken (span=121 > n*2 when n=25).
	samp1, usedFast, err := st.sampleCompletedAssetsWithMeta(ctx, nil, "", 25, 42)
	if err != nil {
		t.Fatalf("SampleCompletedAssets fast path: %v", err)
	}
	if !usedFast {
		t.Fatalf("expected fast rowid sampling path to be used, fell back instead")
	}
	if len(samp1) != 25 {
		t.Fatalf("expected 25 sampled assets, got %d", len(samp1))
	}
	samp2, _, err := st.sampleCompletedAssetsWithMeta(ctx, nil, "", 25, 42)
	if err != nil {
		t.Fatalf("SampleCompletedAssets deterministic repeat: %v", err)
	}
	for i := range samp1 {
		if samp1[i].RemoteID != samp2[i].RemoteID {
			t.Fatalf("seed=42 not deterministic at index %d: %s vs %s", i, samp1[i].RemoteID, samp2[i].RemoteID)
		}
	}

	// 4. Sparse source_type falls back cleanly to reservoir and returns all 10 completed avatars.
	avatars, usedFastAv, err := st.sampleCompletedAssetsWithMeta(ctx, nil, "avatar", 20, 7)
	if err != nil {
		t.Fatalf("SampleCompletedAssets avatar: %v", err)
	}
	if usedFastAv {
		t.Fatalf("expected sparse avatar sample to fall back to indexed reservoir")
	}
	if len(avatars) != 10 {
		t.Fatalf("expected 10 completed avatars, got %d", len(avatars))
	}
	for _, a := range avatars {
		if a.SourceType != "avatar" {
			t.Fatalf("unexpected source_type %q in avatar sample", a.SourceType)
		}
	}

	// 5. Site-scoped sampling driven from placements (blog 2 has 33 completed assets).
	blog2, err := st.SampleCompletedAssets(ctx, []int{2}, "", 15, 99)
	if err != nil {
		t.Fatalf("SampleCompletedAssets blog 2: %v", err)
	}
	if len(blog2) != 15 {
		t.Fatalf("expected 15 sampled assets for blog 2, got %d", len(blog2))
	}

	// 6. RequeueCorruptAssets: requeues unpacked unique assets, preserves metadata,
	//    and skips already_packed, shared_pool_rel, and non-completed rows.
	outcomes, err := st.RequeueCorruptAssets([]RequeueAsset{
		{RemoteID: "ASSET_0001", PoolRel: "org/ASSET_0001.jpg", Reason: "md5_mismatch: bad hash"},
		{RemoteID: "ASSET_0002", PoolRel: "org/ASSET_0002.jpg", Reason: "verify: missing"},
		{RemoteID: "ASSET_0003", PoolRel: "org/ASSET_0003.jpg", Reason: "md5_mismatch: shared"},
		{RemoteID: "ASSET_0004", PoolRel: "org/ASSET_0004.jpg", Reason: "md5_mismatch: packed"},
		{RemoteID: "ASSET_0105", PoolRel: "org/ASSET_0105.jpg", Reason: "failed row"},
	})
	if err != nil {
		t.Fatalf("RequeueCorruptAssets: %v", err)
	}
	if len(outcomes) != 5 {
		t.Fatalf("expected 5 outcomes, got %d", len(outcomes))
	}
	if !outcomes[0].Requeued || !outcomes[1].Requeued {
		t.Fatalf("expected ASSET_0001 and ASSET_0002 to be requeued: %+v", outcomes)
	}
	if outcomes[2].Requeued || outcomes[2].SkipReason != "shared_pool_rel" {
		t.Fatalf("expected ASSET_0003 skipped as shared_pool_rel, got %+v", outcomes[2])
	}
	if outcomes[3].Requeued || outcomes[3].SkipReason != "already_packed" {
		t.Fatalf("expected ASSET_0004 skipped as already_packed, got %+v", outcomes[3])
	}
	if outcomes[4].Requeued || outcomes[4].SkipReason != "not_completed" {
		t.Fatalf("expected ASSET_0105 skipped as not_completed, got %+v", outcomes[4])
	}

	// Verify metadata (file_size, width, height, etag) is preserved on requeue (C1 + H1).
	var status, errMsg, etag string
	var attempts, width, height int
	var fileSize int64
	if err := st.DB().QueryRow(`
SELECT status, attempts, COALESCE(error, ''), COALESCE(file_size, 0),
       COALESCE(width, 0), COALESCE(height, 0), COALESCE(etag, '')
FROM assets WHERE remote_id = 'ASSET_0001'
`).Scan(&status, &attempts, &errMsg, &fileSize, &width, &height, &etag); err != nil {
		t.Fatal(err)
	}
	if status != AssetPending || attempts != 0 || errMsg != "verify: md5_mismatch: bad hash" ||
		fileSize != 1001 || width != 800 || height != 600 || etag != "d41d8cd98f00b204e9800998ecf8427e" {
		t.Fatalf("unexpected requeued row state: status=%q attempts=%d err=%q size=%d %dx%d etag=%q",
			status, attempts, errMsg, fileSize, width, height, etag)
	}
}
