package cmd

import (
	"encoding/json"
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
