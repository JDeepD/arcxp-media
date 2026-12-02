package source

import (
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"

	"github.com/jdeepd/arcxp-media/internal/config"
	"github.com/jdeepd/arcxp-media/internal/store"
)

func TestStreamManifestSingleSiteAndMultisite(t *testing.T) {
	dir := t.TempDir()
	gzPath := filepath.Join(dir, "stubs.ndjson.gz")

	f, err := os.Create(gzPath)
	if err != nil {
		t.Fatal(err)
	}
	gw := gzip.NewWriter(f)
	lines := `{"remote_id":"IMG1","site_slug":"pilot","wp_post_id":10,"attached_file":"myorg/IMG1.JPG","rmt_modified":"2025-05-01T00:00:00Z"}
{"remote_id":"IMG1","wp_post_id":20,"attached_file":"myorg/IMG1.JPG","rmt_modified":"2025-05-01T00:00:00Z"}
{"remote_id":"IMG2","blog_id":3,"wp_post_id":30,"attached_file":"myorg/IMG2.jfif","rmt_modified":"2024-01-01T00:00:00Z"}
`
	if _, err := gw.Write([]byte(lines)); err != nil {
		t.Fatal(err)
	}
	_ = gw.Close()
	_ = f.Close()

	reg, err := config.NewSiteRegistry([]config.Site{
		{BlogID: 1, Slug: "main", Name: "Main"},
		{BlogID: 2, Slug: "pilot", Name: "Pilot"},
		{BlogID: 3, Slug: "sub3", Name: "Sub 3"},
	}, true)
	if err != nil {
		t.Fatal(err)
	}

	var got []store.SeedItem
	sum, err := StreamManifest(ManifestOptions{
		Path:         gzPath,
		ImageCDNBase: "https://cloudfront-us-east-1.images.arcpublishing.com",
		Registry:     reg,
		AllowedBlogs: map[int]bool{1: true, 2: true, 3: true},
	}, func(items []store.SeedItem) (store.SeedStats, error) {
		got = append(got, items...)
		return store.SeedStats{AssetsInserted: len(items), PlacementsNew: len(items)}, nil
	})
	if err != nil {
		t.Fatalf("StreamManifest: %v", err)
	}
	if sum.LinesRead != 3 || sum.RowsMatched != 3 || sum.RowsSkipped != 0 {
		t.Fatalf("unexpected manifest summary: %+v", sum)
	}
	if got[0].BlogID != 2 || got[0].DestRel != "sites/2/myorg/IMG1.JPG" {
		t.Fatalf("unexpected row 0: %+v", got[0])
	}
	// Row 1 omitted blog_id and site_slug -> defaulted to blog 1 ("main").
	if got[1].BlogID != 1 || got[1].SiteSlug != "main" || got[1].DestRel != "myorg/IMG1.JPG" {
		t.Fatalf("unexpected single-site default row 1: %+v", got[1])
	}
	if got[0].URL != "https://cloudfront-us-east-1.images.arcpublishing.com/myorg/IMG1.JPG" {
		t.Fatalf("unexpected derived URL: %s", got[0].URL)
	}
	if got[2].DestRel != "sites/3/myorg/IMG2.jfif" {
		t.Fatalf("expected non-normalized .jfif extension, got %q", got[2].DestRel)
	}
}
