package normalizer

import (
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/jdeepd/arcxp-media/internal/config"
	"github.com/jdeepd/arcxp-media/internal/packer"
)

const (
	// DefaultPassthroughExt lists non-image extensions that VIP allows and normalize
	// must never rewrite or transcode (e.g. MP4 videos living in Photo Center).
	DefaultPassthroughExt = "mp4"

	// DefaultQuality is the JPEG encoding quality used when transcoding non-JPEG images.
	DefaultQuality = 90

	// DefaultMaxDecodeMP caps decoded image size per file to prevent OOM spikes.
	DefaultMaxDecodeMP = 50
)

// BuildKeepExts builds the lowercase extension lookup set and sorted slice of
// extensions that normalize leaves completely untouched (allowlist + passthrough).
func BuildKeepExts(allowExtCSV, passthroughExtCSV string) (map[string]bool, []string) {
	if strings.TrimSpace(allowExtCSV) == "" {
		allowExtCSV = packer.DefaultAllowExt
	}
	keep := make(map[string]bool)
	addCSV := func(csv string) {
		for _, tok := range strings.Split(csv, ",") {
			ext := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(tok, ".")))
			if ext != "" {
				keep[ext] = true
			}
		}
	}
	addCSV(allowExtCSV)
	addCSV(passthroughExtCSV)

	list := make([]string, 0, len(keep))
	for ext := range keep {
		list = append(list, ext)
	}
	sort.Strings(list)
	return keep, list
}

// NormalizePoolRel applies the deterministic VIP extension convention:
//   - Paths whose lowercase extension is in keepExts are returned unchanged (changed=false).
//   - All other paths (disallowed, malformed, or missing extensions) deterministically
//     map to "<dir>/<basename>.jpg" (changed=true).
//
// Rejects empty, unsafe, or hidden-segment paths.
func NormalizePoolRel(poolRel string, keepExts map[string]bool) (string, bool, error) {
	clean := config.SafeRelPath(poolRel)
	if clean == "" {
		return "", false, fmt.Errorf("empty or unsafe pool_rel %q", poolRel)
	}
	for _, seg := range strings.Split(clean, "/") {
		if seg == "" || strings.HasPrefix(seg, ".") {
			return "", false, fmt.Errorf("hidden path segment in pool_rel %q", poolRel)
		}
	}

	ext := path.Ext(clean)
	extLower := strings.ToLower(strings.TrimPrefix(ext, "."))
	if extLower != "" && keepExts[extLower] {
		return clean, false, nil
	}

	base := strings.TrimSuffix(clean, ext)
	if base == "" || strings.HasSuffix(base, "/") {
		return "", false, fmt.Errorf("cannot derive basename for pool_rel %q", poolRel)
	}
	target := base + ".jpg"
	if target == clean {
		return clean, false, nil
	}
	return target, true, nil
}
