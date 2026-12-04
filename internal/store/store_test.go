package store

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStoreLifecycleAndIdempotency(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "media.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Seed one shared photo placed on Blog 1 (Root Site) and Blog 2 (Pilot Site).
	items := []SeedItem{
		{
			RemoteID: "PHOTO1", URL: "https://cdn.example/myorg/PHOTO1.jpg",
			PoolRel: "myorg/PHOTO1.jpg", BlogID: 1, SiteSlug: "root",
			WPPostID: 101, DestRel: "myorg/PHOTO1.jpg", RmtMod: "2025-01-01T00:00:00Z",
		},
		{
			RemoteID: "PHOTO1", URL: "https://cdn.example/myorg/PHOTO1.jpg",
			PoolRel: "myorg/PHOTO1.jpg", BlogID: 2, SiteSlug: "pilot",
			WPPostID: 202, DestRel: "sites/2/myorg/PHOTO1.jpg", RmtMod: "2025-01-01T00:00:00Z",
		},
	}

	stats, err := st.UpsertSeedBatch(items)
	if err != nil {
		t.Fatalf("UpsertSeedBatch: %v", err)
	}
	if stats.AssetsInserted != 1 || stats.PlacementsNew != 2 {
		t.Fatalf("unexpected seed stats: %+v", stats)
	}

	// Claim for blog 2 only -> should claim the single shared asset.
	jobs, err := st.ClaimDownloadBatch([]int{2}, "", 5, false, false, ClaimCursor{}, 10)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("ClaimDownloadBatch: got %d jobs, err=%v", len(jobs), err)
	}

	// Simulate crash recovery.
	requeued, err := st.RequeueInProgress()
	if err != nil || requeued != 1 {
		t.Fatalf("RequeueInProgress: got %d, err=%v", requeued, err)
	}

	// Claim and complete.
	jobs, err = st.ClaimDownloadBatch([]int{2}, "", 5, false, false, ClaimCursor{}, 10)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("re-claim failed: %v", err)
	}
	if err := st.ApplyDownloadResults([]DownloadResult{{
		RemoteID: "PHOTO1", Status: AssetCompleted, HTTPStatus: 200,
		FileSize: 4096, MimeType: "image/jpeg", IncAttempt: true,
	}}); err != nil {
		t.Fatalf("ApplyDownloadResults: %v", err)
	}

	// Re-seeding overlapping range must NOT reset completed asset or placement state.
	stats2, err := st.UpsertSeedBatch(items)
	if err != nil {
		t.Fatalf("second UpsertSeedBatch: %v", err)
	}
	if stats2.AssetsInserted != 0 || stats2.PlacementsNew != 0 {
		t.Fatalf("expected 0 new rows on idempotent re-seed, got %+v", stats2)
	}

	// Backup should create a valid SQLite snapshot.
	bk, err := st.Backup(filepath.Join(dir, "backups"), "test")
	if err != nil || bk == "" {
		t.Fatalf("Backup failed: path=%q err=%v", bk, err)
	}
	if _, err := os.Stat(bk); err != nil {
		t.Fatalf("backup file missing: %v", err)
	}

	// Commit chunk for Blog 2 and mark imported -> StreamBackfillRows must emit Blog 2 only.
	cands, err := st.ListPackCandidates(2, 0, 100)
	if err != nil || len(cands) != 1 {
		t.Fatalf("ListPackCandidates blog 2: %+v, err=%v", cands, err)
	}
	if err := st.CommitChunk(ChunkRecord{
		ChunkName: "site02_pilot_chunk_0001.zip",
		BlogID:    2, SiteSlug: "pilot", ChunkSeq: 1,
		FilePath:  "/tmp/site02_pilot_chunk_0001.zip",
		FileCount: 1, TotalBytes: 4096, ZipBytes: 4200,
	}, []int64{cands[0].PlacementID}); err != nil {
		t.Fatalf("CommitChunk: %v", err)
	}

	nextSeq, err := st.NextChunkSeq(2)
	if err != nil || nextSeq != 2 {
		t.Fatalf("expected NextChunkSeq=2, got %d (err=%v)", nextSeq, err)
	}

	if err := st.UpdateChunkStatus("site02_pilot_chunk_0001.zip", ChunkImported, true, "", ""); err != nil {
		t.Fatalf("UpdateChunkStatus: %v", err)
	}

	var bf []BackfillRow
	n, err := st.StreamBackfillRows([]int{2}, "", func(r BackfillRow) error {
		bf = append(bf, r)
		return nil
	})
	if err != nil || n != 1 || bf[0].WPPostID != 202 || bf[0].FileSize != 4096 {
		t.Fatalf("unexpected backfill rows: n=%d rows=%+v err=%v", n, bf, err)
	}

	sum, err := st.GetStatus(nil)
	if err != nil {
		t.Fatalf("GetStatus: %v", err)
	}
	if sum.UniqueAssetsCompleted != 1 || len(sum.Sites) != 2 {
		t.Fatalf("unexpected status summary: %+v", sum)
	}
}

