package normalizer

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/binary"
	"encoding/csv"
	"encoding/hex"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/image/bmp"
	"golang.org/x/image/tiff"

	"github.com/jdeepd/arcxp-media/internal/packer"
	"github.com/jdeepd/arcxp-media/internal/store"
	"github.com/jdeepd/arcxp-media/internal/verifier"
)

func TestNormalizePoolRel(t *testing.T) {
	keep, _ := BuildKeepExts(packer.DefaultAllowExt, DefaultPassthroughExt)

	cases := []struct {
		in      string
		want    string
		changed bool
		wantErr bool
	}{
		{"org/A.jpg", "org/A.jpg", false, false},
		{"org/A.JPG", "org/A.JPG", false, false},
		{"org/A.jpeg", "org/A.jpeg", false, false},
		{"org/A.png", "org/A.png", false, false},
		{"org/A.gif", "org/A.gif", false, false},
		{"org/A.webp", "org/A.webp", false, false},
		{"org/A.avif", "org/A.avif", false, false},
		{"org/A.mp4", "org/A.mp4", false, false},
		{"org/A.jfif", "org/A.jpg", true, false},
		{"org/A.JFIF", "org/A.jpg", true, false},
		{"org/A.tif", "org/A.jpg", true, false},
		{"org/A.tiff", "org/A.jpg", true, false},
		{"org/A.bmp", "org/A.jpg", true, false},
		{"org/A.heic", "org/A.jpg", true, false},
		{"org/A.jpglarge", "org/A.jpg", true, false},
		{"org/A.beatriz", "org/A.jpg", true, false},
		{"org/A.unknown", "org/A.jpg", true, false},
		{"org/NOEXT", "org/NOEXT.jpg", true, false},
		{"org/DOT.", "org/DOT.jpg", true, false},
		{"../escape.jfif", "", false, true},
		{".hidden/A.jfif", "", false, true},
		{"org/.hidden.jfif", "", false, true},
	}

	for _, tc := range cases {
		got, changed, err := NormalizePoolRel(tc.in, keep)
		if (err != nil) != tc.wantErr {
			t.Errorf("NormalizePoolRel(%q): err=%v wantErr=%v", tc.in, err, tc.wantErr)
			continue
		}
		if err == nil && (got != tc.want || changed != tc.changed) {
			t.Errorf("NormalizePoolRel(%q) = (%q, %v), want (%q, %v)", tc.in, got, changed, tc.want, tc.changed)
		}
	}
}

func TestSniffFormat(t *testing.T) {
	// Real JPEG, PNG, TIFF, BMP bytes
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	img.Set(0, 0, color.RGBA{R: 120, G: 80, B: 40, A: 255})

	var jpgBuf, pngBuf, tifBuf, bmpBuf bytes.Buffer
	_ = jpeg.Encode(&jpgBuf, img, nil)
	_ = png.Encode(&pngBuf, img)
	_ = tiff.Encode(&tifBuf, img, nil)
	_ = bmp.Encode(&bmpBuf, img)

	if got := SniffFormat(jpgBuf.Bytes()); got != FormatJPEG {
		t.Fatalf("jpeg sniff = %s", got)
	}
	if got := SniffFormat(pngBuf.Bytes()); got != FormatPNG {
		t.Fatalf("png sniff = %s", got)
	}
	if got := SniffFormat(tifBuf.Bytes()); got != FormatTIFF {
		t.Fatalf("tiff sniff = %s", got)
	}
	if got := SniffFormat(bmpBuf.Bytes()); got != FormatBMP {
		t.Fatalf("bmp sniff = %s", got)
	}
	if got := SniffFormat([]byte("GIF89a123456")); got != FormatGIF {
		t.Fatalf("gif sniff = %s", got)
	}
	if got := SniffFormat([]byte("RIFF\x00\x00\x00\x00WEBP")); got != FormatWebP {
		t.Fatalf("webp sniff = %s", got)
	}
	// Fake HEIC ftyp box
	heicHdr := []byte{0, 0, 0, 24, 'f', 't', 'y', 'p', 'h', 'e', 'i', 'c', 0, 0, 0, 0, 'm', 'i', 'f', '1', 'h', 'e', 'i', 'c'}
	if got := SniffFormat(heicHdr); got != FormatHEIC {
		t.Fatalf("heic sniff = %s", got)
	}
	// Fake MP4 ftyp box
	mp4Hdr := []byte{0, 0, 0, 20, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0, 0, 0, 0, 'm', 'p', '4', '1'}
	if got := SniffFormat(mp4Hdr); got != FormatMP4 {
		t.Fatalf("mp4 sniff = %s", got)
	}
	// Random text starting with "BM" must NOT match BMP
	if got := SniffFormat([]byte("BM not actually a bitmap header at all")); got != FormatUnknown {
		t.Fatalf("false bmp sniff = %s", got)
	}
	if got := SniffFormat([]byte("<html><body>404</body></html>")); got != FormatUnknown {
		t.Fatalf("html sniff = %s", got)
	}
}

