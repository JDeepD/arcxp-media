package cmd

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/md5"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/image/tiff"
)

func TestCLIEndToEndPipeline(t *testing.T) {
	dir := t.TempDir()
	binPath := filepath.Join(dir, "arcxp-media-test")

	build := exec.Command("go", "build", "-o", binPath, "..")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v\n%s", err, out)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write([]byte("cli-e2e-jpeg-bytes"))
	}))
	defer srv.Close()

	workDir := filepath.Join(dir, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	manifestPath := filepath.Join(workDir, "stubs.ndjson")
	manifestLine := `{"remote_id":"CLI1","blog_id":1,"site_slug":"main","wp_post_id":42,"attached_file":"myorg/CLI1.jpg","url":"` + srv.URL + `/myorg/CLI1.jpg","rmt_modified":"2026-01-15T10:00:00Z"}` + "\n"
	if err := os.WriteFile(manifestPath, []byte(manifestLine), 0o644); err != nil {
		t.Fatal(err)
	}

	run := func(args ...string) (string, error) {
		c := exec.Command(binPath, args...)
		c.Dir = workDir
		out, err := c.CombinedOutput()
		return string(out), err
	}

	// 1. Seed from manifest.
	if out, err := run("seed", "--manifest", manifestPath); err != nil {
		t.Fatalf("seed failed: %v\n%s", err, out)
	}

	// 2. Download from local test server.
	if out, err := run("download", "--concurrency", "2"); err != nil {
		t.Fatalf("download failed: %v\n%s", err, out)
	}

	// 3. Pack into a zip chunk.
	if out, err := run("pack", "--size-mb", "10"); err != nil {
		t.Fatalf("pack failed: %v\n%s", err, out)
	}

	// 4. Status --json reports 1 completed asset and 1 packed chunk.
	statusOut, err := run("status", "--json")
	if err != nil {
		t.Fatalf("status --json failed: %v\n%s", err, statusOut)
	}
	var statusPayload struct {
		UniqueAssetsCompleted int64 `json:"unique_assets_completed"`
		Sites                 []struct {
			ChunksPacked int64 `json:"chunks_packed"`
		} `json:"sites"`
	}
	if err := json.Unmarshal([]byte(statusOut), &statusPayload); err != nil {
		t.Fatalf("parse status json: %v\n%s", err, statusOut)
	}
	if statusPayload.UniqueAssetsCompleted != 1 || len(statusPayload.Sites) != 1 || statusPayload.Sites[0].ChunksPacked != 1 {
		t.Fatalf("unexpected status json: %+v", statusPayload)
	}

	// 5. Query with leading SQL comment runs through read path cleanly.
	qOut, err := run("query", "--json", "--", "-- count check\nSELECT COUNT(*) AS c FROM assets")
	if err != nil || !strings.Contains(qOut, `"c": 1`) {
		t.Fatalf("query failed: err=%v out=%s", err, qOut)
	}

	// 6. export-backfill rejects invalid --since before creating --out file.
	badOutPath := filepath.Join(workDir, "should-not-exist.ndjson")
	if out, err := run("export-backfill", "--since", "bad-date", "--out", badOutPath); err == nil {
		t.Fatalf("expected invalid --since error, got output: %s", out)
	}
	if _, err := os.Stat(badOutPath); !os.IsNotExist(err) {
		t.Fatalf("invalid --since should not create output file %s", badOutPath)
	}
}