func TestClaimDownloadBatchQueryPlansUseCompositeIndex(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "media.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var items []SeedItem
	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("P%03d", i)
		items = append(items, SeedItem{
			RemoteID: id, URL: "https://cdn/" + id + ".jpg",
			PoolRel: "myorg/" + id + ".jpg", BlogID: 1, SiteSlug: "main", DestRel: "myorg/" + id + ".jpg",
		})
	}
	if _, err := st.UpsertSeedBatch(items); err != nil {
		t.Fatal(err)
	}

	cursor := ClaimCursor{CreatedAt: "2026-01-01T00:00:00Z", RemoteID: "P005"}
	cases := []struct {
		name        string
		blogIDs     []int
		sourceType  string
		retryFailed bool
		force       bool
		cursor      ClaimCursor
		wantIndex   string
	}{
		{"pending_no_cursor", nil, "", false, false, ClaimCursor{}, "idx_assets_status_order"},
		{"pending_with_cursor", nil, "", false, false, cursor, "idx_assets_status_order"},
		{"pending_blog_filter", []int{1, 2}, "", false, false, cursor, "idx_assets_status_order"},
		{"source_type_pending_cursor", nil, "photo", false, false, cursor, "idx_assets_type_status_order"},
		{"force_with_cursor", nil, "", false, true, cursor, "idx_assets_order"},
		{"retry_failed_with_cursor", nil, "", true, false, cursor, "idx_assets_status_order"},
	}

	for _, tc := range cases {
		q, args := buildClaimQuery(tc.blogIDs, tc.sourceType, 5, tc.retryFailed, tc.force, tc.cursor, 200)
		rows, err := st.DB().Query("EXPLAIN QUERY PLAN "+q, args...)
		if err != nil {
			t.Fatalf("%s: query plan failed: %v", tc.name, err)
		}
		var details []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			details = append(details, detail)
		}
		rows.Close()
		joined := strings.Join(details, " | ")
		t.Logf("%s plan: %s", tc.name, joined)

		if !strings.Contains(joined, tc.wantIndex) {
			t.Errorf("%s: expected index %q in plan: %s", tc.name, tc.wantIndex, joined)
		}
		if strings.Contains(strings.ToUpper(joined), "TEMP B-TREE") {
			t.Errorf("%s uses TEMP B-TREE sort: %s", tc.name, joined)
		}
	}

	// Verify actual retryFailed ordering across mixed pending + failed rows with cursor pagination.
	if err := st.ApplyDownloadResults([]DownloadResult{
		{RemoteID: "P001", Status: AssetFailed, ErrMsg: "500", IncAttempt: true},
		{RemoteID: "P003", Status: AssetFailed, ErrMsg: "500", IncAttempt: true},
		{RemoteID: "P004", Status: AssetCompleted, FileSize: 100, IncAttempt: true},
	}); err != nil {
		t.Fatal(err)
	}
	var got []string
	var cur ClaimCursor
	for {
		batch, err := st.ClaimDownloadBatch(nil, "", 5, true, false, cur, 3)
		if err != nil {
			t.Fatal(err)
		}
		if len(batch) == 0 {
			break
		}
		for _, j := range batch {
			got = append(got, j.RemoteID)
		}
		last := batch[len(batch)-1]
		cur = ClaimCursor{CreatedAt: last.CreatedAt, RemoteID: last.RemoteID}
	}
	// 20 seeded - 1 completed (P004) = 19 claimed in strict ascending order.
	if len(got) != 19 {
		t.Fatalf("expected 19 claimed rows (pending+failed), got %d: %v", len(got), got)
	}
	for i := 1; i < len(got); i++ {
		if got[i] <= got[i-1] {
			t.Fatalf("out-of-order claim at %d: %v", i, got)
		}
	}
}

