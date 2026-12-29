package capture

import (
	"image"
	"image/color"
	"testing"
)

func solidImage(c color.RGBA) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for y := 0; y < 64; y++ {
		for x := 0; x < 64; x++ {
			img.Set(x, y, c)
		}
	}
	return img
}

func gradientImage(flip bool) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for y := 0; y < 64; y++ {
		for x := 0; x < 64; x++ {
			v := uint8(x * 4)
			if flip {
				v = 255 - v
			}
			img.Set(x, y, color.RGBA{R: v, G: v, B: v, A: 255})
		}
	}
	return img
}

func TestDHashDeduplication(t *testing.T) {
	a := DHash64(solidImage(color.RGBA{R: 10, G: 10, B: 10, A: 255}))
	b := DHash64(solidImage(color.RGBA{R: 10, G: 10, B: 10, A: 255}))
	if !ShouldSkip(a, true, b, 4) {
		t.Fatalf("expected identical solid frames to be skipped")
	}

	g1 := DHash64(gradientImage(false))
	g2 := DHash64(gradientImage(true))
	if dist := HammingDistance(g1, g2); dist < 32 {
		t.Fatalf("expected reversed gradients to differ strongly, got dist=%d", dist)
	}
	if ShouldSkip(g1, true, g2, 4) {
		t.Fatalf("expected reversed gradients not to be skipped")
	}
}

func TestDHashDetectsSparseTextChanges(t *testing.T) {
	// Two 1920x1080 light screens with sparse dark horizontal strokes in different cells.
	// Point-sampling 72 pixels misses thin text and hashes both to 0.
	mk := func(topBar bool) image.Image {
		img := image.NewRGBA(image.Rect(0, 0, 1920, 1080))
		for y := 0; y < 1080; y++ {
			for x := 0; x < 1920; x++ {
				img.SetRGBA(x, y, color.RGBA{R: 250, G: 250, B: 250, A: 255})
			}
		}
		startY := 200
		if !topBar {
			startY = 650
		}
		for y := startY; y < startY+36; y++ {
			for x := 100; x < 1000; x++ {
				if (x/6)%2 == 0 {
					img.SetRGBA(x, y, color.RGBA{R: 20, G: 20, B: 25, A: 255})
				}
			}
		}
		return img
	}
	h1 := DHash64(mk(true))
	h2 := DHash64(mk(false))
	if dist := HammingDistance(h1, h2); dist <= 4 {
		t.Fatalf("expected sparse text layout change to exceed threshold 4, got dist=%d (h1=%#x h2=%#x)", dist, h1, h2)
	}
}
