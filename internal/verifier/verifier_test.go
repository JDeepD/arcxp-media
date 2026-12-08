package verifier

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jdeepd/arcxp-media/internal/lockfile"
	"github.com/jdeepd/arcxp-media/internal/store"
)

func makeJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: uint8((x * 7) % 255), G: uint8((y * 11) % 255), B: 120, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

func makePNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func makeGIF(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewPaletted(image.Rect(0, 0, w, h), color.Palette{color.Black, color.White})
	var buf bytes.Buffer
	if err := gif.Encode(&buf, img, nil); err != nil {
		t.Fatalf("encode gif: %v", err)
	}
	return buf.Bytes()
}

func makeAnimatedWebPStub() []byte {
	// Minimal RIFF WEBP VP8X header with animation bit (0x02) set at byte 20.
	b := make([]byte, 30)
	copy(b[0:4], "RIFF")
	b[4] = 22 // RIFF payload size
	copy(b[8:12], "WEBP")
	copy(b[12:16], "VP8X")
	b[16] = 10   // VP8X chunk size
	b[20] = 0x02 // animation flag bit
	return b
}

func md5Hex(b []byte) string {
	sum := md5.Sum(b)
	return hex.EncodeToString(sum[:])
}

func writePoolFile(t *testing.T, poolDir, rel string, data []byte) string {
	t.Helper()
	p := filepath.Join(poolDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func seedCompleted(t *testing.T, st *store.Store, rid, rel, mime, etag string, size int64) {
	t.Helper()
	if _, err := st.UpsertSeedBatch([]store.SeedItem{{
		RemoteID: rid,
		URL:      "https://cdn.example/" + rel,
		PoolRel:  rel,
		MimeType: mime,
	}}); err != nil {
		t.Fatalf("seed %s: %v", rid, err)
	}
	if err := st.ApplyDownloadResults([]store.DownloadResult{{
		RemoteID:   rid,
		Status:     store.AssetCompleted,
		HTTPStatus: 200,
		FileSize:   size,
		MimeType:   mime,
		ETag:       etag,
		IncAttempt: true,
	}}); err != nil {
		t.Fatalf("complete %s: %v", rid, err)
	}
}

func TestVerifierAllModesAndRequeue(t *testing.T) {
	dir := t.TempDir()
	poolDir := filepath.Join(dir, "pool")
	st, err := store.Open(filepath.Join(dir, "media.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// 1. Valid JPEG (quoted uppercase ETag + image/pjpeg MIME).
	validJPG := makeJPEG(t, 64, 48)
	writePoolFile(t, poolDir, "org/VALID_JPG.jpg", validJPG)
	seedCompleted(t, st, "VALID_JPG", "org/VALID_JPG.jpg", "image/pjpeg", `"`+strings.ToUpper(md5Hex(validJPG))+`"`, int64(len(validJPG)))

	// 2. Valid PNG (multipart ETag + image/x-png MIME — passes, increments OKUnverified & MultipartETag).
	validPNG := makePNG(t, 32, 32)
	writePoolFile(t, poolDir, "org/VALID_PNG.png", validPNG)
	seedCompleted(t, st, "VALID_PNG", "org/VALID_PNG.png", "image/x-png", "1234567890abcdef1234567890abcdef-2", int64(len(validPNG)))

	// 3. Valid GIF (empty ETag — passes, increments OKUnverified & MissingETag).
	validGIF := makeGIF(t, 16, 16)
	writePoolFile(t, poolDir, "org/VALID_GIF.gif", validGIF)
	seedCompleted(t, st, "VALID_GIF", "org/VALID_GIF.gif", "image/gif", "", int64(len(validGIF)))

	// 4. Valid JPEG with weak ETag W/"..." — passes, increments WeakETag & OKUnverified.
	weakJPG := makeJPEG(t, 20, 20)
	writePoolFile(t, poolDir, "org/WEAK_JPG.jpg", weakJPG)
	seedCompleted(t, st, "WEAK_JPG", "org/WEAK_JPG.jpg", "image/jpeg", `W/"`+md5Hex(weakJPG)+`"`, int64(len(weakJPG)))

	// 5. Valid JPEG stored with application/octet-stream MIME (magic bytes trigger decode).
	octetJPG := makeJPEG(t, 24, 24)
	writePoolFile(t, poolDir, "org/OCTET_JPG.jpg", octetJPG)
	seedCompleted(t, st, "OCTET_JPG", "org/OCTET_JPG.jpg", "application/octet-stream", md5Hex(octetJPG), int64(len(octetJPG)))

	// 6. Non-image application/octet-stream (plain text) — skipped cleanly by decoder.
	octetOther := []byte("plain non-image payload")
	writePoolFile(t, poolDir, "org/OCTET_TXT.bin", octetOther)
	seedCompleted(t, st, "OCTET_TXT", "org/OCTET_TXT.bin", "application/octet-stream", md5Hex(octetOther), int64(len(octetOther)))

	// 7. Non-image (PSD saved as .jpg) — valid MD5, skipped by decoder without error.
	psdBytes := []byte("8BPS\x00\x01\x00\x00\x00\x00\x00\x00fake-psd-body")
	writePoolFile(t, poolDir, "org/VALID_PSD.jpg", psdBytes)
	seedCompleted(t, st, "VALID_PSD", "org/VALID_PSD.jpg", "image/vnd.adobe.photoshop", md5Hex(psdBytes), int64(len(psdBytes)))

	// 8. Animated WebP — reported as DecodeUnsupported (NOT DecodeFailed).
	animWebP := makeAnimatedWebPStub()
	writePoolFile(t, poolDir, "org/ANIM.webp", animWebP)
	seedCompleted(t, st, "ANIM_WEBP", "org/ANIM.webp", "image/webp", md5Hex(animWebP), int64(len(animWebP)))

	// 9. Oversized valid PNG (2000x1000 = 2 MP) — skipped when MaxDecodeMP = 1.
	bigPNG := makePNG(t, 2000, 1000)
	writePoolFile(t, poolDir, "org/BIG_PNG.png", bigPNG)
	seedCompleted(t, st, "BIG_PNG", "org/BIG_PNG.png", "image/png", md5Hex(bigPNG), int64(len(bigPNG)))

	// 10. Missing file.
	seedCompleted(t, st, "MISSING_1", "org/MISSING_1.jpg", "image/jpeg", md5Hex(validJPG), int64(len(validJPG)))

	// 11. Empty (0-byte) file on disk.
	emptyPath := writePoolFile(t, poolDir, "org/EMPTY_1.jpg", []byte{})
	seedCompleted(t, st, "EMPTY_1", "org/EMPTY_1.jpg", "image/jpeg", md5Hex(validJPG), int64(len(validJPG)))

	// 12. Size mismatch (truncated on disk compared to DB).
	sizeBadPath := writePoolFile(t, poolDir, "org/SIZE_BAD.jpg", validJPG[:len(validJPG)/2])
	seedCompleted(t, st, "SIZE_BAD", "org/SIZE_BAD.jpg", "image/jpeg", md5Hex(validJPG), int64(len(validJPG)))

	// 13. MD5 mismatch (exact same byte length, flipped byte).
	flippedJPG := append([]byte(nil), validJPG...)
	flippedJPG[len(flippedJPG)/2] ^= 0xff
	md5BadPath := writePoolFile(t, poolDir, "org/MD5_BAD.jpg", flippedJPG)
	seedCompleted(t, st, "MD5_BAD", "org/MD5_BAD.jpg", "image/jpeg", md5Hex(validJPG), int64(len(validJPG)))

	// 14. Upstream-corrupt truncated JPEG whose MD5 MATCHES Arc's ETag (decode_failed, never requeued).
	truncJPG := validJPG[:len(validJPG)/2]
	truncPath := writePoolFile(t, poolDir, "org/UPSTREAM_CORRUPT_JPG.jpg", truncJPG)
	seedCompleted(t, st, "UPSTREAM_CORRUPT_JPG", "org/UPSTREAM_CORRUPT_JPG.jpg", "image/jpeg", md5Hex(truncJPG), int64(len(truncJPG)))

	// 15. Corrupt PNG with NO ETag (reported as decode_failed_unverified, never blindly requeued).
	corruptPNG := append([]byte(nil), validPNG...)
	corruptPNG[len(corruptPNG)-15] ^= 0xff
	corruptPNGPath := writePoolFile(t, poolDir, "org/UNVERIF_CORRUPT_PNG.png", corruptPNG)
	seedCompleted(t, st, "UNVERIF_CORRUPT_PNG", "org/UNVERIF_CORRUPT_PNG.png", "image/png", "", int64(len(corruptPNG)))

	// 16. Directory at pool path -> ReasonNotFile (counted in NotFile, NOT ReadError).
	if err := os.MkdirAll(filepath.Join(poolDir, "org", "IS_DIR.jpg"), 0o755); err != nil {
		t.Fatal(err)
	}
	seedCompleted(t, st, "IS_DIR", "org/IS_DIR.jpg", "image/jpeg", "", 100)

	// --- Pass 1: ModeStat (read-only) ---
	statRes, err := New(st, Options{
		PoolDir:     poolDir,
		Mode:        ModeStat,
		Concurrency: 4,
	}).Run(context.Background())
	if err != nil {
		t.Fatalf("ModeStat Run: %v", err)
	}
	if statRes.Checked != 16 || statRes.Missing != 1 || statRes.EmptyFile != 1 || statRes.SizeMismatch != 1 || statRes.NotFile != 1 || statRes.ReadError != 0 || statRes.OK != 12 || statRes.BytesRead != 0 {
		t.Fatalf("unexpected ModeStat stats: %+v", statRes)
	}

	// --- Pass 2: ModeHash (read-only) ---
	hashRes, err := New(st, Options{
		PoolDir:     poolDir,
		Mode:        ModeHash,
		Concurrency: 4,
	}).Run(context.Background())
	if err != nil {
		t.Fatalf("ModeHash Run: %v", err)
	}
	if hashRes.Checked != 16 || hashRes.MD5Mismatch != 1 || hashRes.MD5Matched != 7 || hashRes.MultipartETag != 1 || hashRes.WeakETag != 1 || hashRes.MissingETag != 2 || hashRes.OK != 11 || hashRes.OKUnverified != 4 {
		t.Fatalf("unexpected ModeHash stats: %+v", hashRes)
	}

	// --- Pass 3: ModeDecode + Requeue + CSV Report ---
	reportPath := filepath.Join(dir, "reports", "issues.csv")
	decRes, err := New(st, Options{
		PoolDir:     poolDir,
		Mode:        ModeDecode,
		MaxDecodeMP: 1,
		Concurrency: 4,
		Requeue:     true,
		MaxRequeue:  100,
		ReportPath:  reportPath,
	}).Run(context.Background())
	if err != nil {
		t.Fatalf("ModeDecode Run: %v", err)
	}

	if decRes.Checked != 16 ||
		decRes.OK != 9 ||
		decRes.OKUnverified != 3 || // VALID_PNG, VALID_GIF, WEAK_JPG
		decRes.DecodeOK != 5 || // VALID_JPG, VALID_PNG, VALID_GIF, WEAK_JPG, OCTET_JPG
		decRes.DecodeFailed != 2 || // UPSTREAM_CORRUPT_JPG, UNVERIF_CORRUPT_PNG
		decRes.DecodeUnsupported != 1 || // ANIM_WEBP
		decRes.DecodeSkippedNonImage != 2 || // OCTET_TXT, VALID_PSD
		decRes.DecodeSkippedTooLarge != 1 || // BIG_PNG
		decRes.Missing != 1 ||
		decRes.EmptyFile != 1 ||
		decRes.SizeMismatch != 1 ||
		decRes.MD5Mismatch != 1 ||
		decRes.NotFile != 1 ||
		decRes.Requeued != 4 || // MISSING_1, EMPTY_1, SIZE_BAD, MD5_BAD
		decRes.RequeueSkipped != 0 ||
		decRes.RequeueErrors != 0 {
		t.Fatalf("unexpected ModeDecode stats: %+v", decRes)
	}

	// Verify corrupt files were deleted from disk so download won't skip-existing them.
	for _, p := range []string{emptyPath, sizeBadPath, md5BadPath} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("expected corrupt file %s to be deleted on --requeue, stat err=%v", p, err)
		}
	}

	// Verify upstream-corrupt files were NOT deleted.
	for _, p := range []string{truncPath, corruptPNGPath} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("upstream-corrupt file %s should NOT be deleted: %v", p, err)
		}
	}

	// Verify CSV report content (1 header + 7 issue rows).
	f, err := os.Open(reportPath)
	if err != nil {
		t.Fatalf("open report csv: %v", err)
	}
	defer f.Close()
	recs, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatalf("parse report csv: %v", err)
	}
	if len(recs) != 8 {
		t.Fatalf("expected 8 CSV lines (header + 7 issues), got %d: %v", len(recs), recs)
	}
	reasonByID := make(map[string]string)
	requeuedByID := make(map[string]string)
	for _, row := range recs[1:] {
		reasonByID[row[0]] = row[2]
		requeuedByID[row[0]] = row[9]
	}
	if reasonByID["UPSTREAM_CORRUPT_JPG"] != ReasonDecodeFailed || requeuedByID["UPSTREAM_CORRUPT_JPG"] != "false" {
		t.Fatalf("expected UPSTREAM_CORRUPT_JPG decode_failed/false, got %s/%s", reasonByID["UPSTREAM_CORRUPT_JPG"], requeuedByID["UPSTREAM_CORRUPT_JPG"])
	}
	if reasonByID["UNVERIF_CORRUPT_PNG"] != ReasonDecodeFailedUnverif || requeuedByID["UNVERIF_CORRUPT_PNG"] != "false" {
		t.Fatalf("expected UNVERIF_CORRUPT_PNG decode_failed_unverified/false, got %s/%s", reasonByID["UNVERIF_CORRUPT_PNG"], requeuedByID["UNVERIF_CORRUPT_PNG"])
	}
	if reasonByID["IS_DIR"] != ReasonNotFile || requeuedByID["IS_DIR"] != "false" {
		t.Fatalf("expected IS_DIR not_a_file/false, got %s/%s", reasonByID["IS_DIR"], requeuedByID["IS_DIR"])
	}
	for _, id := range []string{"MISSING_1", "EMPTY_1", "SIZE_BAD", "MD5_BAD"} {
		if requeuedByID[id] != "true" {
			t.Fatalf("expected CSV requeued=true for %s, got %q", id, requeuedByID[id])
		}
	}
}

