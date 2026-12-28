package browser

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"math/rand"
	"testing"
)

func testNoiseImage(w, h int, seed int64) *image.RGBA {
	rng := rand.New(rand.NewSource(seed))
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{
				R: uint8(rng.Intn(256)),
				G: uint8(rng.Intn(256)),
				B: uint8(rng.Intn(256)),
				A: 255,
			})
		}
	}
	return img
}

func TestFitJPEGKeepsSmallInput(t *testing.T) {
	in := []byte{1, 2, 3, 4}
	out, err := fitJPEG(in, 10)
	if err != nil {
		t.Fatalf("fitJPEG: %v", err)
	}
	if !bytes.Equal(out, in) {
		t.Errorf("fitJPEG modified input that already fits")
	}
}

func TestFitJPEGReducesNoisyImageUnderCap(t *testing.T) {
	img := testNoiseImage(ViewportWidth, ViewportHeight, 1)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	original := buf.Bytes()
	const capBytes = 30 * 1024
	if len(original) <= capBytes {
		t.Fatalf("test image unexpectedly small: %d bytes", len(original))
	}
	out, err := fitJPEG(original, capBytes)
	if err != nil {
		t.Fatalf("fitJPEG: %v", err)
	}
	if len(out) > capBytes {
		t.Fatalf("fitJPEG output = %d bytes, cap %d", len(out), capBytes)
	}
	decoded, err := jpeg.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatalf("output is not a valid JPEG: %v", err)
	}
	b := decoded.Bounds()
	if b.Dx() > ViewportWidth || b.Dy() > ViewportHeight || b.Dx() <= 0 || b.Dy() <= 0 {
		t.Fatalf("output dimensions = %dx%d", b.Dx(), b.Dy())
	}
}

func TestFitJPEGReturnsTooLargeWhenImpossible(t *testing.T) {
	img := testNoiseImage(64, 64, 2)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	_, err := fitJPEG(buf.Bytes(), 8)
	var be *Error
	if !errors.As(err, &be) || be.Code != CodeSnapshotTooLarge {
		t.Fatalf("fitJPEG error = %v, want %s", err, CodeSnapshotTooLarge)
	}
	if !errors.Is(err, ErrSnapshotTooLarge) {
		t.Fatalf("fitJPEG error = %v, want ErrSnapshotTooLarge", err)
	}
}

func TestFitJPEGRejectsInvalidJPEG(t *testing.T) {
	if _, err := fitJPEG([]byte("not a jpeg"), 1); err == nil {
		t.Fatal("fitJPEG accepted invalid JPEG data")
	}
}

func TestScaleNearestDimensions(t *testing.T) {
	img := testNoiseImage(100, 50, 3)
	scaled := scaleNearest(img, 50, 25)
	if got := scaled.Bounds().Size(); got.X != 50 || got.Y != 25 {
		t.Fatalf("scaled size = %v, want 50x25", got)
	}
	// Sampling the center of the scaled image should match the corresponding
	// source pixel under nearest-neighbor mapping.
	got := scaled.At(10, 10)
	want := img.At(21, 21)
	if got != want {
		t.Errorf("scaled pixel = %v, want %v", got, want)
	}
}

func TestFitJPEGPreservingSizeRetainsDimensions(t *testing.T) {
	img := testNoiseImage(160, 120, 4)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	original := buf.Bytes()
	out, err := fitJPEGPreservingSize(original, len(original)-1)
	if err != nil {
		t.Fatalf("fitJPEGPreservingSize: %v", err)
	}
	if len(out) >= len(original) {
		t.Errorf("output = %d bytes, want less than input %d", len(out), len(original))
	}
	config, err := jpeg.DecodeConfig(bytes.NewReader(out))
	if err != nil {
		t.Fatalf("output is not a valid JPEG: %v", err)
	}
	if config.Width != 160 || config.Height != 120 {
		t.Errorf("output dimensions = %dx%d, want 160x120", config.Width, config.Height)
	}

	small, err := fitJPEGPreservingSize(original, 8)
	var be *Error
	if !errors.As(err, &be) || be.Code != CodeSnapshotTooLarge {
		t.Fatalf("impossible cap error = %v, want %s", err, CodeSnapshotTooLarge)
	}
	if small != nil {
		t.Errorf("impossible cap returned %d bytes, want nil", len(small))
	}
}
