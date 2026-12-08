package cmd

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
