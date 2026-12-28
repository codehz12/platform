package browser

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
)

// MaxPayloadBytes is the browser.v1 screenshot payload cap (60 KiB), leaving
// headroom below the 64 KiB protocol MaxPayload.
const MaxPayloadBytes = 60 * 1024

// CaptureQuality is the initial CDP JPEG quality required by the contract.
const CaptureQuality = 55

// screenshotQualities are tried, in order, when reducing a screenshot. fitJPEG
// falls back to downscaling after these; fitJPEGPreservingSize never downscales.
var screenshotQualities = []int{55, 40, 25, 15, 8, 4, 2}

// fitJPEG returns data unchanged when it already fits. Otherwise it decodes
// the JPEG, re-encodes at progressively lower quality, and then downscales the
// image step by step until the encoded result is at most maxBytes.
func fitJPEG(data []byte, maxBytes int) ([]byte, error) {
	if maxBytes <= 0 {
		return nil, ErrSnapshotTooLarge
	}
	if len(data) <= maxBytes {
		return data, nil
	}
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("browser: decode screenshot: %w", err)
	}
	return encodeUnderCap(img, maxBytes)
}

// fitJPEGPreservingSize re-encodes data at lower JPEG qualities until it fits
// maxBytes, without changing the image dimensions. Snapshots use this instead
// of fitJPEG so the JPEG's natural dimensions always match the viewport
// metadata reported to clients.
func fitJPEGPreservingSize(data []byte, maxBytes int) ([]byte, error) {
	if maxBytes <= 0 {
		return nil, ErrSnapshotTooLarge
	}
	if len(data) <= maxBytes {
		return data, nil
	}
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("browser: decode screenshot: %w", err)
	}
	for _, quality := range screenshotQualities {
		out, err := encodeJPEG(img, quality)
		if err != nil {
			return nil, err
		}
		if len(out) <= maxBytes {
			return out, nil
		}
	}
	return nil, ErrSnapshotTooLarge
}

// encodeUnderCap encodes img with decreasing quality, then at decreasing
// dimensions, until the result fits maxBytes. It returns ErrSnapshotTooLarge
// when even the smallest attempted encoding is too large.
func encodeUnderCap(img image.Image, maxBytes int) ([]byte, error) {
	if maxBytes <= 0 {
		return nil, ErrSnapshotTooLarge
	}
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return nil, ErrSnapshotTooLarge
	}
	for _, quality := range screenshotQualities {
		out, err := encodeJPEG(img, quality)
		if err != nil {
			return nil, err
		}
		if len(out) <= maxBytes {
			return out, nil
		}
	}
	const maxScaleSteps = 12
	const minDimension = 16
	for step := 0; step < maxScaleSteps; step++ {
		w = w * 4 / 5
		h = h * 4 / 5
		if w < minDimension || h < minDimension {
			break
		}
		scaled := scaleNearest(img, w, h)
		for _, quality := range screenshotQualities {
			out, err := encodeJPEG(scaled, quality)
			if err != nil {
				return nil, err
			}
			if len(out) <= maxBytes {
				return out, nil
			}
		}
	}
	return nil, ErrSnapshotTooLarge
}

func encodeJPEG(img image.Image, quality int) ([]byte, error) {
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, fmt.Errorf("browser: encode screenshot: %w", err)
	}
	return buf.Bytes(), nil
}

// scaleNearest downscales src to dw x dh using nearest-neighbor sampling. It
// is intentionally simple and uses only the standard library.
func scaleNearest(src image.Image, dw, dh int) *image.RGBA {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	if sw <= 0 || sh <= 0 || dw <= 0 || dh <= 0 {
		return dst
	}
	for y := 0; y < dh; y++ {
		sy := b.Min.Y + int((float64(y)+0.5)*float64(sh)/float64(dh))
		if sy >= b.Max.Y {
			sy = b.Max.Y - 1
		}
		for x := 0; x < dw; x++ {
			sx := b.Min.X + int((float64(x)+0.5)*float64(sw)/float64(dw))
			if sx >= b.Max.X {
				sx = b.Max.X - 1
			}
			r, g, bl, a := src.At(sx, sy).RGBA()
			dst.SetRGBA(x, y, color.RGBA{R: uint8(r >> 8), G: uint8(g >> 8), B: uint8(bl >> 8), A: uint8(a >> 8)})
		}
	}
	return dst
}
