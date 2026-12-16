package normalizer

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"os"
	"strings"
	"sync"

	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"
)

// FormatKind identifies the actual binary format detected from file magic bytes.
type FormatKind string

const (
	FormatUnknown FormatKind = "unknown"
	FormatJPEG    FormatKind = "jpeg"
	FormatPNG     FormatKind = "png"
	FormatGIF     FormatKind = "gif"
	FormatWebP    FormatKind = "webp"
	FormatTIFF    FormatKind = "tiff"
	FormatBMP     FormatKind = "bmp"
	FormatHEIC    FormatKind = "heic"
	FormatAVIF    FormatKind = "avif"
	FormatMP4     FormatKind = "mp4"
	FormatSVG     FormatKind = "svg"
)

var (
	pngSig = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

	errUnsupportedFormat = errors.New("unsupported image format")
	errImageTooLarge     = errors.New("image exceeds max-decode-mp limit")
)

// SniffFormat inspects the leading bytes (typically up to 512 bytes) of a file
// and returns its detected binary format.
func SniffFormat(header []byte) FormatKind {
	if len(header) >= 3 && header[0] == 0xff && header[1] == 0xd8 && header[2] == 0xff {
		return FormatJPEG
	}
	if len(header) >= 8 && bytes.Equal(header[:8], pngSig) {
		return FormatPNG
	}
	if len(header) >= 6 && (bytes.Equal(header[:6], []byte("GIF87a")) || bytes.Equal(header[:6], []byte("GIF89a"))) {
		return FormatGIF
	}
	if len(header) >= 12 && bytes.Equal(header[:4], []byte("RIFF")) && bytes.Equal(header[8:12], []byte("WEBP")) {
		return FormatWebP
	}
	if len(header) >= 4 {
		// Little-endian (II 42) or big-endian (MM 42) TIFF.
		if (header[0] == 'I' && header[1] == 'I' && header[2] == 0x2a && header[3] == 0x00) ||
			(header[0] == 'M' && header[1] == 'M' && header[2] == 0x00 && header[3] == 0x2a) {
			return FormatTIFF
		}
	}
	if len(header) >= 18 && header[0] == 'B' && header[1] == 'M' {
		dibSize := binary.LittleEndian.Uint32(header[14:18])
		switch dibSize {
		case 12, 40, 52, 56, 64, 108, 124:
			return FormatBMP
		}
	}
	if len(header) >= 12 && bytes.Equal(header[4:8], []byte("ftyp")) {
		if kind := sniffISOBMFF(header); kind != FormatUnknown {
			return kind
		}
	}

	trimmed := strings.ToLower(strings.TrimSpace(string(header)))
	if strings.HasPrefix(trimmed, "<svg") || (strings.HasPrefix(trimmed, "<?xml") && strings.Contains(trimmed, "<svg")) {
		return FormatSVG
	}
	return FormatUnknown
}

func sniffISOBMFF(header []byte) FormatKind {
	boxSize := int(binary.BigEndian.Uint32(header[0:4]))
	end := len(header)
	if boxSize >= 12 && boxSize < end {
		end = boxSize
	}

	brands := make([]string, 0, 8)
	brands = append(brands, string(header[8:12]))
	for off := 16; off+4 <= end; off += 4 {
		brands = append(brands, string(header[off:off+4]))
	}

	hasVideo := false
	for _, b := range brands {
		switch b {
		case "heic", "heix", "hevc", "hevx", "heif", "heim", "heis", "mif1", "msf1":
			return FormatHEIC
		case "avif", "avis":
			return FormatAVIF
		case "isom", "iso2", "iso5", "iso6", "mp41", "mp42", "M4V ", "M4A ", "qt  ", "avc1", "dash", "3gp4", "3gp5", "3gp6", "f4v ":
			hasVideo = true
		}
	}
	if hasVideo {
		return FormatMP4
	}
	return FormatUnknown
}

