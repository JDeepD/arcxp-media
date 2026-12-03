package store

import (
	"os"
	"path/filepath"
	"testing"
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
