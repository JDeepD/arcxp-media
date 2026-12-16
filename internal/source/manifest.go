package source

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/jdeepd/arcxp-media/internal/config"
	"github.com/jdeepd/arcxp-media/internal/store"
)

// ManifestRow is one JSON line in a WordPress stub export NDJSON file.
// Either `url` or `attached_file`/`dest_rel` must be present; missing pieces
// are derived deterministically without altering filenames or extensions.
type ManifestRow struct {
	RemoteID     string `json:"remote_id"`
	SourceType   string `json:"source_type"`
	BlogID       int    `json:"blog_id"`
	SiteSlug     string `json:"site_slug"`
	Website      string `json:"website"` // alias for site_slug
	WPPostID     int64  `json:"wp_post_id"`
	AttachedFile string `json:"attached_file"` // WordPress _wp_attached_file
	OriginalFile string `json:"original_file"` // Optional _arc_original_file (pre-normalized source path)
	PoolRel      string `json:"pool_rel"`
	DestRel      string `json:"dest_rel"`
	URL          string `json:"url"`
	MimeType     string `json:"mime_type"`
	Width        int    `json:"width"`
	Height       int    `json:"height"`
	RmtCreated   string `json:"rmt_created"`
	RmtModified  string `json:"rmt_modified"`
}

// ManifestOptions controls manifest reading and filtering.
type ManifestOptions struct {
	Path         string // file path (.ndjson, .jsonl, .gz) or "-" for stdin
	ImageCDNBase string
	Registry     *config.SiteRegistry
	AllowedBlogs map[int]bool // nil/empty = all blogs
	ModFrom      string
	ModTo        string
	Limit        int
	BatchSize    int
}

// ManifestSummary reports rows read and skipped while streaming a manifest.
type ManifestSummary struct {
	LinesRead     int64
	RowsMatched   int64
	RowsSkipped   int64
	AssetsNew     int64
	PlacementsNew int64
}

// StreamManifest reads an NDJSON (or .gz) manifest in batches and passes them to emit.
func StreamManifest(opts ManifestOptions, emit func([]store.SeedItem) (store.SeedStats, error)) (ManifestSummary, error) {
	var sum ManifestSummary
	if opts.BatchSize <= 0 {
		opts.BatchSize = 2000
	}

	fromBound, hasFrom, err := ParseDateBound(opts.ModFrom, false)
	if err != nil {
		return sum, fmt.Errorf("invalid --from: %w", err)
	}
	toBound, hasTo, err := ParseDateBound(opts.ModTo, true)
	if err != nil {
		return sum, fmt.Errorf("invalid --to: %w", err)
	}

	var rc io.ReadCloser
	if opts.Path == "-" {
		rc = io.NopCloser(os.Stdin)
	} else {
		f, err := os.Open(opts.Path)
		if err != nil {
			return sum, fmt.Errorf("open manifest %q: %w", opts.Path, err)
		}
		defer f.Close()
		rc = f
	}

	var reader io.Reader = rc
	if strings.HasSuffix(strings.ToLower(opts.Path), ".gz") {
		gz, err := gzip.NewReader(rc)
		if err != nil {
			return sum, fmt.Errorf("open gzip manifest %q: %w", opts.Path, err)
		}
		defer gz.Close()
		reader = gz
	}

	sc := bufio.NewScanner(reader)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)

	batch := make([]store.SeedItem, 0, opts.BatchSize)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		st, err := emit(batch)
		if err != nil {
			return err
		}
		sum.AssetsNew += int64(st.AssetsInserted)
		sum.PlacementsNew += int64(st.PlacementsNew)
		batch = batch[:0]
		return nil
	}

	lineNum := 0
	for sc.Scan() {
		lineNum++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		sum.LinesRead++

		var row ManifestRow
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			return sum, fmt.Errorf("manifest line %d: %w", lineNum, err)
		}

		item, ok, err := normalizeManifestRow(row, opts, fromBound, hasFrom, toBound, hasTo)
		if err != nil {
			return sum, fmt.Errorf("manifest line %d: %w", lineNum, err)
		}
		if !ok {
			sum.RowsSkipped++
			continue
		}

		batch = append(batch, item)
		sum.RowsMatched++

		if len(batch) >= opts.BatchSize {
			if err := flush(); err != nil {
				return sum, err
			}
		}
		if opts.Limit > 0 && sum.RowsMatched >= int64(opts.Limit) {
			break
		}
	}
	if err := sc.Err(); err != nil {
		return sum, fmt.Errorf("scan manifest: %w", err)
	}
	if err := flush(); err != nil {
		return sum, err
	}
	return sum, nil
}