func TestVerifierRequeueGuardsPackedSharedCircuitBreakerAndLocks(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "media.db")
	poolDir := filepath.Join(dir, "pool")
	if err := os.MkdirAll(poolDir, 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// 1. Refuses empty pool directory with --requeue (C1).
	if _, err := New(st, Options{PoolDir: poolDir, Mode: ModeHash, Requeue: true}).Run(context.Background()); err == nil {
		t.Fatalf("expected error refusing --requeue on empty pool dir")
	}

	// 2. Refuses missing pool directory even in read-only mode.
	if _, err := New(st, Options{PoolDir: filepath.Join(dir, "does-not-exist"), Mode: ModeHash}).Run(context.Background()); err == nil {
		t.Fatalf("expected error on missing pool dir")
	}

	validJPG := makeJPEG(t, 32, 32)
	flipped := append([]byte(nil), validJPG...)
	flipped[len(flipped)/2] ^= 0xff

	// Seed an already-packed asset with corrupt bytes on disk.
	packedPath := writePoolFile(t, poolDir, "org/PACKED_BAD.jpg", flipped)
	if _, err := st.UpsertSeedBatch([]store.SeedItem{{
		RemoteID: "PACKED_BAD", URL: "https://cdn.example/org/PACKED_BAD.jpg",
		PoolRel: "org/PACKED_BAD.jpg", BlogID: 1, SiteSlug: "main", DestRel: "org/PACKED_BAD.jpg",
	}}); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyDownloadResults([]store.DownloadResult{{
		RemoteID: "PACKED_BAD", Status: store.AssetCompleted, HTTPStatus: 200,
		FileSize: int64(len(validJPG)), MimeType: "image/jpeg", ETag: md5Hex(validJPG), IncAttempt: true,
	}}); err != nil {
		t.Fatal(err)
	}
	var pID int64
	if err := st.DB().QueryRow(`SELECT id FROM placements WHERE remote_id = 'PACKED_BAD'`).Scan(&pID); err != nil {
		t.Fatal(err)
	}
	if err := st.CommitChunk(store.ChunkRecord{
		ChunkName: "chunk_0001.zip", BlogID: 1, SiteSlug: "main", ChunkSeq: 1,
		FilePath: "/tmp/chunk_0001.zip", FileCount: 1, TotalBytes: int64(len(validJPG)), ZipBytes: int64(len(validJPG)),
	}, []int64{pID}); err != nil {
		t.Fatal(err)
	}

	// Seed two sibling assets sharing the same pool_rel, where one has mismatched ETag.
	sharedPath := writePoolFile(t, poolDir, "org/SHARED.jpg", validJPG)
	seedCompleted(t, st, "SHARED_A", "org/SHARED.jpg", "image/jpeg", md5Hex(validJPG), int64(len(validJPG)))
	seedCompleted(t, st, "SHARED_B", "org/SHARED.jpg", "image/jpeg", md5Hex(flipped), int64(len(validJPG)))

	// Run --requeue: both PACKED_BAD and SHARED_B must be skipped AND their files restored!
	res, err := New(st, Options{
		PoolDir: poolDir, Mode: ModeHash, Requeue: true, MaxRequeue: 10,
	}).Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Requeued != 0 || res.RequeueSkipped != 2 {
		t.Fatalf("expected Requeued=0 RequeueSkipped=2, got %+v", res)
	}
	if _, err := os.Stat(packedPath); err != nil {
		t.Fatalf("PACKED_BAD file should have been restored from quarantine: %v", err)
	}
	if _, err := os.Stat(sharedPath); err != nil {
		t.Fatalf("SHARED file should have been restored from quarantine: %v", err)
	}

	// 3. Test lock contention for BOTH download and pack locks (H2).
	dlLock, err := lockfile.AcquireForDB(dbPath, "download")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(st, Options{PoolDir: poolDir, Mode: ModeHash}).Run(context.Background()); err != nil {
		dlLock.Release()
		t.Fatalf("read-only verify should not contend on download lock: %v", err)
	}
	if _, err := New(st, Options{PoolDir: poolDir, Mode: ModeHash, Requeue: true}).Run(context.Background()); err == nil {
		dlLock.Release()
		t.Fatalf("expected download lock contention on --requeue")
	}
	dlLock.Release()

	packLock, err := lockfile.AcquireForDB(dbPath, "pack")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(st, Options{PoolDir: poolDir, Mode: ModeHash, Requeue: true}).Run(context.Background()); err == nil {
		packLock.Release()
		t.Fatalf("expected pack lock contention on --requeue")
	}
	packLock.Release()

	// 4. Test --max-requeue circuit breaker (C1).
	seedCompleted(t, st, "CB_1", "org/CB_1.jpg", "image/jpeg", md5Hex(validJPG), int64(len(validJPG)))
	seedCompleted(t, st, "CB_2", "org/CB_2.jpg", "image/jpeg", md5Hex(validJPG), int64(len(validJPG)))
	seedCompleted(t, st, "CB_3", "org/CB_3.jpg", "image/jpeg", md5Hex(validJPG), int64(len(validJPG)))
	if _, err := New(st, Options{
		PoolDir: poolDir, Mode: ModeStat, Requeue: true, MaxRequeue: 2,
	}).Run(context.Background()); err == nil || !strings.Contains(err.Error(), "circuit breaker") {
		t.Fatalf("expected circuit breaker error with MaxRequeue=2, got %v", err)
	}
}