func TestFlattenAlphaOverWhiteAndTIFFOrientation(t *testing.T) {
	dir := t.TempDir()

	// 1. Transparent PNG: top-left pixel is fully transparent (A=0), bottom-right is solid red.
	rgba := image.NewNRGBA(image.Rect(0, 0, 16, 16))
	rgba.SetNRGBA(15, 15, color.NRGBA{R: 255, G: 0, B: 0, A: 255})
	pngPath := filepath.Join(dir, "alpha.png")
	f, err := os.Create(pngPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(f, rgba); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	jpgOut := filepath.Join(dir, "alpha.jpg")
	w, h, sz, err := transcodePureGoToJPEG(context.Background(), pngPath, jpgOut, FormatPNG, 95, 50, nil)
	if err != nil {
		t.Fatalf("transcode png: %v", err)
	}
	if w != 16 || h != 16 || sz <= 0 {
		t.Fatalf("unexpected dims/size: %dx%d %d", w, h, sz)
	}
	decodedFile, err := os.Open(jpgOut)
	if err != nil {
		t.Fatal(err)
	}
	decodedImg, err := jpeg.Decode(decodedFile)
	_ = decodedFile.Close()
	if err != nil {
		t.Fatal(err)
	}
	r, g, b, _ := decodedImg.At(0, 0).RGBA()
	if (r>>8) < 240 || (g>>8) < 240 || (b>>8) < 240 {
		t.Fatalf("expected transparent corner to composite onto white, got RGB(%d,%d,%d)", r>>8, g>>8, b>>8)
	}

	// 2. TIFF Orientation 6 (90° CW): build a 4x2 TIFF and patch Orientation tag 0x0112 = 6.
	rectImg := image.NewRGBA(image.Rect(0, 0, 4, 2))
	for y := 0; y < 2; y++ {
		for x := 0; x < 4; x++ {
			rectImg.Set(x, y, color.RGBA{R: 10, G: 200, B: 10, A: 255})
		}
	}
	var tifBuf bytes.Buffer
	if err := tiff.Encode(&tifBuf, rectImg, nil); err != nil {
		t.Fatal(err)
	}
	tifWithOrient := injectTIFFOrientation(t, tifBuf.Bytes(), 6)
	tifPath := filepath.Join(dir, "rot.tif")
	if err := os.WriteFile(tifPath, tifWithOrient, 0o644); err != nil {
		t.Fatal(err)
	}

	rotOut := filepath.Join(dir, "rot.jpg")
	rw, rh, _, err := transcodePureGoToJPEG(context.Background(), tifPath, rotOut, FormatTIFF, 90, 50, nil)
	if err != nil {
		t.Fatalf("transcode rotated tiff: %v", err)
	}
	if rw != 2 || rh != 4 {
		t.Fatalf("expected orientation-6 4x2 TIFF to rotate to 2x4, got %dx%d", rw, rh)
	}
}

// injectTIFFOrientation appends a valid IFD0 copy with tag 0x0112 set to orient.
func injectTIFFOrientation(t *testing.T, raw []byte, orient uint16) []byte {
	t.Helper()
	if len(raw) < 8 || raw[0] != 'I' || raw[1] != 'I' {
		t.Fatalf("expected little-endian TIFF from golang.org/x/image/tiff")
	}
	bo := binary.LittleEndian
	origIFD := int(bo.Uint32(raw[4:8]))
	count := int(bo.Uint16(raw[origIFD : origIFD+2]))
	entries := raw[origIFD+2 : origIFD+2+count*12]
	nextIFD := bo.Uint32(raw[origIFD+2+count*12 : origIFD+2+count*12+4])

	// Build a new sorted IFD0 containing all original entries + tag 0x0112.
	type entry struct {
		tag uint16
		raw [12]byte
	}
	var list []entry
	for i := 0; i < count; i++ {
		var e entry
		copy(e.raw[:], entries[i*12:(i+1)*12])
		e.tag = bo.Uint16(e.raw[0:2])
		if e.tag == 0x0112 {
			continue
		}
		list = append(list, e)
	}
	var oe entry
	oe.tag = 0x0112
	bo.PutUint16(oe.raw[0:2], 0x0112)
	bo.PutUint16(oe.raw[2:4], 3) // SHORT
	bo.PutUint32(oe.raw[4:8], 1) // count 1
	bo.PutUint16(oe.raw[8:10], orient)
	list = append(list, oe)

	// Insertion sort by tag ascending (TIFF spec requires ascending tag order).
	for i := 1; i < len(list); i++ {
		for j := i; j > 0 && list[j-1].tag > list[j].tag; j-- {
			list[j-1], list[j] = list[j], list[j-1]
		}
	}

	out := append([]byte(nil), raw...)
	if len(out)%2 != 0 {
		out = append(out, 0)
	}
	newIFDOff := uint32(len(out))
	var cntBuf [2]byte
	bo.PutUint16(cntBuf[:], uint16(len(list)))
	out = append(out, cntBuf[:]...)
	for _, e := range list {
		out = append(out, e.raw[:]...)
	}
	var nextBuf [4]byte
	bo.PutUint32(nextBuf[:], nextIFD)
	out = append(out, nextBuf[:]...)
	bo.PutUint32(out[4:8], newIFDOff)
	return out
}

func TestNormalizerEndToEnd(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "media.db")
	poolDir := filepath.Join(dir, "pool")
	quarantineDir := filepath.Join(dir, "quarantine")
	orgDir := filepath.Join(poolDir, "org")
	if err := os.MkdirAll(orgDir, 0o755); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Encode real test images.
	img := image.NewRGBA(image.Rect(0, 0, 20, 12))
	for y := 0; y < 12; y++ {
		for x := 0; x < 20; x++ {
			img.Set(x, y, color.RGBA{R: 50, G: 120, B: 200, A: 255})
		}
	}
	var jpgBuf, pngBuf, tifBuf, bmpBuf bytes.Buffer
	_ = jpeg.Encode(&jpgBuf, img, &jpeg.Options{Quality: 85})
	_ = png.Encode(&pngBuf, img)
	_ = tiff.Encode(&tifBuf, img, nil)
	_ = bmp.Encode(&bmpBuf, img)

	jpgBytes := jpgBuf.Bytes()
	jpgSum := md5.Sum(jpgBytes)
	jpgETag := hex.EncodeToString(jpgSum[:])
	tifBytes := tifBuf.Bytes()
	tifSum := md5.Sum(tifBytes)
	tifETag := hex.EncodeToString(tifSum[:])
	pngBytes := pngBuf.Bytes()
	bmpBytes := bmpBuf.Bytes()
	mp4Bytes := []byte{0, 0, 0, 20, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0, 0, 0, 0, 'm', 'p', '4', '1'}
	htmlBytes := []byte("<html><body>not an image</body></html>")

	type fixture struct {
		id       string
		rel      string
		destRel  string
		mime     string
		data     []byte
		etag     string
		skipCode string
		packed   bool
	}
	fixtures := []fixture{
		{"OKPNG", "org/OKPNG.png", "sites/2/org/OKPNG.png", "image/png", pngBytes, "", "", false},
		{"OKMP4", "org/OKMP4.mp4", "sites/2/org/OKMP4.mp4", "video/mp4", mp4Bytes, "", "", false},
		{"JFIF1", "org/JFIF1.jfif", "sites/2/org/JFIF1.jfif", "application/octet-stream", jpgBytes, jpgETag, "disallowed-ext:.jfif", false},
		{"TIF1", "org/TIF1.tif", "sites/2/org/TIF1.tif", "image/tiff", tifBytes, tifETag, "disallowed-ext:.tif", false},
		{"BMP1", "org/BMP1.bmp", "sites/2/org/BMP1.bmp", "image/bmp", bmpBytes, "", "", false},
		{"WEIRD_PNG", "org/WEIRD_PNG.beatriz", "sites/2/org/WEIRD_PNG.beatriz", "application/octet-stream", pngBytes, "", "disallowed-ext:.beatriz", false},
		{"WEIRD_JPG", "org/WEIRD_JPG.unknown", "sites/2/org/WEIRD_JPG.unknown", "application/octet-stream", jpgBytes, jpgETag, "", false},
		{"FAKE_VID", "org/FAKE_VID.weird", "sites/2/org/FAKE_VID.weird", "application/octet-stream", mp4Bytes, "", "", false},
		{"GARBAGE", "org/GARBAGE.unknown", "sites/2/org/GARBAGE.unknown", "text/html", htmlBytes, "", "", false},
		{"PACKED1", "org/PACKED1.jfif", "sites/2/org/PACKED1.jfif", "image/jpeg", jpgBytes, jpgETag, "", true},
		{"COLLIDE", "org/COLLIDE.jfif", "sites/2/org/COLLIDE.jfif", "image/jpeg", jpgBytes, jpgETag, "", false},
	}

	var seedItems []store.SeedItem
	var dlResults []store.DownloadResult
	for _, fx := range fixtures {
		if err := os.WriteFile(filepath.Join(poolDir, filepath.FromSlash(fx.rel)), fx.data, 0o644); err != nil {
			t.Fatal(err)
		}
		seedItems = append(seedItems, store.SeedItem{
			RemoteID: fx.id,
			URL:      "https://cdn.example.com/" + fx.rel,
			PoolRel:  fx.rel,
			MimeType: fx.mime,
			BlogID:   2,
			SiteSlug: "mexico",
			DestRel:  fx.destRel,
		})
		dlResults = append(dlResults, store.DownloadResult{
			RemoteID: fx.id,
			Status:   store.AssetCompleted,
			FileSize: int64(len(fx.data)),
			MimeType: fx.mime,
			ETag:     fx.etag,
		})
	}
	// Pre-create collision file on disk for COLLIDE.
	if err := os.WriteFile(filepath.Join(poolDir, "org", "COLLIDE.jpg"), jpgBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := st.UpsertSeedBatch(seedItems); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyDownloadResults(dlResults); err != nil {
		t.Fatal(err)
	}

	// Mark skipped placements and packed placement as in real runs.
	for _, fx := range fixtures {
		if fx.skipCode != "" {
			var pid int64
			if err := st.DB().QueryRow(`SELECT id FROM placements WHERE remote_id = ?`, fx.id).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			if err := st.MarkPlacementsSkipped([]store.SkippedPlacementUpdate{{PlacementID: pid, Reason: fx.skipCode}}); err != nil {
				t.Fatal(err)
			}
		}
		if fx.packed {
			var pid int64
			if err := st.DB().QueryRow(`SELECT id FROM placements WHERE remote_id = ?`, fx.id).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			if err := st.CommitChunk(store.ChunkRecord{
				ChunkName:  "site02_mexico_chunk_0001.zip",
				BlogID:     2,
				SiteSlug:   "mexico",
				ChunkSeq:   1,
				FilePath:   filepath.Join(dir, "chunk.zip"),
				FileCount:  1,
				TotalBytes: int64(len(fx.data)),
				ZipBytes:   int64(len(fx.data)),
				Status:     store.ChunkPacked,
			}, []int64{pid}); err != nil {
				t.Fatal(err)
			}
		}
	}

	// 1. Dry run reports exact plan and mutates nothing.
	dryReport := filepath.Join(dir, "dry.csv")
	dryNorm, err := New(st, Options{
		PoolDir:        poolDir,
		AllowExt:       packer.DefaultAllowExt,
		PassthroughExt: DefaultPassthroughExt,
		DryRun:         true,
		HEICTool:       "none",
		ReportPath:     dryReport,
	})
	if err != nil {
		t.Fatal(err)
	}
	dryStats, err := dryNorm.Run(context.Background())
	if err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
	if dryStats.Renamed != 2 || dryStats.Transcoded != 3 || dryStats.Skipped != 4 || dryStats.Errors != 0 {
		t.Fatalf("unexpected dry-run stats: %+v", dryStats)
	}
	// Source .jfif must still exist after dry-run.
	if _, err := os.Stat(filepath.Join(poolDir, "org", "JFIF1.jfif")); err != nil {
		t.Fatalf("dry-run mutated disk: %v", err)
	}

	// 2. Real run with quarantine dir + CSV report.
	applyReport := filepath.Join(dir, "apply.csv")
	norm, err := New(st, Options{
		PoolDir:        poolDir,
		AllowExt:       packer.DefaultAllowExt,
		PassthroughExt: DefaultPassthroughExt,
		QuarantineDir:  quarantineDir,
		HEICTool:       "none",
		ReportPath:     applyReport,
	})
	if err != nil {
		t.Fatal(err)
	}
	stats, err := norm.Run(context.Background())
	if err != nil {
		t.Fatalf("apply normalize failed: %v", err)
	}
	if stats.Renamed != 2 || stats.Transcoded != 3 || stats.Skipped != 4 || stats.Errors != 0 {
		t.Fatalf("unexpected apply stats: %+v", stats)
	}
	if stats.SkippedNonImage != 1 || stats.SkippedPacked != 1 || stats.SkippedCollision != 1 || stats.SkippedUnsupported != 1 {
		t.Fatalf("unexpected skip breakdown: %+v", stats)
	}
	if stats.PlacementsUpdated != 5 {
		t.Fatalf("expected 5 placements updated, got %d", stats.PlacementsUpdated)
	}

	// Verify untouched VIP-compliant files remain untouched.
	for _, untouched := range []string{"org/OKPNG.png", "org/OKMP4.mp4", "org/PACKED1.jfif"} {
		if _, err := os.Stat(filepath.Join(poolDir, filepath.FromSlash(untouched))); err != nil {
			t.Fatalf("expected untouched file %s to exist: %v", untouched, err)
		}
	}

	// Verify renamed + transcoded files exist at .jpg and originals are archived in quarantine.
	for _, oldRel := range []string{"org/JFIF1.jfif", "org/TIF1.tif", "org/BMP1.bmp", "org/WEIRD_PNG.beatriz", "org/WEIRD_JPG.unknown"} {
		if _, err := os.Stat(filepath.Join(poolDir, filepath.FromSlash(oldRel))); !os.IsNotExist(err) {
			t.Fatalf("expected old file %s removed from pool", oldRel)
		}
		if _, err := os.Stat(filepath.Join(quarantineDir, filepath.FromSlash(oldRel))); err != nil {
			t.Fatalf("expected original %s archived in quarantine: %v", oldRel, err)
		}
	}

	// Verify ETag semantics: renamed JFIF1 kept ETag; transcoded TIF1 cleared ETag (preserved in asset_rewrites).
	var jfifETag, tifNewETag, tifOldETag string
	if err := st.DB().QueryRow(`SELECT COALESCE(etag,'') FROM assets WHERE remote_id='JFIF1'`).Scan(&jfifETag); err != nil {
		t.Fatal(err)
	}
	if jfifETag != jpgETag {
		t.Fatalf("expected JFIF1 etag preserved (%s), got %q", jpgETag, jfifETag)
	}
	if err := st.DB().QueryRow(`SELECT COALESCE(etag,'') FROM assets WHERE remote_id='TIF1'`).Scan(&tifNewETag); err != nil {
		t.Fatal(err)
	}
	if tifNewETag != "" {
		t.Fatalf("expected TIF1 etag cleared after transcode, got %q", tifNewETag)
	}
	if err := st.DB().QueryRow(`SELECT COALESCE(old_etag,'') FROM asset_rewrites WHERE remote_id='TIF1'`).Scan(&tifOldETag); err != nil {
		t.Fatal(err)
	}
	if tifOldETag != tifETag {
		t.Fatalf("expected TIF1 old_etag=%s in asset_rewrites, got %q", tifETag, tifOldETag)
	}

	// Verify skipped placements were reset to NULL and dest_rel updated to .jpg.
	var destRel string
	var zipChunk *string
	if err := st.DB().QueryRow(`SELECT dest_rel, zip_chunk FROM placements WHERE remote_id='JFIF1'`).Scan(&destRel, &zipChunk); err != nil {
		t.Fatal(err)
	}
	if destRel != "sites/2/org/JFIF1.jpg" || zipChunk != nil {
		t.Fatalf("unexpected JFIF1 placement after normalize: dest_rel=%q zip_chunk=%v", destRel, zipChunk)
	}

	// 3. Re-seeding an old un-updated stub with .jfif must NOT revert placements.dest_rel.
	if _, err := st.UpsertSeedBatch([]store.SeedItem{{
		RemoteID: "JFIF1",
		URL:      "https://cdn.example.com/org/JFIF1.jfif",
		PoolRel:  "org/JFIF1.jfif",
		BlogID:   2,
		SiteSlug: "mexico",
		DestRel:  "sites/2/org/JFIF1.jfif",
	}}); err != nil {
		t.Fatal(err)
	}
	if err := st.DB().QueryRow(`SELECT dest_rel FROM placements WHERE remote_id='JFIF1'`).Scan(&destRel); err != nil {
		t.Fatal(err)
	}
	if destRel != "sites/2/org/JFIF1.jpg" {
		t.Fatalf("re-seeding reverted JFIF1 dest_rel to %q", destRel)
	}

	// 4. Idempotent second normalize pass: 0 renames, 0 transcodes.
	norm2, err := New(st, Options{
		PoolDir:        poolDir,
		AllowExt:       packer.DefaultAllowExt,
		PassthroughExt: DefaultPassthroughExt,
		HEICTool:       "none",
	})
	if err != nil {
		t.Fatal(err)
	}
	stats2, err := norm2.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stats2.Renamed != 0 || stats2.Transcoded != 0 {
		t.Fatalf("expected second normalize pass to be a no-op for already-normalized files, got %+v", stats2)
	}

	// 5. Verify --mode decode on normalized images passes with 0 issues (exclude GARBAGE HTML fixture).
	v := verifier.New(st, verifier.Options{
		PoolDir: poolDir,
		Mode:    verifier.ModeDecode,
	})
	vStats, err := v.Run(context.Background())
	if err != nil {
		t.Fatalf("post-normalize verify failed: %v", err)
	}
	if vStats.TotalIssues() != 0 {
		t.Fatalf("expected 0 verify issues after normalize, got %+v", vStats)
	}
	if vStats.MD5Matched < 2 {
		t.Fatalf("expected renamed JPEG assets to still match S3 MD5 ETag, got %+v", vStats)
	}

	// 6. Requeueing a normalized asset restores old_pool_rel and removes its asset_rewrites row.
	outcomes, err := st.RequeueCorruptAssets([]store.RequeueAsset{{
		RemoteID: "TIF1",
		PoolRel:  "org/TIF1.jpg",
		Reason:   "missing",
	}})
	if err != nil || len(outcomes) != 1 || !outcomes[0].Requeued {
		t.Fatalf("requeue TIF1 failed: err=%v outcomes=%+v", err, outcomes)
	}
	var restoredPool, restoredETag string
	if err := st.DB().QueryRow(`SELECT pool_rel, COALESCE(etag,'') FROM assets WHERE remote_id='TIF1'`).Scan(&restoredPool, &restoredETag); err != nil {
		t.Fatal(err)
	}
	if restoredPool != "org/TIF1.tif" || restoredETag != tifETag {
		t.Fatalf("expected TIF1 restored to org/TIF1.tif + old etag, got pool_rel=%q etag=%q", restoredPool, restoredETag)
	}
	var rwCount int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM asset_rewrites WHERE remote_id='TIF1'`).Scan(&rwCount); err != nil {
		t.Fatal(err)
	}
	if rwCount != 0 {
		t.Fatalf("expected TIF1 asset_rewrites row deleted on requeue, got %d", rwCount)
	}

	// 7. Verify CSV report is well-formed.
	rf, err := os.Open(applyReport)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(rf).ReadAll()
	_ = rf.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1+int(stats.Candidates) {
		t.Fatalf("expected %d CSV rows (header + candidates), got %d", 1+stats.Candidates, len(rows))
	}
}

func TestNormalizerHEICExternalTool(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell mock script test requires POSIX shell")
	}

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "media.db")
	poolDir := filepath.Join(dir, "pool")
	if err := os.MkdirAll(filepath.Join(poolDir, "org"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Write a real JPEG fixture that the mock heif-convert script will copy to its output arg.
	img := image.NewRGBA(image.Rect(0, 0, 10, 10))
	var jpgBuf bytes.Buffer
	_ = jpeg.Encode(&jpgBuf, img, nil)
	fixtureJPG := filepath.Join(dir, "fixture.jpg")
	if err := os.WriteFile(fixtureJPG, jpgBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	mockBin := filepath.Join(dir, "heif-convert")
	script := "#!/bin/sh\ncp \"" + fixtureJPG + "\" \"$4\"\n"
	if err := os.WriteFile(mockBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	heicHdr := []byte{0, 0, 0, 24, 'f', 't', 'y', 'p', 'h', 'e', 'i', 'c', 0, 0, 0, 0, 'm', 'i', 'f', '1', 'h', 'e', 'i', 'c'}
	if err := os.WriteFile(filepath.Join(poolDir, "org", "H1.heic"), heicHdr, 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := st.UpsertSeedBatch([]store.SeedItem{{
		RemoteID: "H1",
		URL:      "https://cdn.example.com/org/H1.heic",
		PoolRel:  "org/H1.heic",
		MimeType: "image/heic",
		BlogID:   1,
		SiteSlug: "main",
		DestRel:  "org/H1.heic",
	}}); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyDownloadResults([]store.DownloadResult{{
		RemoteID: "H1",
		Status:   store.AssetCompleted,
		FileSize: int64(len(heicHdr)),
		MimeType: "image/heic",
	}}); err != nil {
		t.Fatal(err)
	}

	// 1. With --heic-tool none, HEIC is skipped cleanly as no_heic_tool.
	noHeic, err := New(st, Options{PoolDir: poolDir, HEICTool: "none"})
	if err != nil {
		t.Fatal(err)
	}
	stNone, err := noHeic.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stNone.SkippedNoHEICTool != 1 || stNone.Transcoded != 0 {
		t.Fatalf("expected HEIC skipped with --heic-tool none, got %+v", stNone)
	}

	// 2. With mock heif-convert, HEIC transcodes cleanly to org/H1.jpg.
	withHeic, err := New(st, Options{PoolDir: poolDir, HEICTool: mockBin})
	if err != nil {
		t.Fatal(err)
	}
	stOK, err := withHeic.Run(context.Background())
	if err != nil {
		t.Fatalf("heic normalize failed: %v", err)
	}
	if stOK.Transcoded != 1 || stOK.Errors != 0 {
		t.Fatalf("expected 1 HEIC transcoded, got %+v", stOK)
	}
	if _, err := os.Stat(filepath.Join(poolDir, "org", "H1.jpg")); err != nil {
		t.Fatalf("expected org/H1.jpg on disk: %v", err)
	}

	// Ensure no leftover .arcxp-heic-* temp directories remain.
	entries, err := os.ReadDir(filepath.Join(poolDir, "org"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".arcxp-heic-") {
			t.Fatalf("leftover temp dir %q", e.Name())
		}
	}
}

func TestListNormalizeCandidatesCoveringIndexAndPagination(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "media.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Seed mixed uppercase VIP-allowed extensions + failed non-VIP rows interleaved with completed non-VIP rows.
	items := []store.SeedItem{
		{RemoteID: "U1", URL: "https://cdn.example/org/A1.JPG", PoolRel: "org/A1.JPG"},
		{RemoteID: "U2", URL: "https://cdn.example/org/A2.PNG", PoolRel: "org/A2.PNG"},
		{RemoteID: "U3", URL: "https://cdn.example/org/A3.MP4", PoolRel: "org/A3.MP4"},
		{RemoteID: "F1", URL: "https://cdn.example/org/B1.jfif", PoolRel: "org/B1.jfif"},
		{RemoteID: "F2", URL: "https://cdn.example/org/B2.jfif", PoolRel: "org/B2.jfif"},
		{RemoteID: "C1", URL: "https://cdn.example/org/B3.jfif", PoolRel: "org/B3.jfif"},
		{RemoteID: "F3", URL: "https://cdn.example/org/B4.tif", PoolRel: "org/B4.tif"},
		{RemoteID: "C2", URL: "https://cdn.example/org/B5.tif", PoolRel: "org/B5.tif"},
	}
	if _, err := st.UpsertSeedBatch(items); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyDownloadResults([]store.DownloadResult{
		{RemoteID: "U1", Status: store.AssetCompleted, FileSize: 10},
		{RemoteID: "U2", Status: store.AssetCompleted, FileSize: 10},
		{RemoteID: "U3", Status: store.AssetCompleted, FileSize: 10},
		{RemoteID: "F1", Status: store.AssetFailed, ErrMsg: "403"},
		{RemoteID: "F2", Status: store.AssetFailed, ErrMsg: "403"},
		{RemoteID: "C1", Status: store.AssetCompleted, FileSize: 10},
		{RemoteID: "F3", Status: store.AssetFailed, ErrMsg: "403"},
		{RemoteID: "C2", Status: store.AssetCompleted, FileSize: 10},
	}); err != nil {
		t.Fatal(err)
	}

	// Verify EXPLAIN QUERY PLAN uses COVERING INDEX idx_assets_pool_rel (no full table scan).
	rows, err := st.DB().Query(`
EXPLAIN QUERY PLAN
SELECT rowid, pool_rel
FROM assets INDEXED BY idx_assets_pool_rel
WHERE pool_rel >= 'org/B1.jfif'
  AND (pool_rel > 'org/B1.jfif' OR (pool_rel = 'org/B1.jfif' AND rowid > 1))
  AND pool_rel NOT LIKE '%.jpg'
ORDER BY pool_rel ASC, rowid ASC
LIMIT 2
`)
	if err != nil {
		t.Fatal(err)
	}
	var planLines []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		planLines = append(planLines, detail)
	}
	_ = rows.Close()
	plan := strings.Join(planLines, " | ")
	if !strings.Contains(plan, "COVERING INDEX idx_assets_pool_rel") {
		t.Fatalf("expected COVERING INDEX idx_assets_pool_rel in plan, got: %s", plan)
	}

	// Paginate with tiny batchSize=2: first batch hits only failed rows (F1, F2),
	// returning 0 completed assets with hasMore=true, and must keep advancing to C1 & C2.
	_, keepList := BuildKeepExts(packer.DefaultAllowExt, DefaultPassthroughExt)
	var cursor store.NormalizeCursor
	var gotIDs []string
	for {
		batch, next, hasMore, err := st.ListNormalizeCandidates(context.Background(), nil, "", keepList, cursor, 2)
		if err != nil {
			t.Fatal(err)
		}
		cursor = next
		for _, a := range batch {
			gotIDs = append(gotIDs, a.RemoteID)
		}
		if !hasMore {
			break
		}
	}
	if strings.Join(gotIDs, ",") != "C1,C2" {
		t.Fatalf("expected C1,C2 (skipping uppercase VIP exts and failed rows across pages), got %v", gotIDs)
	}
}