func normalizeManifestRow(row ManifestRow, opts ManifestOptions, fromBound time.Time, hasFrom bool, toBound time.Time, hasTo bool) (store.SeedItem, bool, error) {
	// Resolve site (blog_id + slug).
	blogID := row.BlogID
	slug := strings.TrimSpace(row.SiteSlug)
	if slug == "" {
		slug = strings.TrimSpace(row.Website)
	}

	if opts.Registry != nil {
		if blogID > 0 {
			if s, ok := opts.Registry.ByID(blogID); ok {
				if slug == "" {
					slug = s.Slug
				}
			}
		} else if slug != "" {
			if s, ok := opts.Registry.BySlug(slug); ok {
				blogID = s.BlogID
				slug = s.Slug
			}
		}
	}

	if blogID <= 0 && slug == "" {
		// Single-site manifest row without explicit site metadata defaults to blog 1 ("main").
		blogID = 1
		if opts.Registry != nil {
			if s, ok := opts.Registry.ByID(1); ok {
				slug = s.Slug
			}
		}
		if slug == "" {
			slug = "main"
		}
	}

	if blogID <= 0 {
		return store.SeedItem{}, false, fmt.Errorf("cannot resolve blog_id (blog_id=%d, site_slug=%q)", row.BlogID, slug)
	}
	if slug == "" {
		slug = fmt.Sprintf("blog%d", blogID)
	}

	// Filter by target blogs if requested.
	if len(opts.AllowedBlogs) > 0 && !opts.AllowedBlogs[blogID] {
		return store.SeedItem{}, false, nil
	}

	// Filter by modified date range if requested (chronological UTC comparison).
	if (hasFrom || hasTo) && strings.TrimSpace(row.RmtModified) != "" {
		if modTime, _, ok := parseFlexibleTime(row.RmtModified); ok {
			if hasFrom && modTime.Before(fromBound) {
				return store.SeedItem{}, false, nil
			}
			if hasTo && modTime.After(toBound) {
				return store.SeedItem{}, false, nil
			}
		}
	}

	remoteID := strings.TrimSpace(row.RemoteID)

	// Derive canonical pool_rel (preserving exact filename & extension, no normalization).
	// Arc-tracked rows (with remote_id) deduplicate across subsites unless their explicit
	// pool_rel or URL path is site-scoped (sites/<N>/...). WP-native rows without remote_id
	// stay site-scoped so distinct per-blog uploads at the same relative path never collide.
	var poolRel string
	if strings.TrimSpace(row.PoolRel) != "" {
		poolRel = config.SafeRelPath(row.PoolRel)
		poolRel = strings.TrimPrefix(poolRel, "wp-content/uploads/")
		poolRel = strings.TrimPrefix(poolRel, "uploads/")
		poolRel = config.SafeRelPath(poolRel)
		if poolRel == "" {
			return store.SeedItem{}, false, nil // skip unsafe pool_rel (e.g. path traversal)
		}
	}

	var destRel string
	if strings.TrimSpace(row.DestRel) != "" {
		destRel = config.SafeRelPath(row.DestRel)
		destRel = strings.TrimPrefix(destRel, "wp-content/uploads/")
		destRel = strings.TrimPrefix(destRel, "uploads/")
		destRel = config.SafeRelPath(destRel)
		if destRel == "" {
			return store.SeedItem{}, false, nil // skip unsafe dest_rel (e.g. path traversal)
		}
	}

	if remoteID == "" {
		// Site-scoped WP-native row: preserve blog scoping in both dest_rel and pool_rel.
		if destRel == "" {
			rawPath := row.AttachedFile
			if strings.TrimSpace(rawPath) == "" && row.URL != "" {
				rawPath = siteScopedPathFromURL(row.URL)
			}
			destRel = config.DestRelForBlog(blogID, rawPath)
		}
		if destRel == "" {
			return store.SeedItem{}, false, nil
		}
		if poolRel == "" {
			poolRel = destRel
		}
		remoteID = fmt.Sprintf("blog%d:%s", blogID, destRel)
	} else {
		if poolRel == "" && strings.TrimSpace(row.OriginalFile) != "" {
			poolRel = config.PoolRelFromAttachedFile(row.OriginalFile)
		}
		if poolRel == "" && row.URL != "" {
			if urlPath := siteScopedPathFromURL(row.URL); strings.HasPrefix(urlPath, "sites/") {
				poolRel = urlPath
			}
		}
		if poolRel == "" {
			poolRel = config.PoolRelFromAttachedFile(row.AttachedFile)
		}
		if poolRel == "" {
			poolRel = config.PoolRelFromAttachedFile(destRel)
		}
		if poolRel == "" && row.URL != "" {
			poolRel = poolRelFromURL(row.URL)
		}
		if poolRel == "" {
			return store.SeedItem{}, false, nil // skip malformed row with no path or URL
		}
		if destRel == "" {
			destSource := config.PoolRelFromAttachedFile(row.AttachedFile)
			if destSource == "" {
				destSource = poolRel
			}
			destRel = config.DestRelForBlog(blogID, destSource)
		}
	}

	// Derive download URL if omitted.
	dlURL := strings.TrimSpace(row.URL)
	if dlURL == "" {
		base := strings.TrimRight(opts.ImageCDNBase, "/")
		if base == "" {
			return store.SeedItem{}, false, fmt.Errorf("row missing url and image_cdn_base is empty")
		}
		dlURL = base + "/" + strings.TrimLeft(poolRel, "/")
	}

	srcType := strings.TrimSpace(row.SourceType)
	if srcType == "" {
		srcType = "photo"
	}

	return store.SeedItem{
		RemoteID:   remoteID,
		SourceType: srcType,
		URL:        dlURL,
		PoolRel:    poolRel,
		MimeType:   strings.TrimSpace(row.MimeType),
		Width:      row.Width,
		Height:     row.Height,
		RmtCreated: NormalizeTimestampUTC(row.RmtCreated),
		RmtMod:     NormalizeTimestampUTC(row.RmtModified),
		BlogID:     blogID,
		SiteSlug:   slug,
		WPPostID:   row.WPPostID,
		DestRel:    destRel,
	}, true, nil
}

func siteScopedPathFromURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	p := config.SafeRelPath(u.Path)
	p = strings.TrimPrefix(p, "wp-content/uploads/")
	p = strings.TrimPrefix(p, "uploads/")
	return config.SafeRelPath(p)
}

func poolRelFromURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return config.PoolRelFromAttachedFile(u.Path)
}