func TestVerifierLimitSiteCancelAndUnsafePath(t *testing.T) {
	dir := t.TempDir()
	poolDir := filepath.Join(dir, "pool")
	st, err := store.Open(filepath.Join(dir, "media.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	validJPG := makeJPEG(t, 16, 16)
	writePoolFile(t, poolDir, "org/OK1.jpg", validJPG)
	writePoolFile(t, poolDir, "org/OK2.jpg", validJPG)

	// Mutually exclusive flags must fail fast.
	if _, err := New(st, Options{PoolDir: poolDir, Sample: 10, Limit: 10}).Run(context.Background()); err == nil {
		t.Fatalf("expected error when both Sample and Limit are set")
	}

	// Unsafe path traversal caught cleanly and never requeued.
	seedCompleted(t, st, "TRAVERSAL", "../escape.jpg", "image/jpeg", "", 100)
	seedCompleted(t, st, "OK1", "org/OK1.jpg", "image/jpeg", md5Hex(validJPG), int64(len(validJPG)))
	seedCompleted(t, st, "OK2", "org/OK2.jpg", "image/jpeg", md5Hex(validJPG), int64(len(validJPG)))

	res, err := New(st, Options{PoolDir: poolDir, Mode: ModeStat, Requeue: true, MaxRequeue: 10}).Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.UnsafePath != 1 || res.Requeued != 0 {
		t.Fatalf("expected UnsafePath=1 Requeued=0, got %+v", res)
	}

	// Limit caps checked count.
	limRes, err := New(st, Options{PoolDir: poolDir, Mode: ModeStat, Limit: 2}).Run(context.Background())
	if err != nil {
		t.Fatalf("Limit Run: %v", err)
	}
	if limRes.Checked != 2 {
		t.Fatalf("expected Checked=2 with Limit=2, got %d", limRes.Checked)
	}

	// Canceled context exits with context.Canceled and Interrupted=true, zero false read_errors.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cRes, err := New(st, Options{PoolDir: poolDir, Mode: ModeHash}).Run(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if !cRes.Interrupted || cRes.ReadError != 0 {
		t.Fatalf("expected Interrupted=true ReadError=0, got %+v", cRes)
	}
}

func TestPixelBudgetAcquireCancelAndCap(t *testing.T) {
	b := newPixelBudget(100)

	// Cost larger than limit is clamped to limit instead of deadlocking.
	got, err := b.Acquire(context.Background(), 500)
	if err != nil || got != 100 {
		t.Fatalf("expected clamped cost=100 err=nil, got cost=%d err=%v", got, err)
	}

	// Second acquisition blocks and respects context cancellation cleanly.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := b.Acquire(ctx, 10); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled while budget exhausted, got %v", err)
	}

	// Releasing restores full availability.
	b.Release(got)
	got2, err := b.Acquire(context.Background(), 40)
	if err != nil || got2 != 40 {
		t.Fatalf("expected cost=40 after release, got cost=%d err=%v", got2, err)
	}
	b.Release(got2)
}
