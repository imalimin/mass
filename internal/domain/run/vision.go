package run

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io/fs"
	"mime"
	"strings"
)

const (
	MaxImageBytes        = 3 << 20
	MaxImageUploadBytes  = 20 << 20
	MaxImageDecodePixels = 16_000_000
	MaxImagesPerTurn     = 8
	DefaultMaxToolImages = 0
	MaxImageDimension    = 16384
	ImageDirName         = "images"
)

type ImageLoader func(ctx context.Context, s Snapshot, img ImagePart) ([]byte, error)

type imageLoaderKey struct{}

func WithImageLoader(ctx context.Context, loader ImageLoader) context.Context {
	if loader == nil {
		return ctx
	}
	return context.WithValue(ctx, imageLoaderKey{}, loader)
}

func ImageLoaderFrom(ctx context.Context) ImageLoader {
	if ctx == nil {
		return nil
	}
	loader, _ := ctx.Value(imageLoaderKey{}).(ImageLoader)
	return loader
}

func NormalizeImageMediaType(media string) (canonical string, ext string, ok bool) {
	base, _, err := mime.ParseMediaType(media)
	if err != nil {
		return "", "", false
	}
	switch strings.ToLower(strings.TrimSpace(base)) {
	case "image/jpeg", "image/jpg":
		return "image/jpeg", ".jpg", true
	case "image/png":
		return "image/png", ".png", true
	case "image/webp":
		return "image/webp", ".webp", true
	case "image/gif":
		return "image/gif", ".gif", true
	default:
		return "", "", false
	}
}

func IsImageMediaType(media string) bool {
	_, _, ok := NormalizeImageMediaType(media)
	return ok
}

func HasImageMediaPrefix(media string) bool {
	base, _, err := mime.ParseMediaType(media)
	if err != nil {
		return false
	}
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(base)), "image/")
}

// ValidRelativeImagePath checks that p is a clean relative path directly inside
// the session's sibling images/ directory (e.g. "images/<object_id>.png").
func ValidRelativeImagePath(p string) bool {
	if !fs.ValidPath(p) || len(p) > 256 || strings.ContainsAny(p, "\\\r\n\x00") {
		return false
	}
	rest, ok := strings.CutPrefix(p, ImageDirName+"/")
	if !ok || rest == "" || strings.Contains(rest, "/") {
		return false
	}
	dot := strings.LastIndexByte(rest, '.')
	if dot <= 0 || dot == len(rest)-1 {
		return false
	}
	switch rest[dot:] {
	case ".jpg", ".png", ".webp", ".gif":
	default:
		return false
	}
	for _, r := range rest[:dot] {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// SniffImageMediaType detects a supported image format (PNG, JPEG, GIF, WebP)
// from a leading magic-header prefix (at most 16 bytes required).
func SniffImageMediaType(header []byte) (mediaType string, ok bool) {
	switch {
	case len(header) >= 8 && bytes.Equal(header[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}):
		return "image/png", true
	case len(header) >= 3 && header[0] == 0xff && header[1] == 0xd8 && header[2] == 0xff:
		return "image/jpeg", true
	case len(header) >= 6 && (string(header[:6]) == "GIF87a" || string(header[:6]) == "GIF89a"):
		return "image/gif", true
	case len(header) >= 12 && string(header[:4]) == "RIFF" && string(header[8:12]) == "WEBP":
		return "image/webp", true
	default:
		return "", false
	}
}

// InspectImage sniffs the image format by magic header, validates supported
// formats (JPEG, PNG, WebP, GIF) within MaxImageBytes, and extracts pixel
// dimensions without decoding full pixel buffers.
func InspectImage(raw []byte) (mediaType string, ext string, width int, height int, err error) {
	return InspectImageWithLimit(raw, MaxImageBytes)
}

// InspectImageWithLimit sniffs the image format by magic header, validates
// supported formats (JPEG, PNG, WebP, GIF) within maxBytes, and extracts pixel
// dimensions without decoding full pixel buffers.
func InspectImageWithLimit(raw []byte, maxBytes int64) (mediaType string, ext string, width int, height int, err error) {
	if len(raw) == 0 || int64(len(raw)) > maxBytes {
		return "", "", 0, 0, errors.New("invalid image size")
	}
	switch {
	case len(raw) >= 8 && bytes.Equal(raw[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}):
		mediaType, ext = "image/png", ".png"
		cfg, _, decErr := image.DecodeConfig(bytes.NewReader(raw))
		if decErr != nil {
			return "", "", 0, 0, decErr
		}
		width, height = cfg.Width, cfg.Height
	case len(raw) >= 3 && raw[0] == 0xff && raw[1] == 0xd8 && raw[2] == 0xff:
		mediaType, ext = "image/jpeg", ".jpg"
		cfg, _, decErr := image.DecodeConfig(bytes.NewReader(raw))
		if decErr != nil {
			return "", "", 0, 0, decErr
		}
		width, height = cfg.Width, cfg.Height
	case len(raw) >= 6 && (string(raw[:6]) == "GIF87a" || string(raw[:6]) == "GIF89a"):
		mediaType, ext = "image/gif", ".gif"
		cfg, _, decErr := image.DecodeConfig(bytes.NewReader(raw))
		if decErr != nil {
			return "", "", 0, 0, decErr
		}
		width, height = cfg.Width, cfg.Height
	case len(raw) >= 16 && string(raw[:4]) == "RIFF" && string(raw[8:12]) == "WEBP":
		mediaType, ext = "image/webp", ".webp"
		w, h, decErr := decodeWebPConfig(raw)
		if decErr != nil {
			return "", "", 0, 0, decErr
		}
		width, height = w, h
	default:
		return "", "", 0, 0, errors.New("unsupported image format")
	}
	if width < 1 || height < 1 || width > MaxImageDimension || height > MaxImageDimension {
		return "", "", 0, 0, errors.New("invalid image dimensions")
	}
	return mediaType, ext, width, height, nil
}

func decodeWebPConfig(raw []byte) (int, int, error) {
	if len(raw) < 20 {
		return 0, 0, errors.New("truncated webp header")
	}
	chunk := string(raw[12:16])
	switch chunk {
	case "VP8 ":
		if len(raw) < 30 {
			return 0, 0, errors.New("truncated vp8 header")
		}
		if raw[23] != 0x9d || raw[24] != 0x01 || raw[25] != 0x2a {
			return 0, 0, errors.New("invalid vp8 frame sync")
		}
		w := int(binary.LittleEndian.Uint16(raw[26:28]) & 0x3fff)
		h := int(binary.LittleEndian.Uint16(raw[28:30]) & 0x3fff)
		return w, h, nil
	case "VP8L":
		if len(raw) < 25 || raw[20] != 0x2f {
			return 0, 0, errors.New("invalid vp8l header")
		}
		bits := binary.LittleEndian.Uint32(raw[21:25])
		w := int(bits&0x3fff) + 1
		h := int((bits>>14)&0x3fff) + 1
		return w, h, nil
	case "VP8X":
		if len(raw) < 30 {
			return 0, 0, errors.New("truncated vp8x header")
		}
		w := (int(raw[24]) | int(raw[25])<<8 | int(raw[26])<<16) + 1
		h := (int(raw[27]) | int(raw[28])<<8 | int(raw[29])<<16) + 1
		return w, h, nil
	default:
		return 0, 0, errors.New("unsupported webp chunk")
	}
}