func TestCLIVerifyAndSelfHeal(t *testing.T) {
	dir := t.TempDir()
	binPath := filepath.Join(dir, "arcxp-media-test")

	build := exec.Command("go", "build", "-o", binPath, "..")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v\n%s", err, out)
	}

	// Encode a real valid JPEG and serve it with its MD5 as ETag.
	img := image.NewRGBA(image.Rect(0, 0, 32, 32))
	img.Set(1, 1, color.RGBA{R: 200, G: 100, B: 50, A: 255})
	var jpegBuf bytes.Buffer
	if err := jpeg.Encode(&jpegBuf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatal(err)
	}
	jpegBytes := jpegBuf.Bytes()
	sum := md5.Sum(jpegBytes)
	etag := `"` + hex.EncodeToString(sum[:]) + `"`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("ETag", etag)
		_, _ = w.Write(jpegBytes)
	}))
	defer srv.Close()

	workDir := filepath.Join(dir, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(workDir, "stubs.ndjson")
	manifestLine := `{"remote_id":"V1","blog_id":1,"site_slug":"main","wp_post_id":10,"attached_file":"org/V1.jpg","url":"` + srv.URL + `/org/V1.jpg"}` + "\n"
	if err := os.WriteFile(manifestPath, []byte(manifestLine), 0o644); err != nil {
		t.Fatal(err)
	}

	runStdout := func(args ...string) (string, string, error) {
		c := exec.Command(binPath, args...)
		c.Dir = workDir
		var outBuf, errBuf bytes.Buffer
		c.Stdout = &outBuf
		c.Stderr = &errBuf
		err := c.Run()
		return outBuf.String(), errBuf.String(), err
	}

	if out, errOut, err := runStdout("seed", "--manifest", manifestPath); err != nil {
		t.Fatalf("seed: %v\n%s\n%s", err, out, errOut)
	}
	if out, errOut, err := runStdout("download", "--concurrency", "2"); err != nil {
		t.Fatalf("download: %v\n%s\n%s", err, out, errOut)
	}

	// 1. Clean decode verify passes and emits pure JSON on stdout.
	out, errOut, err := runStdout("verify", "--mode", "decode", "--json", "--fail-on-issues")
	if err != nil {
		t.Fatalf("initial verify failed: %v\nstdout=%s\nstderr=%s", err, out, errOut)
	}
	var payload struct {
		Checked    int64 `json:"checked"`
		OK         int64 `json:"ok"`
		MD5Matched int64 `json:"md5_matched"`
		DecodeOK   int64 `json:"decode_ok"`
	}
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("unmarshal verify json: %v\nstdout=%s", err, out)
	}
	if payload.Checked != 1 || payload.OK != 1 || payload.MD5Matched != 1 || payload.DecodeOK != 1 {
		t.Fatalf("unexpected verify payload: %+v", payload)
	}

	// 2. Corrupt file on disk (same byte length, flipped byte).
	poolFile := filepath.Join(workDir, "pool", "org", "V1.jpg")
	corrupt := append([]byte(nil), jpegBytes...)
	corrupt[len(corrupt)/2] ^= 0xff
	if err := os.WriteFile(poolFile, corrupt, 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. --fail-on-issues exits non-zero when corruption is present.
	if out, errOut, err := runStdout("verify", "--mode", "hash", "--fail-on-issues"); err == nil {
		t.Fatalf("expected non-zero exit on corrupt file, stdout=%s stderr=%s", out, errOut)
	}

	// 4. --requeue deletes corrupt file and resets row to pending.
	reportPath := filepath.Join(workDir, "issues.csv")
	if out, errOut, err := runStdout("verify", "--mode", "hash", "--requeue", "--report", reportPath); err != nil {
		t.Fatalf("verify --requeue failed: %v\n%s\n%s", err, out, errOut)
	}
	if _, err := os.Stat(poolFile); !os.IsNotExist(err) {
		t.Fatalf("expected corrupt pool file to be removed by --requeue, err=%v", err)
	}

	// 5. Re-running download heals the file; verify --mode decode passes again.
	if out, errOut, err := runStdout("download", "--concurrency", "2"); err != nil {
		t.Fatalf("heal download failed: %v\n%s\n%s", err, out, errOut)
	}
	if out, errOut, err := runStdout("verify", "--mode", "decode", "--fail-on-issues"); err != nil {
		t.Fatalf("post-heal verify failed: %v\n%s\n%s", err, out, errOut)
	}

	// 6. --seed without --sample is rejected cleanly.
	if out, errOut, err := runStdout("verify", "--seed", "42"); err == nil {
		t.Fatalf("expected error for --seed without --sample, stdout=%s stderr=%s", out, errOut)
	}
}