func TestUpsertSeedBatchUpdatesMutableFieldsSafely(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "media.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Seed two assets: PENDING1 (will stay pending) and DONE1 (will be completed + packed).
	_, err = st.UpsertSeedBatch([]SeedItem{
		{
			RemoteID: "PENDING1", SourceType: "photo",
			URL: "https://old-cdn/myorg/OLD1.jpg", PoolRel: "myorg/OLD1.jpg",
			BlogID: 2, SiteSlug: "old-slug", WPPostID: 10, DestRel: "sites/2/myorg/OLD1.jpg",
		},
		{
			RemoteID: "DONE1", SourceType: "photo",
			URL: "https://old-cdn/myorg/DONE1.jpg", PoolRel: "myorg/DONE1.jpg",
			BlogID: 2, SiteSlug: "old-slug", WPPostID: 20, DestRel: "sites/2/myorg/DONE1.jpg",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Mark DONE1 completed and packed into a sealed chunk.
	if err := st.ApplyDownloadResults([]DownloadResult{{
		RemoteID: "DONE1", Status: AssetCompleted, HTTPStatus: 200, FileSize: 1234, IncAttempt: true,
	}}); err != nil {
		t.Fatal(err)
	}
	cands, err := st.ListPackCandidates(2, 0, 10)
	if err != nil || len(cands) != 1 {
		t.Fatalf("ListPackCandidates: %+v err=%v", cands, err)
	}
	if err := st.CommitChunk(ChunkRecord{
		ChunkName: "site02_old_chunk_0001.zip", BlogID: 2, SiteSlug: "old-slug", ChunkSeq: 1,
		FilePath: "/tmp/c1.zip", FileCount: 1, TotalBytes: 1234, ZipBytes: 1300,
	}, []int64{cands[0].PlacementID}); err != nil {
		t.Fatal(err)
	}

	// Re-seed both with updated URL, source_type, pool_rel, site_slug, wp_post_id, and dest_rel.
	_, err = st.UpsertSeedBatch([]SeedItem{
		{
			RemoteID: "PENDING1", SourceType: "avatar",
			URL: "https://new-cdn/myorg/NEW1.jpg", PoolRel: "myorg/NEW1.jpg",
			BlogID: 2, SiteSlug: "pilot", WPPostID: 100, DestRel: "sites/2/myorg/NEW1.jpg",
		},
		{
			RemoteID: "DONE1", SourceType: "avatar",
			URL: "https://new-cdn/myorg/DONE1_NEW.jpg", PoolRel: "myorg/DONE1_NEW.jpg",
			BlogID: 2, SiteSlug: "pilot", WPPostID: 200, DestRel: "sites/2/myorg/DONE1_NEW.jpg",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// PENDING1: url, source_type, pool_rel, site_slug, wp_post_id, dest_rel ALL updated; status remains pending.
	var srcType, url, poolRel, status string
	if err := st.DB().QueryRow(`SELECT source_type, url, pool_rel, status FROM assets WHERE remote_id='PENDING1'`).
		Scan(&srcType, &url, &poolRel, &status); err != nil {
		t.Fatal(err)
	}
	if srcType != "avatar" || url != "https://new-cdn/myorg/NEW1.jpg" || poolRel != "myorg/NEW1.jpg" || status != AssetPending {
		t.Fatalf("PENDING1 asset mismatch: src=%q url=%q pool=%q status=%q", srcType, url, poolRel, status)
	}

	var slug, destRel string
	var wpID int64
	if err := st.DB().QueryRow(`SELECT site_slug, wp_post_id, dest_rel FROM placements WHERE blog_id=2 AND remote_id='PENDING1'`).
		Scan(&slug, &wpID, &destRel); err != nil {
		t.Fatal(err)
	}
	if slug != "pilot" || wpID != 100 || destRel != "sites/2/myorg/NEW1.jpg" {
		t.Fatalf("PENDING1 placement mismatch: slug=%q wp=%d dest=%q", slug, wpID, destRel)
	}

	// DONE1: status stays completed, pool_rel stays original (protects file on disk),
	// url/source_type/site_slug/wp_post_id update, packed dest_rel & zip_chunk stay untouched.
	if err := st.DB().QueryRow(`SELECT source_type, url, pool_rel, status FROM assets WHERE remote_id='DONE1'`).
		Scan(&srcType, &url, &poolRel, &status); err != nil {
		t.Fatal(err)
	}
	if srcType != "avatar" || url != "https://new-cdn/myorg/DONE1_NEW.jpg" || poolRel != "myorg/DONE1.jpg" || status != AssetCompleted {
		t.Fatalf("DONE1 asset mismatch: src=%q url=%q pool=%q status=%q", srcType, url, poolRel, status)
	}

	var zipChunk string
	if err := st.DB().QueryRow(`SELECT site_slug, wp_post_id, dest_rel, COALESCE(zip_chunk,'') FROM placements WHERE blog_id=2 AND remote_id='DONE1'`).
		Scan(&slug, &wpID, &destRel, &zipChunk); err != nil {
		t.Fatal(err)
	}
	if slug != "pilot" || wpID != 200 || destRel != "sites/2/myorg/DONE1.jpg" || zipChunk != "site02_old_chunk_0001.zip" {
		t.Fatalf("DONE1 placement mismatch: slug=%q wp=%d dest=%q chunk=%q", slug, wpID, destRel, zipChunk)
	}
}

func TestPruneBackupsKeepsNewestAndPreservesUnrelatedFiles(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	names := []string{
		"media-pre-seed-20260101-000001.db",
		"media-pre-seed-20260101-000002.db",
		"media-pre-seed-20260101-000003.db",
		"media-pre-seed-20260101-000004.db",
		"media-pre-seed-20260101-000005.db",
	}
	for i, n := range names {
		p := filepath.Join(dir, n)
		if err := os.WriteFile(p, []byte("db"), 0o644); err != nil {
			t.Fatal(err)
		}
		mt := base.Add(time.Duration(i) * time.Minute)
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	// Unrelated file must not be removed.
	unrelated := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(unrelated, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}

	// keep=0 disables pruning.
	if removed, err := PruneBackups(dir, 0); err != nil || removed != 0 {
		t.Fatalf("PruneBackups(0): removed=%d err=%v", removed, err)
	}

	// keep=2 deletes the 3 oldest and retains the 2 newest + unrelated file.
	removed, err := PruneBackups(dir, 2)
	if err != nil || removed != 3 {
		t.Fatalf("PruneBackups(2): removed=%d err=%v", removed, err)
	}
	for _, old := range names[:3] {
		if _, err := os.Stat(filepath.Join(dir, old)); !os.IsNotExist(err) {
			t.Errorf("expected old backup %s deleted", old)
		}
	}
	for _, kept := range names[3:] {
		if _, err := os.Stat(filepath.Join(dir, kept)); err != nil {
			t.Errorf("expected newest backup %s retained: %v", kept, err)
		}
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Errorf("unrelated file was removed: %v", err)
	}
}

func TestStreamBackfillSinceNormalizesTimezone(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "media.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	_, _ = st.UpsertSeedBatch([]SeedItem{
		{RemoteID: "S1", URL: "https://cdn/S1.jpg", PoolRel: "myorg/S1.jpg", BlogID: 1, SiteSlug: "main", DestRel: "myorg/S1.jpg"},
		{RemoteID: "S2", URL: "https://cdn/S2.jpg", PoolRel: "myorg/S2.jpg", BlogID: 1, SiteSlug: "main", DestRel: "myorg/S2.jpg"},
	})
	_ = st.ApplyDownloadResults([]DownloadResult{
		{RemoteID: "S1", Status: AssetCompleted, FileSize: 100, IncAttempt: true},
		{RemoteID: "S2", Status: AssetCompleted, FileSize: 200, IncAttempt: true},
	})
	cands, _ := st.ListPackCandidates(1, 0, 10)
	_ = st.CommitChunk(ChunkRecord{
		ChunkName: "chunk_0001.zip", BlogID: 1, SiteSlug: "main", ChunkSeq: 1,
		FilePath: "/tmp/c1.zip", FileCount: 1, TotalBytes: 100, ZipBytes: 120,
	}, []int64{cands[0].PlacementID})
	_ = st.CommitChunk(ChunkRecord{
		ChunkName: "chunk_0002.zip", BlogID: 1, SiteSlug: "main", ChunkSeq: 2,
		FilePath: "/tmp/c2.zip", FileCount: 1, TotalBytes: 200, ZipBytes: 220,
	}, []int64{cands[1].PlacementID})

	// Set exact UTC imported_at timestamps: chunk 1 at 10:00Z, chunk 2 at 12:00Z.
	_, _ = st.DB().Exec(`UPDATE chunks SET status='imported', imported_at='2026-06-01T10:00:00Z' WHERE chunk_name='chunk_0001.zip'`)
	_, _ = st.DB().Exec(`UPDATE chunks SET status='imported', imported_at='2026-06-01T12:00:00Z' WHERE chunk_name='chunk_0002.zip'`)

	// 16:30+05:30 == 11:00:00Z -> must include ONLY chunk 2 (12:00Z) and exclude chunk 1 (10:00Z).
	var got []string
	n, err := st.StreamBackfillRows(nil, "2026-06-01T16:30:00+05:30", func(r BackfillRow) error {
		got = append(got, r.RemoteID)
		return nil
	})
	if err != nil || n != 1 || got[0] != "S2" {
		t.Fatalf("expected only S2 for +05:30 offset, got n=%d ids=%v err=%v", n, got, err)
	}

	// Fractional instant 10:00:00.500Z must exclude 10:00:00Z and include 12:00:00Z.
	got = nil
	n, err = st.StreamBackfillRows(nil, "2026-06-01T10:00:00.500Z", func(r BackfillRow) error {
		got = append(got, r.RemoteID)
		return nil
	})
	if err != nil || n != 1 || got[0] != "S2" {
		t.Fatalf("expected only S2 for fractional since, got n=%d ids=%v err=%v", n, got, err)
	}

	// Invalid --since must return an error.
	if _, err := st.StreamBackfillRows(nil, "not-a-timestamp", func(r BackfillRow) error { return nil }); err == nil {
		t.Fatalf("expected error on invalid --since")
	}
}

func TestMetaTableTracksSchemaVersion(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "media.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ver, err := st.GetMeta("schema_version")
	if err != nil || ver != SchemaVersion {
		t.Fatalf("expected schema_version=%q, got %q (err=%v)", SchemaVersion, ver, err)
	}
	if missing, err := st.GetMeta("nonexistent"); err != nil || missing != "" {
		t.Fatalf("expected empty value for missing key, got %q (err=%v)", missing, err)
	}
	if err := st.SetMeta("last_note", "hello"); err != nil {
		t.Fatal(err)
	}
	if got, err := st.GetMeta("last_note"); err != nil || got != "hello" {
		t.Fatalf("expected last_note=hello, got %q (err=%v)", got, err)
	}
}

func TestStoreAutoMigratesV2ToV3AndExportsDimensions(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "legacy.db")

	// Create a legacy v2 assets table without width/height columns.
	rawDB, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = rawDB.Exec(`
CREATE TABLE assets (
    remote_id TEXT PRIMARY KEY,
    source_type TEXT NOT NULL DEFAULT 'photo',
    url TEXT NOT NULL,
    pool_rel TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending',
    attempts INTEGER NOT NULL DEFAULT 0,
    http_status INTEGER,
    error TEXT,
    mime_type TEXT,
    file_size INTEGER,
    etag TEXT,
    rmt_created TEXT,
    rmt_modified TEXT,
    downloaded_at TEXT,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
INSERT INTO assets (remote_id, url, pool_rel, status, created_at, updated_at)
VALUES ('OLD1', 'https://cdn/OLD1.jpg', 'myorg/OLD1.jpg', 'pending', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z');
`)
	_ = rawDB.Close()
	if err != nil {
		t.Fatal(err)
	}

	// Opening via store.Open must seamlessly add width/height and bump schema_version.
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open legacy DB: %v", err)
	}
	defer st.Close()

	ver, err := st.GetMeta("schema_version")
	if err != nil || ver != SchemaVersion {
		t.Fatalf("expected schema_version=%q, got %q (err=%v)", SchemaVersion, ver, err)
	}

	// Seed a placement + another photo with initial width/height, then update dimensions on download.
	if _, err := st.UpsertSeedBatch([]SeedItem{
		{RemoteID: "OLD1", URL: "https://cdn/OLD1.jpg", PoolRel: "myorg/OLD1.jpg", Width: 800, Height: 600, BlogID: 1, SiteSlug: "main", DestRel: "myorg/OLD1.jpg"},
		{RemoteID: "NEW1", URL: "https://cdn/NEW1.png", PoolRel: "myorg/NEW1.png", Width: 100, Height: 200, BlogID: 1, SiteSlug: "main", DestRel: "myorg/NEW1.png"},
	}); err != nil {
		t.Fatal(err)
	}

	// Download result overrides OLD1 dimensions with verified binary dimensions and keeps NEW1's seeded dims when 0.
	if err := st.ApplyDownloadResults([]DownloadResult{
		{RemoteID: "OLD1", Status: AssetCompleted, HTTPStatus: 200, FileSize: 4096, Width: 1920, Height: 1080, MimeType: "image/jpeg", IncAttempt: true},
		{RemoteID: "NEW1", Status: AssetCompleted, HTTPStatus: 200, FileSize: 2048, Width: 0, Height: 0, MimeType: "image/png", IncAttempt: true},
	}); err != nil {
		t.Fatal(err)
	}

	cands, err := st.ListPackCandidates(1, 0, 10)
	if err != nil || len(cands) != 2 {
		t.Fatalf("ListPackCandidates: %+v err=%v", cands, err)
	}
	if err := st.CommitChunk(ChunkRecord{
		ChunkName: "chunk_0001.zip", BlogID: 1, SiteSlug: "main", ChunkSeq: 1,
		FilePath: "/tmp/c1.zip", FileCount: 2, TotalBytes: 6144, ZipBytes: 6300,
	}, []int64{cands[0].PlacementID, cands[1].PlacementID}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`UPDATE chunks SET status='imported', imported_at='2026-06-01T12:00:00Z' WHERE chunk_name='chunk_0001.zip'`); err != nil {
		t.Fatal(err)
	}

	byID := make(map[string]BackfillRow)
	if _, err := st.StreamBackfillRows(nil, "", func(r BackfillRow) error {
		byID[r.RemoteID] = r
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := byID["OLD1"]; got.Width != 1920 || got.Height != 1080 || got.FileSize != 4096 {
		t.Fatalf("OLD1 backfill mismatch: %+v", got)
	}
	if got := byID["NEW1"]; got.Width != 100 || got.Height != 200 || got.FileSize != 2048 {
		t.Fatalf("NEW1 backfill mismatch: %+v", got)
	}
}
