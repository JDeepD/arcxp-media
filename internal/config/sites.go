package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Site represents one WordPress site (either the single site or one blog in a
// WordPress Multisite network).
type Site struct {
	BlogID     int    `json:"blog_id"`
	Slug       string `json:"slug"`                  // Arc website ID or site slug
	Name       string `json:"name"`                  // Human-readable site name
	ProdDomain string `json:"prod_domain,omitempty"` // Optional production hostname
	Batch      string `json:"batch,omitempty"`       // Optional rollout batch (e.g. pilot, batch1, batch2)
}

// DefaultSingleSite is used when no multisite config file (ARCXP_MEDIA_SITES_FILE / --sites-file)
// is provided, allowing arcxp-media to work out of the box on single-site WordPress installs.
var DefaultSingleSite = []Site{
	{BlogID: 1, Slug: "main", Name: "Main Site", Batch: "default"},
}

// SiteRegistry provides lookups by blog ID, slug, and rollout batch.
type SiteRegistry struct {
	sites       []Site
	byID        map[int]Site
	bySlug      map[string]Site
	isMultisite bool
}

// LoadSiteRegistry loads sites from jsonPath if non-empty, otherwise defaults to
// a single-site WordPress configuration (blog_id=1, slug="main").
func LoadSiteRegistry(jsonPath string) (*SiteRegistry, error) {
	sites := DefaultSingleSite
	multisite := false
	if strings.TrimSpace(jsonPath) != "" {
		raw, err := os.ReadFile(jsonPath)
		if err != nil {
			return nil, fmt.Errorf("read sites file %q: %w", jsonPath, err)
		}
		var custom []Site
		if err := json.Unmarshal(raw, &custom); err != nil {
			return nil, fmt.Errorf("parse sites file %q: %w", jsonPath, err)
		}
		if len(custom) == 0 {
			return nil, fmt.Errorf("sites file %q contains no sites", jsonPath)
		}
		sites = custom
		multisite = len(custom) > 1 || (len(custom) == 1 && custom[0].BlogID > 1)
	}
	return NewSiteRegistry(sites, multisite)
}

// NewSiteRegistry validates and indexes a slice of Site definitions.
func NewSiteRegistry(sites []Site, isMultisite bool) (*SiteRegistry, error) {
	if len(sites) == 0 {
		return nil, fmt.Errorf("site registry cannot be empty")
	}
	reg := &SiteRegistry{
		sites:       make([]Site, len(sites)),
		byID:        make(map[int]Site, len(sites)),
		bySlug:      make(map[string]Site, len(sites)),
		isMultisite: isMultisite || len(sites) > 1,
	}
	copy(reg.sites, sites)
	sort.Slice(reg.sites, func(i, j int) bool { return reg.sites[i].BlogID < reg.sites[j].BlogID })

	for i, s := range reg.sites {
		if s.BlogID <= 0 {
			return nil, fmt.Errorf("invalid blog_id %d for site %q", s.BlogID, s.Slug)
		}
		slug := strings.ToLower(strings.TrimSpace(s.Slug))
		if slug == "" {
			return nil, fmt.Errorf("empty slug for blog_id %d", s.BlogID)
		}
		if _, dup := reg.byID[s.BlogID]; dup {
			return nil, fmt.Errorf("duplicate blog_id %d", s.BlogID)
		}
		if _, dup := reg.bySlug[slug]; dup {
			return nil, fmt.Errorf("duplicate site slug %q", slug)
		}
		if strings.TrimSpace(s.Name) == "" {
			s.Name = slug
		}
		s.Slug = slug
		if s.BlogID > 1 {
			reg.isMultisite = true
		}
		reg.sites[i] = s
		reg.byID[s.BlogID] = s
		reg.bySlug[slug] = s
	}
	return reg, nil
}

// IsMultisite reports whether the registry represents a multisite network.
func (r *SiteRegistry) IsMultisite() bool { return r.isMultisite }

// All returns all configured sites ordered by blog ID.
func (r *SiteRegistry) All() []Site {
	out := make([]Site, len(r.sites))
	copy(out, r.sites)
	return out
}

// ByID returns the site for blogID.
func (r *SiteRegistry) ByID(blogID int) (Site, bool) {
	s, ok := r.byID[blogID]
	return s, ok
}

// BySlug returns the site for a slug (case-insensitive).
func (r *SiteRegistry) BySlug(slug string) (Site, bool) {
	s, ok := r.bySlug[strings.ToLower(strings.TrimSpace(slug))]
	return s, ok
}

// Resolve looks up a single token which may be either a numeric blog ID or a slug.
func (r *SiteRegistry) Resolve(token string) (Site, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return Site{}, fmt.Errorf("empty site selector")
	}
	if id, err := strconv.Atoi(token); err == nil {
		if s, ok := r.ByID(id); ok {
			return s, nil
		}
		return Site{}, fmt.Errorf("unknown blog_id %d (configure --sites-file for multisite)", id)
	}
	if s, ok := r.BySlug(token); ok {
		return s, nil
	}
	return Site{}, fmt.Errorf("unknown site %q (run `arcxp-media sites` to see valid slugs and blog IDs)", token)
}

