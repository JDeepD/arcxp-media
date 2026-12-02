package packer

import (
	"fmt"
	"os"
	"path"
	"strings"
)

const (
	// VIPUploadsPrefix is prepended when checking VIP's 255-char maximum path length.
	VIPUploadsPrefix = "/wp-content/uploads/"
	// DefaultMaxPathLen is WordPress VIP Media Import's maximum full path length.
	DefaultMaxPathLen = 255
	// DefaultAllowExt is the strict default WordPress VIP image allowlist.
	DefaultAllowExt = "jpg,jpeg,jpe,png,gif,webp,ico,avif"
)

// Validator checks whether a downloaded file and its destination path satisfy
// WordPress VIP Media Import rules without normalizing filenames.
type Validator struct {
	MaxFileBytes int64
	MaxPathLen   int
	AllowedExts  map[string]bool
	AllowAnyExt  bool
}

// NewValidator builds a Validator from comma-separated allowlist + extra extensions.
func NewValidator(maxFileMB int, allowExtCSV, extraExtCSV string, allowAnyExt bool) *Validator {
	if maxFileMB <= 0 {
		maxFileMB = 2048
	}
	if strings.TrimSpace(allowExtCSV) == "" {
		allowExtCSV = DefaultAllowExt
	}

	allowed := make(map[string]bool)
	addCSV := func(csv string) {
		for _, tok := range strings.Split(csv, ",") {
			ext := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(tok, ".")))
			if ext != "" {
				allowed[ext] = true
			}
		}
	}
	addCSV(allowExtCSV)
	addCSV(extraExtCSV)

	return &Validator{
		MaxFileBytes: int64(maxFileMB) * 1024 * 1024,
		MaxPathLen:   DefaultMaxPathLen,
		AllowedExts:  allowed,
		AllowAnyExt:  allowAnyExt,
	}
}

// Validate checks destRel (relative to /wp-content/uploads/) and the file at poolPath.
// Returns (fileSize, skipReason). Empty skipReason means valid for VIP import.
func (v *Validator) Validate(destRel, poolPath string) (int64, string) {
	cleanDest := strings.TrimLeft(strings.ReplaceAll(destRel, "\\", "/"), "/")
	if cleanDest == "" {
		return 0, "empty-path"
	}

	// 1. Reject hidden segments (e.g. .DS_Store, .thumbs, or leading-dot dirs).
	for _, seg := range strings.Split(cleanDest, "/") {
		if seg == "" || strings.HasPrefix(seg, ".") {
			return 0, "hidden"
		}
	}

	// 2. Reject paths exceeding VIP's 255-character limit.
	if len(VIPUploadsPrefix+cleanDest) > v.MaxPathLen {
		return 0, "path-too-long"
	}

	// 3. Extension check (no filename normalization).
	ext := path.Ext(cleanDest)
	if ext == "" || ext == "." {
		return 0, "no-extension"
	}
	extLower := strings.ToLower(strings.TrimPrefix(ext, "."))
	if !v.AllowAnyExt && !v.AllowedExts[extLower] {
		return 0, fmt.Sprintf("disallowed-ext:.%s", extLower)
	}

	// 4. Verify real file on disk.
	info, err := os.Stat(poolPath)
	if err != nil || info.IsDir() {
		return 0, "missing-on-disk"
	}
	if info.Size() <= 0 {
		return 0, "empty-file"
	}
	if v.MaxFileBytes > 0 && info.Size() > v.MaxFileBytes {
		return 0, "too-large"
	}

	return info.Size(), ""
}
