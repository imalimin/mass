package run

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/draw"
	"image/jpeg"
	"math"
)

const jpegDowngradeQuality = 85

type ImageDowngradeTier struct {
	Name  string
	Long  int
	Short int
}

// ImageDowngradeTiers defines the ordered JPEG downgrade ladder applied when an
// uploaded image exceeds MaxImageBytes (4K -> 2K -> 1080p -> 720p).
var ImageDowngradeTiers = []ImageDowngradeTier{
	{Name: "4k", Long: 3840, Short: 2160},
	{Name: "2k", Long: 2560, Short: 1440},
	{Name: "1080p", Long: 1920, Short: 1080},
	{Name: "720p", Long: 1280, Short: 720},
}

// PrepareImage validates an uploaded image against expectedMedia and ensures
// the output satisfies MaxImageBytes. Images already within MaxImageBytes are
// returned untouched; larger images are progressively converted to JPEG across
// 4K, 2K, 1080p, and 720p until the encoded size fits within MaxImageBytes.
func PrepareImage(raw []byte, expectedMedia string) (out []byte, mediaType string, ext string, width int, height int, err error) {
	return prepareImageWithLimit(raw, expectedMedia, MaxImageBytes)
}

func prepareImageWithLimit(raw []byte, expectedMedia string, maxBytes int64) (out []byte, mediaType string, ext string, width int, height int, err error) {
	detectedMedia, detectedExt, w, h, err := InspectImageWithLimit(raw, MaxImageUploadBytes)
	if err != nil || detectedMedia != expectedMedia {
		return nil, "", "", 0, 0, errors.New("invalid image content")
	}
	if int64(len(raw)) <= maxBytes {
		return raw, detectedMedia, detectedExt, w, h, nil
	}
	if int64(w)*int64(h) > MaxImageDecodePixels {
		return nil, "", "", 0, 0, errors.New("image pixel count exceeds decode limit")
	}
	decoded, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, "", "", 0, 0, err
	}
	rgba := flattenOpaqueRGBA(decoded)
	if detectedMedia == "image/jpeg" {
		if orient := readJPEGExifOrientation(raw); orient > 1 && orient <= 8 {
			rgba = applyOrientationRGBA(rgba, orient)
		}
	}
	srcW, srcH := rgba.Bounds().Dx(), rgba.Bounds().Dy()
	lastW, lastH := 0, 0
	for _, tier := range ImageDowngradeTiers {
		tw, th := fitWithinTier(srcW, srcH, tier)
		if tw == lastW && th == lastH {
			continue
		}
		lastW, lastH = tw, th
		candidate := rgba
		if tw != srcW || th != srcH {
			candidate = boxDownscaleRGBA(rgba, tw, th)
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, candidate, &jpeg.Options{Quality: jpegDowngradeQuality}); err != nil {
			return nil, "", "", 0, 0, err
		}
		if int64(buf.Len()) <= maxBytes {
			return buf.Bytes(), "image/jpeg", ".jpg", tw, th, nil
		}
	}
	return nil, "", "", 0, 0, errors.New("image exceeds size limit after resolution downgrade")
}

func fitWithinTier(srcW, srcH int, tier ImageDowngradeTier) (int, int) {
	maxW, maxH := tier.Long, tier.Short
	if srcH > srcW {
		maxW, maxH = tier.Short, tier.Long
	}
	if srcW <= maxW && srcH <= maxH {
		return srcW, srcH
	}
	scale := min(float64(maxW)/float64(srcW), float64(maxH)/float64(srcH))
	tw := max(1, int(math.Round(float64(srcW)*scale)))
	th := max(1, int(math.Round(float64(srcH)*scale)))
	if tw > maxW {
		tw = maxW
	}
	if th > maxH {
		th = maxH
	}
	return tw, th
}

// flattenOpaqueRGBA renders src onto an opaque white RGBA canvas with origin
// (0, 0) so transparent PNG/GIF areas encode cleanly to JPEG.
func flattenOpaqueRGBA(src image.Image) *image.RGBA {
	bounds := src.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(dst, dst.Bounds(), image.White, image.Point{}, draw.Src)
	draw.Draw(dst, dst.Bounds(), src, bounds.Min, draw.Over)
	return dst
}