// ResolveTargets resolves --site (comma-separated slugs or blog IDs) and --batch
// (any batch name configured in sites.json, or "all"). If both are empty, returns nil (all sites).
func (r *SiteRegistry) ResolveTargets(siteArg, batchArg string) ([]Site, error) {
	siteArg = strings.TrimSpace(siteArg)
	batchArg = strings.ToLower(strings.TrimSpace(batchArg))

	if siteArg != "" && batchArg != "" {
		return nil, fmt.Errorf("cannot specify both --site and --batch")
	}
	if siteArg == "" && (batchArg == "" || batchArg == "all") {
		return nil, nil
	}

	if batchArg != "" {
		var out []Site
		for _, s := range r.sites {
			if strings.EqualFold(s.Batch, batchArg) {
				out = append(out, s)
			}
		}
		if len(out) == 0 {
			return nil, fmt.Errorf("unknown batch %q (run `arcxp-media sites` to see configured batches)", batchArg)
		}
		return out, nil
	}

	seen := make(map[int]bool)
	var out []Site
	for _, tok := range strings.Split(siteArg, ",") {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		s, err := r.Resolve(tok)
		if err != nil {
			return nil, err
		}
		if !seen[s.BlogID] {
			seen[s.BlogID] = true
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].BlogID < out[j].BlogID })
	return out, nil
}

// BlogIDs extracts sorted blog IDs from a slice of sites (nil if sites is empty).
func BlogIDs(sites []Site) []int {
	if len(sites) == 0 {
		return nil
	}
	ids := make([]int, len(sites))
	for i, s := range sites {
		ids[i] = s.BlogID
	}
	return ids
}

// SafeRelPath cleans a relative slash-separated path and rejects path traversal
// (".." segments), NUL bytes, and Windows drive prefixes. Leading slashes are trimmed.
// Returns "" if the path is empty or unsafe.
func SafeRelPath(raw string) string {
	p := strings.TrimSpace(raw)
	if p == "" || strings.ContainsRune(p, 0) {
		return ""
	}
	p = strings.ReplaceAll(p, "\\", "/")
	p = strings.TrimLeft(p, "/")
	if p == "" {
		return ""
	}
	for i, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return ""
		}
		if i == 0 && len(seg) >= 2 && seg[1] == ':' && isASCIILetter(seg[0]) {
			return ""
		}
	}
	p = path.Clean(p)
	if p == "" || p == "." || p == "/" || p == ".." || strings.HasPrefix(p, "../") || strings.HasPrefix(p, "/") {
		return ""
	}
	return p
}

// SafeJoin joins rel under baseDir and guarantees the resulting path stays strictly
// inside baseDir. Rejects empty paths, absolute paths, NUL bytes, Windows drive prefixes,
// and any ".." traversal segment.
func SafeJoin(baseDir, rel string) (string, error) {
	trimmed := strings.TrimSpace(rel)
	if trimmed == "" {
		return "", fmt.Errorf("empty relative path")
	}
	if strings.ContainsRune(trimmed, 0) {
		return "", fmt.Errorf("path contains NUL byte")
	}
	slashed := strings.ReplaceAll(trimmed, "\\", "/")
	if strings.HasPrefix(slashed, "/") {
		return "", fmt.Errorf("absolute path not allowed: %q", rel)
	}
	clean := SafeRelPath(slashed)
	if clean == "" {
		return "", fmt.Errorf("unsafe relative path: %q", rel)
	}

	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return "", fmt.Errorf("resolve base dir %q: %w", baseDir, err)
	}
	joinedAbs := filepath.Join(absBase, filepath.FromSlash(clean))
	relCheck, err := filepath.Rel(absBase, joinedAbs)
	if err != nil || relCheck == "." || relCheck == ".." ||
		strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) ||
		filepath.IsAbs(relCheck) {
		return "", fmt.Errorf("path %q escapes base directory", rel)
	}
	return filepath.Join(baseDir, filepath.FromSlash(clean)), nil
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// PoolRelFromAttachedFile normalizes a WordPress _wp_attached_file value into a
// canonical relative path inside pool/ without altering filename or extension.
// Example: "/myorg/ABC.JPG" -> "myorg/ABC.JPG"
// Example: "sites/2/myorg/ABC.JPG" -> "myorg/ABC.JPG"
// Returns "" for empty or unsafe paths (e.g. containing ".." traversal segments).
func PoolRelFromAttachedFile(attached string) string {
	p := SafeRelPath(attached)
	if p == "" {
		return ""
	}
	if strings.HasPrefix(p, "wp-content/uploads/") {
		p = strings.TrimPrefix(p, "wp-content/uploads/")
	}
	if strings.HasPrefix(p, "uploads/") {
		p = strings.TrimPrefix(p, "uploads/")
	}
	if strings.HasPrefix(p, "sites/") {
		rest := strings.TrimPrefix(p, "sites/")
		if idx := strings.IndexByte(rest, '/'); idx > 0 {
			if _, err := strconv.Atoi(rest[:idx]); err == nil {
				p = rest[idx+1:]
			}
		}
	}
	return SafeRelPath(p)
}

// DestRelForBlog builds the path inside /wp-content/uploads/ for a blog.
// Blog 1 (single-site or multisite root): "<poolRel>"
// Blog N > 1 (multisite subsite): "sites/<N>/<poolRel>"
func DestRelForBlog(blogID int, poolRel string) string {
	clean := PoolRelFromAttachedFile(poolRel)
	if clean == "" {
		return ""
	}
	if blogID <= 1 {
		return clean
	}
	return fmt.Sprintf("sites/%d/%s", blogID, clean)
}
