package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSingleSiteDefaultRegistry(t *testing.T) {
	reg, err := LoadSiteRegistry("")
	if err != nil {
		t.Fatalf("LoadSiteRegistry: %v", err)
	}
	if reg.IsMultisite() {
		t.Fatalf("expected single-site mode by default")
	}
	all := reg.All()
	if len(all) != 1 || all[0].BlogID != 1 || all[0].Slug != "main" {
		t.Fatalf("unexpected default single site: %+v", all)
	}
}

func TestMultisiteJSONRegistryAndBatches(t *testing.T) {
	dir := t.TempDir()
	sitesPath := filepath.Join(dir, "sites.json")
	raw := `[
		{"blog_id": 1, "slug": "root", "name": "Root Network", "prod_domain": "www.example.com", "batch": "batch1"},
		{"blog_id": 2, "slug": "pilot-site", "name": "Pilot Site", "prod_domain": "pilot.example.com", "batch": "pilot"},
		{"blog_id": 3, "slug": "news-cl", "name": "News Chile", "prod_domain": "cl.example.com", "batch": "batch1"},
		{"blog_id": 4, "slug": "tech", "name": "Tech Vertical", "prod_domain": "tech.example.com", "batch": "batch2"}
	]`
	if err := os.WriteFile(sitesPath, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}

	reg, err := LoadSiteRegistry(sitesPath)
	if err != nil {
		t.Fatalf("LoadSiteRegistry: %v", err)
	}
	if !reg.IsMultisite() || len(reg.All()) != 4 {
		t.Fatalf("expected 4-site multisite registry, got multisite=%v len=%d", reg.IsMultisite(), len(reg.All()))
	}

	pilot, err := reg.ResolveTargets("", "pilot")
	if err != nil || len(pilot) != 1 || pilot[0].BlogID != 2 || pilot[0].Slug != "pilot-site" {
		t.Fatalf("unexpected pilot resolution: %+v, err=%v", pilot, err)
	}

	b1, err := reg.ResolveTargets("", "batch1")
	if err != nil || len(b1) != 2 {
		t.Fatalf("expected 2 batch1 sites, got %d (err=%v)", len(b1), err)
	}

	mixed, err := reg.ResolveTargets("pilot-site,1,4,2", "")
	if err != nil || len(mixed) != 3 {
		t.Fatalf("expected 3 deduplicated sites, got %+v (err=%v)", mixed, err)
	}
	if mixed[0].BlogID != 1 || mixed[1].BlogID != 2 || mixed[2].BlogID != 4 {
		t.Fatalf("expected sorted blog IDs [1,2,4], got %+v", mixed)
	}

	if _, err := reg.ResolveTargets("pilot-site", "pilot"); err == nil {
		t.Fatalf("expected error when both --site and --batch provided")
	}
}

func TestPathHelpersPreserveExactExtension(t *testing.T) {
	cases := []struct {
		attached string
		blogID   int
		wantPool string
		wantDest string
	}{
		{"myorg/ABC.JPG", 1, "myorg/ABC.JPG", "myorg/ABC.JPG"},
		{"/myorg/ABC.JPG", 2, "myorg/ABC.JPG", "sites/2/myorg/ABC.JPG"},
		{"sites/2/myorg/5HBP.longbogusextension2020", 13, "myorg/5HBP.longbogusextension2020", "sites/13/myorg/5HBP.longbogusextension2020"},
		{"wp-content/uploads/sites/5/myorg/BRQA.000", 5, "myorg/BRQA.000", "sites/5/myorg/BRQA.000"},
	}

	for _, tc := range cases {
		if got := PoolRelFromAttachedFile(tc.attached); got != tc.wantPool {
			t.Errorf("PoolRelFromAttachedFile(%q) = %q, want %q", tc.attached, got, tc.wantPool)
		}
		if got := DestRelForBlog(tc.blogID, tc.attached); got != tc.wantDest {
			t.Errorf("DestRelForBlog(%d, %q) = %q, want %q", tc.blogID, tc.attached, got, tc.wantDest)
		}
	}
}

func TestPathTraversalRejected(t *testing.T) {
	unsafePaths := []string{
		"..",
		"../secret.jpg",
		"../../etc/passwd",
		"/../../etc/passwd",
		"myorg/../../etc/passwd",
		"myorg/sub/../escape.jpg",
		`..\evil.jpg`,
		`myorg\..\..\evil.jpg`,
		"wp-content/uploads/../../etc/passwd",
		"sites/2/../../etc/passwd",
		"C:/Windows/win.ini",
		`C:\Windows\win.ini`,
		"myorg/null\x00byte.jpg",
		".",
		"/",
		"",
	}

	for _, p := range unsafePaths {
		if got := PoolRelFromAttachedFile(p); got != "" {
			t.Errorf("PoolRelFromAttachedFile(%q) = %q, want empty", p, got)
		}
		if got := SafeRelPath(p); got != "" {
			t.Errorf("SafeRelPath(%q) = %q, want empty", p, got)
		}
		if got, err := SafeJoin("/tmp/pool", p); err == nil {
			t.Errorf("SafeJoin(/tmp/pool, %q) = %q, want error", p, got)
		}
	}

	// Absolute paths must be rejected by SafeJoin even if SafeRelPath trims leading slashes.
	if got, err := SafeJoin("/tmp/pool", "/etc/passwd"); err == nil {
		t.Errorf("SafeJoin(/tmp/pool, /etc/passwd) = %q, want error", got)
	}

	// Legitimate filenames containing double dots (not a ".." segment) must remain allowed.
	if got := PoolRelFromAttachedFile("myorg/foo..bar.jpg"); got != "myorg/foo..bar.jpg" {
		t.Errorf("PoolRelFromAttachedFile(myorg/foo..bar.jpg) = %q", got)
	}
	if got, err := SafeJoin("/tmp/pool", "myorg/foo..bar.jpg"); err != nil || got != filepath.Join("/tmp/pool", "myorg", "foo..bar.jpg") {
		t.Errorf("SafeJoin legitimate double-dot filename failed: got=%q err=%v", got, err)
	}
}