func TestCLINormalizeExportRewritesAndPack(t *testing.T) {
	dir := t.TempDir()
	binPath := filepath.Join(dir, "arcxp-media-test")

	build := exec.Command("go", "build", "-o", binPath, "..")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v\n%s", err, out)
	}

	img := image.NewRGBA(image.Rect(0, 0, 24, 16))
	img.Set(2, 2, color.RGBA{R: 180, G: 60, B: 40, A: 255})
	var jpgBuf, pngBuf, tifBuf bytes.Buffer
	_ = jpeg.Encode(&jpgBuf, img, &jpeg.Options{Quality: 85})
	_ = png.Encode(&pngBuf, img)
	_ = tiff.Encode(&tifBuf, img, nil)

	jpgBytes := jpgBuf.Bytes()
	pngBytes := pngBuf.Bytes()
	tifBytes := tifBuf.Bytes()
	mp4Bytes := []byte{0, 0, 0, 20, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0, 0, 0, 0, 'm', 'p', '4', '1'}

	md5ETag := func(b []byte) string {
		s := md5.Sum(b)
		return `"` + hex.EncodeToString(s[:]) + `"`
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/org/N_JFIF.jfif":
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("ETag", md5ETag(jpgBytes))
			_, _ = w.Write(jpgBytes)
		case "/org/N_TIF.tif":
			w.Header().Set("Content-Type", "image/tiff")
			w.Header().Set("ETag", md5ETag(tifBytes))
			_, _ = w.Write(tifBytes)
		case "/org/N_PNG.png":
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("ETag", md5ETag(pngBytes))
			_, _ = w.Write(pngBytes)
		case "/org/N_VID.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("ETag", md5ETag(mp4Bytes))
			_, _ = w.Write(mp4Bytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	workDir := filepath.Join(dir, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(workDir, "stubs.ndjson")
	lines := strings.Join([]string{
		// Pre-normalized stub carrying original_file (parallel migration convention)
		`{"remote_id":"N_JFIF","blog_id":1,"site_slug":"main","wp_post_id":1,"attached_file":"org/N_JFIF.jpg","original_file":"org/N_JFIF.jfif"}`,
		// Legacy stub with raw .tif extension
		`{"remote_id":"N_TIF","blog_id":1,"site_slug":"main","wp_post_id":2,"attached_file":"org/N_TIF.tif"}`,
		// Normal VIP-allowed PNG and MP4 video
		`{"remote_id":"N_PNG","blog_id":1,"site_slug":"main","wp_post_id":3,"attached_file":"org/N_PNG.png"}`,
		`{"remote_id":"N_VID","blog_id":1,"site_slug":"main","wp_post_id":4,"attached_file":"org/N_VID.mp4"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(manifestPath, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}

	run := func(args ...string) (string, string, error) {
		c := exec.Command(binPath, args...)
		c.Dir = workDir
		var outBuf, errBuf bytes.Buffer
		c.Stdout = &outBuf
		c.Stderr = &errBuf
		err := c.Run()
		return outBuf.String(), errBuf.String(), err
	}

	if out, errOut, err := run("seed", "--manifest", manifestPath, "--cdn-base", srv.URL); err != nil {
		t.Fatalf("seed failed: %v\n%s\n%s", err, out, errOut)
	}
	if out, errOut, err := run("download", "--concurrency", "2"); err != nil {
		t.Fatalf("download failed: %v\n%s\n%s", err, out, errOut)
	}

	// Dry-run normalize.
	out, errOut, err := run("normalize", "--dry-run", "--json", "--heic-tool", "none")
	if err != nil {
		t.Fatalf("normalize --dry-run failed: %v\nstdout=%s\nstderr=%s", err, out, errOut)
	}
	var drySum struct {
		DryRun     bool  `json:"dry_run"`
		Renamed    int64 `json:"renamed"`
		Transcoded int64 `json:"transcoded"`
	}
	if err := json.Unmarshal([]byte(out), &drySum); err != nil {
		t.Fatalf("parse dry-run json: %v\n%s", err, out)
	}
	if !drySum.DryRun || drySum.Renamed != 1 || drySum.Transcoded != 1 {
		t.Fatalf("unexpected dry-run summary: %+v", drySum)
	}

	// Real normalize with quarantine dir + report.
	quarantineDir := filepath.Join(workDir, "pool-originals")
	out, errOut, err = run("normalize", "--quarantine-dir", quarantineDir, "--heic-tool", "none", "--json")
	if err != nil {
		t.Fatalf("normalize failed: %v\nstdout=%s\nstderr=%s", err, out, errOut)
	}
	var applySum struct {
		Renamed    int64 `json:"renamed"`
		Transcoded int64 `json:"transcoded"`
		Errors     int64 `json:"errors"`
	}
	if err := json.Unmarshal([]byte(out), &applySum); err != nil {
		t.Fatalf("parse apply json: %v\n%s", err, out)
	}
	if applySum.Renamed != 1 || applySum.Transcoded != 1 || applySum.Errors != 0 {
		t.Fatalf("unexpected apply summary: %+v", applySum)
	}

	// Export rewrites to NDJSON.gz and CSV.
	ndjsonPath := filepath.Join(workDir, "logs", "rewrites.ndjson.gz")
	if out, errOut, err := run("export-rewrites", "--out", ndjsonPath); err != nil {
		t.Fatalf("export-rewrites ndjson.gz failed: %v\n%s\n%s", err, out, errOut)
	}
	gzf, err := os.Open(ndjsonPath)
	if err != nil {
		t.Fatal(err)
	}
	gzr, err := gzip.NewReader(gzf)
	if err != nil {
		t.Fatal(err)
	}
	rawNDJSON, err := io.ReadAll(gzr)
	_ = gzr.Close()
	_ = gzf.Close()
	if err != nil {
		t.Fatal(err)
	}
	ndLines := strings.Split(strings.TrimSpace(string(rawNDJSON)), "\n")
	if len(ndLines) != 2 {
		t.Fatalf("expected 2 NDJSON rewrite rows, got %d: %s", len(ndLines), string(rawNDJSON))
	}

	csvPath := filepath.Join(workDir, "logs", "rewrites.csv")
	if out, errOut, err := run("export-rewrites", "--out", csvPath); err != nil {
		t.Fatalf("export-rewrites csv failed: %v\n%s\n%s", err, out, errOut)
	}
	cf, err := os.Open(csvPath)
	if err != nil {
		t.Fatal(err)
	}
	csvRows, err := csv.NewReader(cf).ReadAll()
	_ = cf.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(csvRows) != 3 {
		t.Fatalf("expected header + 2 CSV rewrite rows, got %d", len(csvRows))
	}

	// Verify --mode decode passes with 0 issues after normalize.
	if out, errOut, err := run("verify", "--mode", "decode", "--fail-on-issues"); err != nil {
		t.Fatalf("post-normalize verify failed: %v\n%s\n%s", err, out, errOut)
	}

	// Pack with --extra-ext mp4 packs all 4 files with 0 skips and .jpg entries for JFIF & TIF.
	if out, errOut, err := run("pack", "--size-mb", "10", "--extra-ext", "mp4"); err != nil {
		t.Fatalf("pack failed: %v\n%s\n%s", err, out, errOut)
	}
	zr, err := zip.OpenReader(filepath.Join(workDir, "output_zips", "chunk_0001.zip"))
	if err != nil {
		t.Fatalf("open packed zip: %v", err)
	}
	defer zr.Close()
	gotEntries := make(map[string]bool)
	for _, f := range zr.File {
		gotEntries[f.Name] = true
	}
	for _, want := range []string{
		"uploads/org/N_JFIF.jpg",
		"uploads/org/N_TIF.jpg",
		"uploads/org/N_PNG.png",
		"uploads/org/N_VID.mp4",
	} {
		if !gotEntries[want] {
			t.Fatalf("missing expected zip entry %q in %+v", want, gotEntries)
		}
	}
}

func TestCLIUploadFromPoolAndEnvVars(t *testing.T) {
	dir := t.TempDir()
	binPath := filepath.Join(dir, "arcxp-media-test")

	build := exec.Command("go", "build", "-o", binPath, "..")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v\n%s", err, out)
	}

	// Local server serves image downloads AND answers VIP HTTP HEAD checks.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write([]byte("cli-upload-jpeg-bytes"))
	}))
	defer srv.Close()

	// Fake vip binary that asserts --force is passed and emits VIP-CLI 4.0.8 Status: COMPLETED.
	fakeVIP := filepath.Join(dir, "fake-vip")
	fakeScript := `#!/bin/sh
has_force=0
for arg in "$@"; do
  if [ "$arg" = "--force" ]; then
    has_force=1
  fi
done
if [ "$has_force" -ne 1 ]; then
  echo "Are you sure you want to import? (y/N) false"
  exit 0
fi
echo "Imported Files: 2/2 - 100%"
printf "Status: COMPLETED \033[32m✓\033[39m : The imported files should be visible on your App\n"
exit 0
`
	if err := os.WriteFile(fakeVIP, []byte(fakeScript), 0o755); err != nil {
		t.Fatal(err)
	}

	workDir := filepath.Join(dir, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Seed 3 assets directly via manifest (blog_id=1) — then delete placements to test --from-pool.
	manifestPath := filepath.Join(workDir, "stubs.ndjson")
	lines := strings.Join([]string{
		`{"remote_id":"U1","blog_id":1,"site_slug":"main","attached_file":"org/U1.jpg","url":"` + srv.URL + `/org/U1.jpg"}`,
		`{"remote_id":"U2","blog_id":1,"site_slug":"main","attached_file":"org/U2.jpg","url":"` + srv.URL + `/org/U2.jpg"}`,
		`{"remote_id":"U3","blog_id":1,"site_slug":"main","attached_file":"org/U3.jpg","url":"` + srv.URL + `/org/U3.jpg"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(manifestPath, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}

	run := func(extraEnv []string, args ...string) (string, string, error) {
		c := exec.Command(binPath, args...)
		c.Dir = workDir
		c.Env = append(os.Environ(), extraEnv...)
		var outBuf, errBuf bytes.Buffer
		c.Stdout = &outBuf
		c.Stderr = &errBuf
		err := c.Run()
		return outBuf.String(), errBuf.String(), err
	}

	if out, errOut, err := run(nil, "seed", "--manifest", manifestPath); err != nil {
		t.Fatalf("seed: %v\n%s\n%s", err, out, errOut)
	}
	if out, errOut, err := run(nil, "download", "--concurrency", "2"); err != nil {
		t.Fatalf("download: %v\n%s\n%s", err, out, errOut)
	}
	if out, errOut, err := run(nil, "query", "DELETE FROM placements"); err != nil {
		t.Fatalf("clear placements: %v\n%s\n%s", err, out, errOut)
	}

	// Verify ARCXP_MEDIA_VIP_APP and ARCXP_MEDIA_VIP_BIN env vars are picked up
	// without passing --app or --vip-bin on the CLI.
	vipEnv := []string{
		"ARCXP_MEDIA_VIP_APP=my-app.production",
		"ARCXP_MEDIA_VIP_BIN=" + fakeVIP,
	}

	// 1. Dry-run 1 chunk of 2 files.
	if out, errOut, err := run(vipEnv, "upload", "--from-pool", "--size-mb", "0", "--max-files", "2", "--max-chunks", "1", "--dry-run"); err != nil {
		t.Fatalf("upload dry-run: %v\n%s\n%s", err, out, errOut)
	}

	// 2. Real rolling upload of all 3 files (chunks of 2 + 1) with HTTP verification and zero delay.
	out, errOut, err := run(vipEnv, "upload", "--from-pool", "--size-mb", "0", "--max-files", "2", "--import-delay", "0", "--verify-url-base", srv.URL+"/wp-content/uploads", "--verify-sample", "2")
	if err != nil {
		t.Fatalf("upload failed: %v\nstdout=%s\nstderr=%s", err, out, errOut)
	}
	if !strings.Contains(out, "packed=2") || !strings.Contains(out, "imported=2") || !strings.Contains(out, "deleted=2") || !strings.Contains(out, "files=3") {
		t.Fatalf("unexpected upload summary:\nstdout=%s\nstderr=%s", out, errOut)
	}
	if !strings.Contains(out, "verify summary: checked=3 ok=3 failed=0") {
		t.Fatalf("expected verify summary checked=3 ok=3, got:\nstdout=%s", out)
	}

	// 3. Status confirms all 3 placements packed and 2 chunks imported.
	statusOut, errOut, err := run(nil, "status", "--json")
	if err != nil {
		t.Fatalf("status: %v\n%s\n%s", err, statusOut, errOut)
	}
	var payload struct {
		Sites []struct {
			PlacementsPacked int64 `json:"placements_packed"`
			ChunksImported   int64 `json:"chunks_imported"`
		} `json:"sites"`
	}
	if err := json.Unmarshal([]byte(statusOut), &payload); err != nil {
		t.Fatalf("parse status: %v\n%s", err, statusOut)
	}
	if len(payload.Sites) != 1 || payload.Sites[0].PlacementsPacked != 3 || payload.Sites[0].ChunksImported != 2 {
		t.Fatalf("unexpected post-upload status: %+v", payload)
	}
}