func isAnimatedWebP(header []byte) bool {
	return len(header) >= 21 &&
		bytes.Equal(header[:4], []byte("RIFF")) &&
		bytes.Equal(header[8:12], []byte("WEBP")) &&
		bytes.Equal(header[12:16], []byte("VP8X")) &&
		(header[20]&0x02) != 0
}

// probeDimensions reads width and height from an image header without full decode.
func probeDimensions(filePath string) (int, int, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	cfg, _, err := image.DecodeConfig(f)
	if err != nil {
		return 0, 0, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return 0, 0, fmt.Errorf("invalid image dimensions %dx%d", cfg.Width, cfg.Height)
	}
	return cfg.Width, cfg.Height, nil
}

// transcodePureGoToJPEG decodes a PNG/GIF/WebP/TIFF/BMP file in pure Go, applies
// TIFF EXIF orientation when present, composites any alpha channel over white,
// and encodes a baseline JPEG at dstPath.
func transcodePureGoToJPEG(
	ctx context.Context,
	srcPath, dstPath string,
	kind FormatKind,
	quality int,
	maxDecodeMP int,
	budget *pixelBudget,
) (width, height int, size int64, err error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, 0, err
	}
	if quality < 1 || quality > 100 {
		quality = DefaultQuality
	}

	f, err := os.Open(srcPath)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("open source: %w", err)
	}
	defer f.Close()

	cfg, _, err := image.DecodeConfig(f)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("decode header: %w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return 0, 0, 0, fmt.Errorf("invalid image dimensions %dx%d", cfg.Width, cfg.Height)
	}

	pixels := int64(cfg.Width) * int64(cfg.Height)
	if maxDecodeMP > 0 && pixels > int64(maxDecodeMP)*1_000_000 {
		return 0, 0, 0, fmt.Errorf("%w (%dx%d = %.1f MP > %d MP)", errImageTooLarge, cfg.Width, cfg.Height, float64(pixels)/1_000_000, maxDecodeMP)
	}

	if budget != nil {
		acquired, acqErr := budget.Acquire(ctx, pixels)
		if acqErr != nil {
			return 0, 0, 0, acqErr
		}
		defer budget.Release(acquired)
	}

	orient := 1
	if kind == FormatTIFF {
		orient = readTIFFOrientation(f)
	}

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0, 0, 0, fmt.Errorf("seek source: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return 0, 0, 0, err
	}

	img, _, err := image.Decode(f)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("decode pixels: %w", err)
	}

	if orient >= 2 && orient <= 8 {
		img = applyOrientation(img, orient)
	}
	img = flattenToWhite(img)

	outFile, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("create output jpeg: %w", err)
	}
	encErr := jpeg.Encode(outFile, img, &jpeg.Options{Quality: quality})
	closeErr := outFile.Close()
	if encErr != nil {
		_ = os.Remove(dstPath)
		return 0, 0, 0, fmt.Errorf("encode jpeg: %w", encErr)
	}
	if closeErr != nil {
		_ = os.Remove(dstPath)
		return 0, 0, 0, fmt.Errorf("close output jpeg: %w", closeErr)
	}

	return verifyEncodedJPEG(dstPath)
}

func verifyEncodedJPEG(path string) (int, int, int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("stat encoded jpeg: %w", err)
	}
	if info.Size() <= 0 {
		return 0, 0, 0, fmt.Errorf("encoded jpeg is empty (0 bytes)")
	}
	w, h, err := probeDimensions(path)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("verify encoded jpeg header: %w", err)
	}
	return w, h, info.Size(), nil
}

