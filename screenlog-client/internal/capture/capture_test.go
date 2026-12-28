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
