package packer

import (
	"archive/zip"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jdeepd/arcxp-media/internal/config"
	"github.com/jdeepd/arcxp-media/internal/lockfile"
	"github.com/jdeepd/arcxp-media/internal/store"
)

func TestPackSingleSiteChunkNaming(t *testing.T) {
	dir := t.TempDir()
	poolDir := filepath.Join(dir, "pool")
	zipsDir := filepath.Join(dir, "output_zips")
	st, err := store.Open(filepath.Join(dir, "media.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	full := filepath.Join(poolDir, "myorg", "HERO.jpg")
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte("hero-image"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := st.UpsertSeedBatch([]store.SeedItem{{
		RemoteID: "HERO", URL: "https://cdn/myorg/HERO.jpg", PoolRel: "myorg/HERO.jpg",
		BlogID: 1, SiteSlug: "main", DestRel: "myorg/HERO.jpg",
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`UPDATE assets SET status='completed', file_size=10`); err != nil {
		t.Fatal(err)
	}

	reg, _ := config.LoadSiteRegistry("")
	sum, err := Pack(context.Background(), st, Options{
		PoolDir:     poolDir,
		ZipsDir:     zipsDir,
		Sites:       reg.All(),
		ChunkSizeMB: 10,
		Multisite:   reg.IsMultisite(),
		Validator:   NewValidator(2048, DefaultAllowExt, "", false),
	})
	if err != nil || sum.ChunksPacked != 1 || sum.FilesPacked != 1 {
		t.Fatalf("single-site Pack failed: %+v, err=%v", sum, err)
	}
	if _, err := os.Stat(filepath.Join(zipsDir, "chunk_0001.zip")); err != nil {
		t.Fatalf("expected single-site chunk_0001.zip: %v", err)
	}
}

func TestPackMultisiteVIPRulesAndZipStructure(t *testing.T) {
	dir := t.TempDir()
	poolDir := filepath.Join(dir, "pool")
	zipsDir := filepath.Join(dir, "output_zips")
	st, err := store.Open(filepath.Join(dir, "media.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	writePool := func(rel string, body string) {
		full := filepath.Join(poolDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writePool("myorg/SHARED.JPG", "shared-image-bytes")
	writePool("myorg/BAD.jfif", "jfif-image-bytes")
	writePool("myorg/BOGUS.000", "bogus-ext-bytes")
	writePool("myorg/EMPTY.jpg", "")
	writePool("myorg/.hidden.jpg", "hidden-bytes")
	longName := "myorg/" + strings.Repeat("A", 245) + ".jpg"
	writePool(longName, "too-long-path")

	items := []store.SeedItem{
		{RemoteID: "SHARED", URL: "https://cdn/myorg/SHARED.JPG", PoolRel: "myorg/SHARED.JPG", BlogID: 1, SiteSlug: "root", DestRel: "myorg/SHARED.JPG"},
		{RemoteID: "SHARED", URL: "https://cdn/myorg/SHARED.JPG", PoolRel: "myorg/SHARED.JPG", BlogID: 2, SiteSlug: "pilot", DestRel: "sites/2/myorg/SHARED.JPG"},
		{RemoteID: "JFIF", URL: "https://cdn/myorg/BAD.jfif", PoolRel: "myorg/BAD.jfif", BlogID: 2, SiteSlug: "pilot", DestRel: "sites/2/myorg/BAD.jfif"},
		{RemoteID: "BOGUS", URL: "https://cdn/myorg/BOGUS.000", PoolRel: "myorg/BOGUS.000", BlogID: 2, SiteSlug: "pilot", DestRel: "sites/2/myorg/BOGUS.000"},
		{RemoteID: "EMPTY", URL: "https://cdn/myorg/EMPTY.jpg", PoolRel: "myorg/EMPTY.jpg", BlogID: 2, SiteSlug: "pilot", DestRel: "sites/2/myorg/EMPTY.jpg"},
		{RemoteID: "HIDDEN", URL: "https://cdn/myorg/.hidden.jpg", PoolRel: "myorg/.hidden.jpg", BlogID: 2, SiteSlug: "pilot", DestRel: "sites/2/myorg/.hidden.jpg"},
		{RemoteID: "LONG", URL: "https://cdn/" + longName, PoolRel: longName, BlogID: 2, SiteSlug: "pilot", DestRel: "sites/2/" + longName},
		{RemoteID: "MISSING", URL: "https://cdn/myorg/MISSING.jpg", PoolRel: "myorg/MISSING.jpg", BlogID: 2, SiteSlug: "pilot", DestRel: "sites/2/myorg/MISSING.jpg"},
	}
	if _, err := st.UpsertSeedBatch(items); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`UPDATE assets SET status='completed', file_size=20`); err != nil {
		t.Fatal(err)
	}

	reg, err := config.NewSiteRegistry([]config.Site{
		{BlogID: 1, Slug: "root", Name: "Root"},
		{BlogID: 2, Slug: "pilot", Name: "Pilot"},
	}, true)
	if err != nil {
		t.Fatal(err)
	}

	sum, err := Pack(context.Background(), st, Options{
		PoolDir:     poolDir,
		ZipsDir:     zipsDir,
		Sites:       reg.All(),
		ChunkSizeMB: 10,
		Jobs:        2,
		Multisite:   true,
		Validator:   NewValidator(2048, DefaultAllowExt, "", false),
	})
	if err != nil {
		t.Fatalf("Pack: %v", err)
	}
	if sum.ChunksPacked != 2 || sum.FilesPacked != 2 || sum.FilesSkipped != 6 {
		t.Fatalf("unexpected pack summary: %+v", sum)
	}

	zr1, err := zip.OpenReader(filepath.Join(zipsDir, "site01_root_chunk_0001.zip"))
	if err != nil {
		t.Fatalf("open blog 1 zip: %v", err)
	}
	defer zr1.Close()
	if len(zr1.File) != 1 || zr1.File[0].Name != "uploads/myorg/SHARED.JPG" || zr1.File[0].Method != zip.Store {
		t.Fatalf("unexpected blog 1 zip entry: %+v", zr1.File[0])
	}

	zr2, err := zip.OpenReader(filepath.Join(zipsDir, "site02_pilot_chunk_0001.zip"))
	if err != nil {
		t.Fatalf("open blog 2 zip: %v", err)
	}
	defer zr2.Close()
	if len(zr2.File) != 1 || zr2.File[0].Name != "uploads/sites/2/myorg/SHARED.JPG" {
		t.Fatalf("unexpected blog 2 zip entry: %+v", zr2.File[0])
	}

	csvPath := filepath.Join(dir, "skipped.csv")
	n, err := WriteSkippedCSV(st, []int{2}, csvPath)
	if err != nil || n != 6 {
		t.Fatalf("WriteSkippedCSV: n=%d err=%v", n, err)
	}

	// Re-queue .jfif and pack with --extra-ext jfif -> monotonic chunk 0002.
	if _, err := st.DB().Exec(`UPDATE placements SET zip_chunk=NULL WHERE zip_chunk='SKIPPED:disallowed-ext:.jfif'`); err != nil {
		t.Fatal(err)
	}
	b2, _ := reg.ResolveTargets("pilot", "")
	sum2, err := Pack(context.Background(), st, Options{
		PoolDir:     poolDir,
		ZipsDir:     zipsDir,
		Sites:       b2,
		ChunkSizeMB: 10,
		Multisite:   true,
		Validator:   NewValidator(2048, DefaultAllowExt, "jfif", false),
	})
	if err != nil || sum2.ChunksPacked != 1 || sum2.FilesPacked != 1 {
		t.Fatalf("second pack with --extra-ext jfif: %+v, err=%v", sum2, err)
	}
	if _, err := os.Stat(filepath.Join(zipsDir, "site02_pilot_chunk_0002.zip")); err != nil {
		t.Fatalf("expected monotonic chunk 0002: %v", err)
	}
}

func TestPackRejectsUnsafePoolRel(t *testing.T) {
	dir := t.TempDir()
	poolDir := filepath.Join(dir, "pool")
	zipsDir := filepath.Join(dir, "zips")
	if err := os.MkdirAll(poolDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Place a secret file outside poolDir that "../secret.jpg" would reach without SafeJoin.
	if err := os.WriteFile(filepath.Join(dir, "secret.jpg"), []byte("top-secret-outside-pool"), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(filepath.Join(dir, "media.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	_, err = st.UpsertSeedBatch([]store.SeedItem{
		{RemoteID: "ESC", URL: "https://cdn/x.jpg", PoolRel: "../secret.jpg", BlogID: 1, SiteSlug: "main", DestRel: "myorg/secret.jpg"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`UPDATE assets SET status='completed', file_size=23`); err != nil {
		t.Fatal(err)
	}

	sum, err := Pack(context.Background(), st, Options{
		PoolDir:     poolDir,
		ZipsDir:     zipsDir,
		Sites:       config.DefaultSingleSite,
		ChunkSizeMB: 10,
		Validator:   NewValidator(2048, DefaultAllowExt, "", false),
	})
	if err != nil {
		t.Fatalf("Pack: %v", err)
	}
	if sum.ChunksPacked != 0 || sum.FilesPacked != 0 || sum.FilesSkipped != 1 {
		t.Fatalf("expected unsafe pool_rel skipped, got %+v", sum)
	}
	if len(sum.Sites) != 1 || sum.Sites[0].SkipReasons["unsafe-pool-path"] != 1 {
		t.Fatalf("expected skip reason unsafe-pool-path, got %+v", sum.Sites)
	}
}

func TestPackLockPreventsConcurrentRun(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "media.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	held, err := lockfile.AcquireForDB(dbPath, "pack")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()

	if _, err := Pack(context.Background(), st, Options{
		PoolDir:     filepath.Join(dir, "pool"),
		ZipsDir:     filepath.Join(dir, "zips"),
		Sites:       config.DefaultSingleSite,
		ChunkSizeMB: 10,
		Validator:   NewValidator(2048, DefaultAllowExt, "", false),
	}); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("expected pack lock contention error, got %v", err)
	}
}

func TestPackMarksDuplicateDestRelSkippedAcrossRunAndDelta(t *testing.T) {
	dir := t.TempDir()
	poolDir := filepath.Join(dir, "pool")
	zipsDir := filepath.Join(dir, "zips")
	if err := os.MkdirAll(filepath.Join(poolDir, "myorg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(poolDir, "myorg", "SAME.jpg"), []byte("jpeg-bytes-123"), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(filepath.Join(dir, "media.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Two distinct remote_ids mapping to the exact same dest_rel on blog 1.
	_, err = st.UpsertSeedBatch([]store.SeedItem{
		{RemoteID: "R1", URL: "https://cdn/myorg/SAME.jpg", PoolRel: "myorg/SAME.jpg", BlogID: 1, SiteSlug: "main", DestRel: "myorg/SAME.jpg"},
		{RemoteID: "R2", URL: "https://cdn/myorg/SAME.jpg", PoolRel: "myorg/SAME.jpg", BlogID: 1, SiteSlug: "main", DestRel: "myorg/SAME.jpg"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`UPDATE assets SET status='completed', file_size=14`); err != nil {
		t.Fatal(err)
	}

	// First pack: R1 packed into chunk_0001.zip, R2 marked SKIPPED:duplicate-dest (no premature 2nd chunk).
	sum1, err := Pack(context.Background(), st, Options{
		PoolDir:     poolDir,
		ZipsDir:     zipsDir,
		Sites:       config.DefaultSingleSite,
		ChunkSizeMB: 10,
		Validator:   NewValidator(2048, DefaultAllowExt, "", false),
	})
	if err != nil {
		t.Fatalf("first Pack: %v", err)
	}
	if sum1.ChunksPacked != 1 || sum1.FilesPacked != 1 || sum1.FilesSkipped != 1 {
		t.Fatalf("expected 1 chunk, 1 packed, 1 skipped, got %+v", sum1)
	}
	if sum1.Sites[0].SkipReasons["duplicate-dest"] != 1 {
		t.Fatalf("expected duplicate-dest skip reason, got %+v", sum1.Sites[0].SkipReasons)
	}

	// Delta seed a 3rd remote_id with the same dest_rel -> second Pack must also mark it SKIPPED:duplicate-dest.
	_, err = st.UpsertSeedBatch([]store.SeedItem{
		{RemoteID: "R3", URL: "https://cdn/myorg/SAME.jpg", PoolRel: "myorg/SAME.jpg", BlogID: 1, SiteSlug: "main", DestRel: "myorg/SAME.jpg"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`UPDATE assets SET status='completed', file_size=14 WHERE remote_id='R3'`); err != nil {
		t.Fatal(err)
	}
	sum2, err := Pack(context.Background(), st, Options{
		PoolDir:     poolDir,
		ZipsDir:     zipsDir,
		Sites:       config.DefaultSingleSite,
		ChunkSizeMB: 10,
		Validator:   NewValidator(2048, DefaultAllowExt, "", false),
	})
	if err != nil {
		t.Fatalf("second Pack: %v", err)
	}
	if sum2.ChunksPacked != 0 || sum2.FilesPacked != 0 || sum2.FilesSkipped != 1 || sum2.Sites[0].SkipReasons["duplicate-dest"] != 1 {
		t.Fatalf("expected delta duplicate skipped without new chunk, got %+v", sum2)
	}
}

func TestPackMaxChunksAndFromPool(t *testing.T) {
	dir := t.TempDir()
	poolDir := filepath.Join(dir, "pool")
	zipsDir := filepath.Join(dir, "zips")
	st, err := store.Open(filepath.Join(dir, "media.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var items []store.SeedItem
	for _, id := range []string{"P1", "P2", "P3", "P4", "P5"} {
		rel := "myorg/" + id + ".jpg"
		full := filepath.Join(poolDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("jpeg-"+id), 0o644); err != nil {
			t.Fatal(err)
		}
		items = append(items, store.SeedItem{RemoteID: id, URL: "https://cdn/" + rel, PoolRel: rel})
	}
	if _, err := st.UpsertSeedBatch(items); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`UPDATE assets SET status='completed', file_size=7`); err != nil {
		t.Fatal(err)
	}

	// Pack 1 chunk of 2 files directly from pool/ with ChunkSizeMB=0.
	sum1, err := Pack(context.Background(), st, Options{
		PoolDir:          poolDir,
		ZipsDir:          zipsDir,
		Sites:            config.DefaultSingleSite,
		ChunkSizeMB:      0,
		MaxFilesPerChunk: 2,
		MaxChunks:        1,
		FromPool:         true,
		Validator:        NewValidator(2048, DefaultAllowExt, "", false),
	})
	if err != nil {
		t.Fatalf("Pack 1: %v", err)
	}
	if sum1.ChunksPacked != 1 || sum1.FilesPacked != 2 || len(sum1.PackedChunks) != 1 {
		t.Fatalf("unexpected Pack 1 summary: %+v", sum1)
	}
	if _, err := os.Stat(filepath.Join(zipsDir, "chunk_0001.zip")); err != nil {
		t.Fatalf("expected chunk_0001.zip: %v", err)
	}

	// Pack remaining with MaxTotalFiles=2 -> 1 chunk of 2 files (chunk_0002.zip), leaving P5 unpacked.
	sum2, err := Pack(context.Background(), st, Options{
		PoolDir:          poolDir,
		ZipsDir:          zipsDir,
		Sites:            config.DefaultSingleSite,
		ChunkSizeMB:      0,
		MaxFilesPerChunk: 10,
		MaxTotalFiles:    2,
		FromPool:         true,
		Validator:        NewValidator(2048, DefaultAllowExt, "", false),
	})
	if err != nil {
		t.Fatalf("Pack 2: %v", err)
	}
	if sum2.ChunksPacked != 1 || sum2.FilesPacked != 2 {
		t.Fatalf("unexpected Pack 2 summary: %+v", sum2)
	}
	var plCount int
	_ = st.DB().QueryRow(`SELECT COUNT(*) FROM placements`).Scan(&plCount)
	if plCount != 4 {
		t.Fatalf("expected 4 placements materialized so far, got %d", plCount)
	}
}
