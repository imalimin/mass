package run

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"math/rand/v2"
	"testing"
)

func makePNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeGIF(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewPaletted(image.Rect(0, 0, w, h), color.Palette{color.Black, color.White})
	var buf bytes.Buffer
	if err := gif.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeWebPVP8(w, h int) []byte {
	buf := make([]byte, 30)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], 22)
	copy(buf[8:12], "WEBP")
	copy(buf[12:16], "VP8 ")
	binary.LittleEndian.PutUint32(buf[16:20], 10)
	buf[23], buf[24], buf[25] = 0x9d, 0x01, 0x2a
	binary.LittleEndian.PutUint16(buf[26:28], uint16(w))
	binary.LittleEndian.PutUint16(buf[28:30], uint16(h))
	return buf
}

func makeWebPVP8L(w, h int) []byte {
	buf := make([]byte, 25)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], 17)
	copy(buf[8:12], "WEBP")
	copy(buf[12:16], "VP8L")
	binary.LittleEndian.PutUint32(buf[16:20], 5)
	buf[20] = 0x2f
	bits := uint32(w-1) | (uint32(h-1) << 14)
	binary.LittleEndian.PutUint32(buf[21:25], bits)
	return buf
}

func makeWebPVP8X(w, h int) []byte {
	buf := make([]byte, 30)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], 22)
	copy(buf[8:12], "WEBP")
	copy(buf[12:16], "VP8X")
	binary.LittleEndian.PutUint32(buf[16:20], 10)
	wm1 := uint32(w - 1)
	hm1 := uint32(h - 1)
	buf[24], buf[25], buf[26] = byte(wm1), byte(wm1>>8), byte(wm1>>16)
	buf[27], buf[28], buf[29] = byte(hm1), byte(hm1>>8), byte(hm1>>16)
	return buf
}

func TestInspectImageFormatsAndDimensions(t *testing.T) {
	cases := []struct {
		name      string
		raw       []byte
		wantMedia string
		wantExt   string
		wantW     int
		wantH     int
	}{
		{"png", makePNG(t, 320, 180), "image/png", ".png", 320, 180},
		{"jpeg", makeJPEG(t, 640, 480), "image/jpeg", ".jpg", 640, 480},
		{"gif", makeGIF(t, 128, 64), "image/gif", ".gif", 128, 64},
		{"webp_vp8", makeWebPVP8(1280, 720), "image/webp", ".webp", 1280, 720},
		{"webp_vp8l", makeWebPVP8L(800, 600), "image/webp", ".webp", 800, 600},
		{"webp_vp8x", makeWebPVP8X(1920, 1080), "image/webp", ".webp", 1920, 1080},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			media, ext, w, h, err := InspectImage(tc.raw)
			if err != nil {
				t.Fatalf("InspectImage failed: %v", err)
			}
			if media != tc.wantMedia || ext != tc.wantExt || w != tc.wantW || h != tc.wantH {
				t.Fatalf("got (%s, %s, %dx%d), want (%s, %s, %dx%d)", media, ext, w, h, tc.wantMedia, tc.wantExt, tc.wantW, tc.wantH)
			}
		})
	}
}

func TestInspectImageRejectsInvalidInputs(t *testing.T) {
	if _, _, _, _, err := InspectImage(nil); err == nil {
		t.Fatal("expected empty image to fail")
	}
	if _, _, _, _, err := InspectImage([]byte("<svg xmlns='http://www.w3.org/2000/svg'/>")); err == nil {
		t.Fatal("expected svg to fail")
	}
	if _, _, _, _, err := InspectImage(make([]byte, MaxImageBytes+1)); err == nil {
		t.Fatal("expected oversize image to fail")
	}
	if _, _, _, _, err := InspectImage([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0}); err == nil {
		t.Fatal("expected corrupt png to fail")
	}
}

func TestValidRelativeImagePath(t *testing.T) {
	valid := []string{
		"images/550e8400-e29b-41d4-a716-446655440000.png",
		"images/abc_123.jpg",
		"images/sample.webp",
		"images/anim.gif",
	}
	for _, p := range valid {
		if !ValidRelativeImagePath(p) {
			t.Fatalf("expected valid path: %q", p)
		}
	}
	invalid := []string{
		"",
		"../images/a.png",
		"/images/a.png",
		"images/../a.png",
		"images/nested/a.png",
		"workspace/a.png",
		"images/a.svg",
		"images/.png",
		"images/a b.png",
	}
	for _, p := range invalid {
		if ValidRelativeImagePath(p) {
			t.Fatalf("expected invalid path to be rejected: %q", p)
		}
	}
}

func makeNoisyJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	rng := rand.New(rand.NewPCG(42, 99))
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(img.Pix); i += 4 {
		v := rng.Uint32()
		img.Pix[i] = byte(v)
		img.Pix[i+1] = byte(v >> 8)
		img.Pix[i+2] = byte(v >> 16)
		img.Pix[i+3] = 255
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 98}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestFitWithinTierOrientation(t *testing.T) {
	// Landscape 5000x2812 fits 4K -> 3840x2160.
	if w, h := fitWithinTier(5000, 2812, ImageDowngradeTiers[0]); w != 3840 || h != 2160 {
		t.Fatalf("landscape 4k fit = %dx%d, want 3840x2160", w, h)
	}
	// Portrait 3024x4032 fits 4K as 2160x2880 (aligned to portrait).
	if w, h := fitWithinTier(3024, 4032, ImageDowngradeTiers[0]); w != 2160 || h != 2880 {
		t.Fatalf("portrait 4k fit = %dx%d, want 2160x2880", w, h)
	}
	// Smaller image is never upscaled.
	if w, h := fitWithinTier(800, 600, ImageDowngradeTiers[3]); w != 800 || h != 600 {
		t.Fatalf("small image upscaled to %dx%d", w, h)
	}
}

func TestPrepareImageDowngradeLadder4KTo720PAndFailure(t *testing.T) {
	// 4000x2250 high-entropy JPEG: Measure exact JPEG size at each tier so we can
	// verify the exact 4K -> 2K -> 1080p -> 720p -> error progression deterministically.
	raw := makeNoisyJPEG(t, 4000, 2250)
	if int64(len(raw)) > MaxImageUploadBytes {
		t.Fatalf("fixture %d exceeds MaxImageUploadBytes %d", len(raw), MaxImageUploadBytes)
	}
	decoded, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	rgba := flattenOpaqueRGBA(decoded)
	tierSizes := make([]int64, len(ImageDowngradeTiers))
	tierDims := make([][2]int, len(ImageDowngradeTiers))
	for i, tier := range ImageDowngradeTiers {
		tw, th := fitWithinTier(4000, 2250, tier)
		tierDims[i] = [2]int{tw, th}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, boxDownscaleRGBA(rgba, tw, th), &jpeg.Options{Quality: jpegDowngradeQuality}); err != nil {
			t.Fatal(err)
		}
		tierSizes[i] = int64(buf.Len())
		if i > 0 && tierSizes[i] >= tierSizes[i-1] {
			t.Fatalf("expected strictly shrinking JPEG size: tier %s=%d >= prev=%d", tier.Name, tierSizes[i], tierSizes[i-1])
		}
	}

	// Verify each tier stops at the FIRST resolution that satisfies the limit.
	for i, tier := range ImageDowngradeTiers {
		out, media, ext, w, h, err := prepareImageWithLimit(raw, "image/jpeg", tierSizes[i])
		if err != nil {
			t.Fatalf("tier %s (limit=%d) unexpectedly failed: %v", tier.Name, tierSizes[i], err)
		}
		if media != "image/jpeg" || ext != ".jpg" {
			t.Fatalf("tier %s got (%s, %s), want (image/jpeg, .jpg)", tier.Name, media, ext)
		}
		if w != tierDims[i][0] || h != tierDims[i][1] {
			t.Fatalf("tier %s got dims %dx%d, want %dx%d", tier.Name, w, h, tierDims[i][0], tierDims[i][1])
		}
		if int64(len(out)) > tierSizes[i] {
			t.Fatalf("tier %s output %d exceeds limit %d", tier.Name, len(out), tierSizes[i])
		}
		if _, _, cw, ch, err := InspectImageWithLimit(out, tierSizes[i]); err != nil || cw != w || ch != h {
			t.Fatalf("tier %s produced invalid JPEG (%dx%d): %v", tier.Name, cw, ch, err)
		}
	}

	// Exhausting all tiers (limit below 720p JPEG size) must return an error.
	if _, _, _, _, _, err := prepareImageWithLimit(raw, "image/jpeg", tierSizes[len(tierSizes)-1]-1); err == nil {
		t.Fatal("expected error when even 720p JPEG exceeds limit")
	}
}

func TestPrepareImageFlattensTransparencyOntoWhite(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 100, 100)) // fully transparent (0,0,0,0)
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.NoCompression}
	if err := enc.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	out, media, _, _, _, err := prepareImageWithLimit(raw, "image/png", int64(len(raw))-1)
	if err != nil || media != "image/jpeg" {
		t.Fatalf("transparent png downgrade failed: media=%s err=%v", media, err)
	}
	dec, _, err := image.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	r, g, b, _ := dec.At(50, 50).RGBA()
	if r>>8 < 250 || g>>8 < 250 || b>>8 < 250 {
		t.Fatalf("expected white background for transparent PNG, got rgb(%d,%d,%d)", r>>8, g>>8, b>>8)
	}
}

func TestPrepareImageRejectsPixelsAboveDecodeLimit(t *testing.T) {
	if MaxImageDecodePixels != 16_000_000 {
		t.Fatalf("MaxImageDecodePixels = %d, want 16000000", MaxImageDecodePixels)
	}
	// Construct a tiny valid PNG header claiming 4500x4000 (18M pixels > 16M limit)
	// by encoding a solid 4500x4000 Gray image (compresses to ~25 KB).
	img := image.NewGray(image.Rect(0, 0, 4500, 4000))
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	if _, _, _, _, _, err := prepareImageWithLimit(raw, "image/png", int64(len(raw))-1); err == nil {
		t.Fatal("expected 18M-pixel image exceeding limit to be rejected before decode")
	}
}