// boxDownscaleRGBA performs exact two-pass separable area-averaging downscale
// for sharp, anti-aliased text and chart legibility, using cache-friendly
// row-major traversal.
func boxDownscaleRGBA(src *image.RGBA, dstW, dstH int) *image.RGBA {
	srcW, srcH := src.Bounds().Dx(), src.Bounds().Dy()
	if srcW == dstW && srcH == dstH {
		return src
	}
	// Precompute horizontal span bounds and normalized weights once.
	type span struct {
		start, end int
		weights    []float32
	}
	xSpans := make([]span, dstW)
	scaleX := float64(srcW) / float64(dstW)
	for dx := 0; dx < dstW; dx++ {
		sx0 := float64(dx) * scaleX
		sx1 := min(float64(srcW), float64(dx+1)*scaleX)
		ix0 := int(math.Floor(sx0))
		ix1 := min(srcW, int(math.Ceil(sx1)))
		ws := make([]float32, ix1-ix0)
		var sum float64
		for ix := ix0; ix < ix1; ix++ {
			w := min(float64(ix+1), sx1) - max(float64(ix), sx0)
			if w > 0 {
				ws[ix-ix0] = float32(w)
				sum += w
			}
		}
		if sum > 0 {
			inv := float32(1.0 / sum)
			for i := range ws {
				ws[i] *= inv
			}
		}
		xSpans[dx] = span{start: ix0, end: ix1, weights: ws}
	}

	// Pass 1: horizontal area average (row-major for sequential memory access).
	tmp := make([]float32, dstW*srcH*3)
	for y := 0; y < srcH; y++ {
		srcRow := src.Pix[y*src.Stride : y*src.Stride+srcW*4]
		tmpRow := tmp[y*dstW*3 : (y+1)*dstW*3]
		for dx := 0; dx < dstW; dx++ {
			sp := xSpans[dx]
			var r, g, b float32
			for i, w := range sp.weights {
				off := (sp.start + i) * 4
				r += float32(srcRow[off]) * w
				g += float32(srcRow[off+1]) * w
				b += float32(srcRow[off+2]) * w
			}
			tOff := dx * 3
			tmpRow[tOff] = r
			tmpRow[tOff+1] = g
			tmpRow[tOff+2] = b
		}
	}

	// Pass 2: vertical area average (row-major accumulation).
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	rowAcc := make([]float32, dstW*3)
	scaleY := float64(srcH) / float64(dstH)
	for dy := 0; dy < dstH; dy++ {
		sy0 := float64(dy) * scaleY
		sy1 := min(float64(srcH), float64(dy+1)*scaleY)
		iy0 := int(math.Floor(sy0))
		iy1 := min(srcH, int(math.Ceil(sy1)))
		clear(rowAcc)
		var sum float64
		for iy := iy0; iy < iy1; iy++ {
			wy := min(float64(iy+1), sy1) - max(float64(iy), sy0)
			if wy <= 0 {
				continue
			}
			sum += wy
			w := float32(wy)
			tmpRow := tmp[iy*dstW*3 : (iy+1)*dstW*3]
			for i, v := range tmpRow {
				rowAcc[i] += v * w
			}
		}
		dstRow := dst.Pix[dy*dst.Stride : dy*dst.Stride+dstW*4]
		inv := float32(0)
		if sum > 0 {
			inv = float32(1.0 / sum)
		}
		for dx := 0; dx < dstW; dx++ {
			tOff := dx * 3
			off := dx * 4
			dstRow[off] = clampByte(float64(rowAcc[tOff] * inv))
			dstRow[off+1] = clampByte(float64(rowAcc[tOff+1] * inv))
			dstRow[off+2] = clampByte(float64(rowAcc[tOff+2] * inv))
			dstRow[off+3] = 255
		}
	}
	return dst
}

func clampByte(v float64) uint8 {
	n := int(math.Round(v))
	if n < 0 {
		return 0
	}
	if n > 255 {
		return 255
	}
	return uint8(n)
}

// readJPEGExifOrientation extracts the TIFF EXIF Orientation tag (1..8) from a
// JPEG APP1 segment, returning 1 if absent or malformed.
func readJPEGExifOrientation(raw []byte) int {
	if len(raw) < 4 || raw[0] != 0xff || raw[1] != 0xd8 {
		return 1
	}
	i := 2
	for i+4 <= len(raw) {
		if raw[i] != 0xff {
			return 1
		}
		for i < len(raw) && raw[i] == 0xff {
			i++
		}
		if i >= len(raw) {
			return 1
		}
		marker := raw[i]
		i++
		if marker == 0xd9 || marker == 0xda { // EOI or SOS
			return 1
		}
		if i+2 > len(raw) {
			return 1
		}
		segLen := int(binary.BigEndian.Uint16(raw[i : i+2]))
		if segLen < 2 || i+segLen > len(raw) {
			return 1
		}
		if marker == 0xe1 && segLen >= 16 {
			seg := raw[i+2 : i+segLen]
			if bytes.HasPrefix(seg, []byte("Exif\x00\x00")) {
				return parseTIFFOrientation(seg[6:])
			}
		}
		i += segLen
	}
	return 1
}

func parseTIFFOrientation(tiff []byte) int {
	if len(tiff) < 8 {
		return 1
	}
	var order binary.ByteOrder
	switch string(tiff[:2]) {
	case "II":
		order = binary.LittleEndian
	case "MM":
		order = binary.BigEndian
	default:
		return 1
	}
	if order.Uint16(tiff[2:4]) != 42 {
		return 1
	}
	ifdOff := int(order.Uint32(tiff[4:8]))
	if ifdOff < 8 || ifdOff+2 > len(tiff) {
		return 1
	}
	entries := int(order.Uint16(tiff[ifdOff : ifdOff+2]))
	for n := 0; n < entries; n++ {
		off := ifdOff + 2 + n*12
		if off+12 > len(tiff) {
			return 1
		}
		tag := order.Uint16(tiff[off : off+2])
		if tag == 0x0112 { // Orientation
			typ := order.Uint16(tiff[off+2 : off+4])
			cnt := order.Uint32(tiff[off+4 : off+8])
			if typ == 3 && cnt == 1 {
				v := int(order.Uint16(tiff[off+8 : off+10]))
				if v >= 1 && v <= 8 {
					return v
				}
			}
			return 1
		}
	}
	return 1
}

func applyOrientationRGBA(src *image.RGBA, orient int) *image.RGBA {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	dstW, dstH := w, h
	if orient >= 5 && orient <= 8 {
		dstW, dstH = h, w
	}
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var dx, dy int
			switch orient {
			case 2:
				dx, dy = w-1-x, y
			case 3:
				dx, dy = w-1-x, h-1-y
			case 4:
				dx, dy = x, h-1-y
			case 5:
				dx, dy = y, x
			case 6:
				dx, dy = h-1-y, x
			case 7:
				dx, dy = h-1-y, w-1-x
			case 8:
				dx, dy = y, w-1-x
			default:
				dx, dy = x, y
			}
			sOff := y*src.Stride + x*4
			dOff := dy*dst.Stride + dx*4
			copy(dst.Pix[dOff:dOff+4], src.Pix[sOff:sOff+4])
		}
	}
	return dst
}