// flattenToWhite composites semi-transparent images onto a solid white background
// so JPEG encoding never turns transparent pixels black.
func flattenToWhite(src image.Image) image.Image {
	type opaquer interface {
		Opaque() bool
	}
	if op, ok := src.(opaquer); ok && op.Opaque() {
		return src
	}
	b := src.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(dst, dst.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
	draw.Draw(dst, dst.Bounds(), src, b.Min, draw.Over)
	return dst
}

// readTIFFOrientation extracts EXIF/TIFF tag 0x0112 (Orientation, 1..8) from IFD0.
// Returns 1 (normal) if missing or unreadable.
func readTIFFOrientation(rs io.ReadSeeker) int {
	if _, err := rs.Seek(0, io.SeekStart); err != nil {
		return 1
	}
	var hdr [8]byte
	if _, err := io.ReadFull(rs, hdr[:]); err != nil {
		return 1
	}
	var bo binary.ByteOrder
	switch {
	case hdr[0] == 'I' && hdr[1] == 'I' && hdr[2] == 0x2a && hdr[3] == 0x00:
		bo = binary.LittleEndian
	case hdr[0] == 'M' && hdr[1] == 'M' && hdr[2] == 0x00 && hdr[3] == 0x2a:
		bo = binary.BigEndian
	default:
		return 1
	}

	ifdOffset := int64(bo.Uint32(hdr[4:8]))
	if ifdOffset < 8 {
		return 1
	}
	if _, err := rs.Seek(ifdOffset, io.SeekStart); err != nil {
		return 1
	}
	var countBuf [2]byte
	if _, err := io.ReadFull(rs, countBuf[:]); err != nil {
		return 1
	}
	count := int(bo.Uint16(countBuf[:]))
	if count <= 0 || count > 2048 {
		return 1
	}
	entries := make([]byte, count*12)
	if _, err := io.ReadFull(rs, entries); err != nil {
		return 1
	}
	for i := 0; i < count; i++ {
		off := i * 12
		tag := bo.Uint16(entries[off : off+2])
		if tag != 0x0112 {
			continue
		}
		typ := bo.Uint16(entries[off+2 : off+4])
		num := bo.Uint32(entries[off+4 : off+8])
		if typ == 3 && num >= 1 { // SHORT
			val := int(bo.Uint16(entries[off+8 : off+10]))
			if val >= 1 && val <= 8 {
				return val
			}
		}
		break
	}
	return 1
}

// applyOrientation transforms src according to EXIF orientation codes 2..8.
func applyOrientation(src image.Image, orient int) image.Image {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	var dst *image.RGBA
	switch orient {
	case 2, 3, 4:
		dst = image.NewRGBA(image.Rect(0, 0, w, h))
	case 5, 6, 7, 8:
		dst = image.NewRGBA(image.Rect(0, 0, h, w))
	default:
		return src
	}

	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := src.At(b.Min.X+x, b.Min.Y+y)
			switch orient {
			case 2: // flip horizontal
				dst.Set(w-1-x, y, c)
			case 3: // rotate 180
				dst.Set(w-1-x, h-1-y, c)
			case 4: // flip vertical
				dst.Set(x, h-1-y, c)
			case 5: // transpose
				dst.Set(y, x, c)
			case 6: // rotate 90 CW
				dst.Set(h-1-y, x, c)
			case 7: // transverse
				dst.Set(h-1-y, w-1-x, c)
			case 8: // rotate 270 CW (90 CCW)
				dst.Set(y, w-1-x, c)
			}
		}
	}
	return dst
}

// pixelBudget caps concurrent decoded pixels across workers to bound peak RAM.
type pixelBudget struct {
	mu     sync.Mutex
	limit  int64
	avail  int64
	notify chan struct{}
}

func newPixelBudget(limit int64) *pixelBudget {
	if limit <= 0 {
		limit = 64_000_000
	}
	return &pixelBudget{
		limit:  limit,
		avail:  limit,
		notify: make(chan struct{}),
	}
}

func (b *pixelBudget) Acquire(ctx context.Context, cost int64) (int64, error) {
	if cost <= 0 {
		cost = 1
	}
	if cost > b.limit {
		cost = b.limit
	}
	for {
		b.mu.Lock()
		if b.avail >= cost {
			b.avail -= cost
			b.mu.Unlock()
			return cost, nil
		}
		ch := b.notify
		b.mu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
}

func (b *pixelBudget) Release(cost int64) {
	if cost <= 0 {
		return
	}
	b.mu.Lock()
	b.avail += cost
	if b.avail > b.limit {
		b.avail = b.limit
	}
	close(b.notify)
	b.notify = make(chan struct{})
	b.mu.Unlock()
}