func injectJPEGExifOrientation(t *testing.T, jpegBytes []byte, orient uint16) []byte {
	t.Helper()
	if len(jpegBytes) < 2 || jpegBytes[0] != 0xff || jpegBytes[1] != 0xd8 {
		t.Fatal("not a JPEG")
	}
	// Minimal little-endian TIFF with 1 IFD entry (Orientation tag 0x0112).
	tiff := make([]byte, 26)
	copy(tiff[0:2], "II")
	binary.LittleEndian.PutUint16(tiff[2:4], 42)
	binary.LittleEndian.PutUint32(tiff[4:8], 8)
	binary.LittleEndian.PutUint16(tiff[8:10], 1)
	binary.LittleEndian.PutUint16(tiff[10:12], 0x0112)
	binary.LittleEndian.PutUint16(tiff[12:14], 3)
	binary.LittleEndian.PutUint32(tiff[14:18], 1)
	binary.LittleEndian.PutUint16(tiff[18:20], orient)

	payload := append([]byte("Exif\x00\x00"), tiff...)
	seg := make([]byte, 4+len(payload))
	seg[0], seg[1] = 0xff, 0xe1
	binary.BigEndian.PutUint16(seg[2:4], uint16(len(payload)+2))
	copy(seg[4:], payload)

	out := make([]byte, 0, len(jpegBytes)+len(seg))
	out = append(out, jpegBytes[:2]...)
	out = append(out, seg...)
	out = append(out, jpegBytes[2:]...)
	return out
}

func TestPrepareImagePostDownscaleEXIFOrientation(t *testing.T) {
	// Source 4000x2000 (landscape) with bright red top-left quadrant and EXIF Orientation=6 (90° CW -> portrait 2000x4000 -> 4K 1920x3840).
	src := image.NewRGBA(image.Rect(0, 0, 4000, 2000))
	for y := 0; y < 2000; y++ {
		for x := 0; x < 4000; x++ {
			off := y*src.Stride + x*4
			if x < 1000 && y < 1000 {
				src.Pix[off], src.Pix[off+1], src.Pix[off+2], src.Pix[off+3] = 250, 10, 10, 255
			} else {
				src.Pix[off], src.Pix[off+1], src.Pix[off+2], src.Pix[off+3] = 10, 10, 240, 255
			}
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, src, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	raw := injectJPEGExifOrientation(t, buf.Bytes(), 6)

	out, media, ext, w, h, err := prepareImageWithLimit(raw, "image/jpeg", int64(len(raw))-1)
	if err != nil {
		t.Fatalf("prepareImageWithLimit with EXIF failed: %v", err)
	}
	if media != "image/jpeg" || ext != ".jpg" {
		t.Fatalf("unexpected format: %s %s", media, ext)
	}
	// After 90° CW rotation, 4000x2000 becomes portrait 2000x4000; fitted to 4K portrait (2160x3840) => 1920x3840.
	if w != 1920 || h != 3840 {
		t.Fatalf("oriented 4k dims = %dx%d, want 1920x3840", w, h)
	}
	dec, _, err := image.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	// Top-left red quadrant moves to top-right after 90° CW rotation.
	r, g, b, _ := dec.At(w-100, 100).RGBA()
	if r>>8 < 200 || g>>8 > 60 || b>>8 > 60 {
		t.Fatalf("expected rotated top-right pixel to be red, got rgb(%d,%d,%d)", r>>8, g>>8, b>>8)
	}
	r2, _, b2, _ := dec.At(100, 100).RGBA()
	if b2>>8 < 180 || r2>>8 > 60 {
		t.Fatalf("expected rotated top-left pixel to be blue, got rgb(%d,_,%d)", r2>>8, b2>>8)
	}
}

func TestBoxDownscaleImageMatchesFlattenedNRGBA(t *testing.T) {
	src := image.NewNRGBA(image.Rect(0, 0, 120, 80))
	for y := 0; y < 80; y++ {
		for x := 0; x < 120; x++ {
			src.SetNRGBA(x, y, color.NRGBA{
				R: uint8((x * 7) % 256),
				G: uint8((y * 11) % 256),
				B: 100,
				A: uint8(((x + y) * 3) % 256),
			})
		}
	}
	direct := boxDownscaleImage(src, 45, 30)
	ref := boxDownscaleRGBA(flattenOpaqueRGBA(src), 45, 30)
	for i := range direct.Pix {
		diff := int(direct.Pix[i]) - int(ref.Pix[i])
		if diff < -1 || diff > 1 {
			t.Fatalf("pixel byte %d mismatch: direct=%d ref=%d", i, direct.Pix[i], ref.Pix[i])
		}
	}
}
