package normalizer

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// HEICConverter wraps an optional external CLI tool capable of transcoding
// HEIC/HEIF images to JPEG (heif-convert, magick, convert, or ffmpeg).
type HEICConverter struct {
	Kind string // "heif-convert", "magick", "convert", "ffmpeg"
	Bin  string // resolved executable path
}

// ResolveHEICConverter resolves an external HEIC converter according to pref:
//   - "none" / "off": returns (nil, nil) (HEIC conversion disabled).
//   - "" / "auto": searches PATH for heif-convert, magick, convert, ffmpeg; returns (nil, nil) if none found.
//   - explicit name or path: resolves and returns an error if unavailable.
func ResolveHEICConverter(pref string) (*HEICConverter, error) {
	p := strings.TrimSpace(pref)
	lower := strings.ToLower(p)
	if lower == "none" || lower == "off" {
		return nil, nil
	}
	if p == "" || lower == "auto" {
		for _, name := range []string{"heif-convert", "magick", "convert", "ffmpeg"} {
			if bin, err := exec.LookPath(name); err == nil {
				return &HEICConverter{Kind: name, Bin: bin}, nil
			}
		}
		return nil, nil
	}

	bin, err := exec.LookPath(p)
	if err != nil {
		return nil, fmt.Errorf("heic tool %q not found: %w", p, err)
	}
	base := strings.ToLower(filepath.Base(bin))
	kind := ""
	switch {
	case strings.Contains(base, "heif-convert"):
		kind = "heif-convert"
	case strings.Contains(base, "magick"):
		kind = "magick"
	case strings.Contains(base, "convert"):
		kind = "convert"
	case strings.Contains(base, "ffmpeg"):
		kind = "ffmpeg"
	default:
		return nil, fmt.Errorf("unsupported --heic-tool %q (supported: auto, heif-convert, magick, convert, ffmpeg, none)", p)
	}
	return &HEICConverter{Kind: kind, Bin: bin}, nil
}

// ConvertToJPEG transcodes a HEIC/HEIF file at srcPath to a verified JPEG at dstPath.
func (c *HEICConverter) ConvertToJPEG(ctx context.Context, srcPath, dstPath string, quality int) (int, int, int64, error) {
	if c == nil {
		return 0, 0, 0, fmt.Errorf("no HEIC converter available (install libheif-examples, imagemagick, or ffmpeg)")
	}
	if quality < 1 || quality > 100 {
		quality = DefaultQuality
	}

	// Run inside a private temp directory with an explicit .jpg output filename so
	// tools that infer format from extension (heif-convert, magick, ffmpeg) work cleanly
	// and auxiliary multi-frame outputs (e.g. heif-convert out-1.jpg) are cleaned up.
	workDir, err := os.MkdirTemp(filepath.Dir(dstPath), ".arcxp-heic-*")
	if err != nil {
		return 0, 0, 0, fmt.Errorf("create heic temp dir: %w", err)
	}
	defer os.RemoveAll(workDir)

	outPath := filepath.Join(workDir, "out.jpg")
	var args []string
	switch c.Kind {
	case "heif-convert":
		args = []string{"-q", strconv.Itoa(quality), srcPath, outPath}
	case "magick", "convert":
		// Append [0] so multi-frame HEIC sequences render only the primary frame.
		args = []string{srcPath + "[0]", "-auto-orient", "-background", "white", "-alpha", "remove", "-alpha", "off", "-quality", strconv.Itoa(quality), outPath}
	case "ffmpeg":
		// Map quality 1..100 to ffmpeg MJPEG qscale 31..2 (higher quality -> lower q:v).
		qscale := 2 + ((100-quality)*29)/100
		if qscale < 2 {
			qscale = 2
		}
		if qscale > 31 {
			qscale = 31
		}
		args = []string{"-y", "-v", "error", "-i", srcPath, "-frames:v", "1", "-q:v", strconv.Itoa(qscale), outPath}
	default:
		return 0, 0, 0, fmt.Errorf("unsupported heic converter kind %q", c.Kind)
	}

	cmd := exec.CommandContext(ctx, c.Bin, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return 0, 0, 0, fmt.Errorf("%s failed: %w (%s)", c.Kind, err, msg)
		}
		return 0, 0, 0, fmt.Errorf("%s failed: %w", c.Kind, err)
	}

	// heif-convert writes out-1.jpg instead of out.jpg for multi-image HEIC files.
	produced := outPath
	if _, err := os.Stat(produced); os.IsNotExist(err) {
		alt := filepath.Join(workDir, "out-1.jpg")
		if _, altErr := os.Stat(alt); altErr == nil {
			produced = alt
		}
	}

	if err := os.Rename(produced, dstPath); err != nil {
		return 0, 0, 0, fmt.Errorf("move heic output to %q: %w", dstPath, err)
	}
	_ = os.Chmod(dstPath, 0o644)

	return verifyEncodedJPEG(dstPath)
}
