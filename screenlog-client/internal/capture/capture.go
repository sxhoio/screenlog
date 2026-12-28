package capture

import (
	"context"
	"image"
	"math/bits"
	"time"

	"screenlog-client/internal/contracts"
)

// CapturedFrame holds raw pre-compression pixels plus window context.
// OCR must run against this uncompressed frame before video encoding.
type CapturedFrame struct {
	CapturedAt  time.Time
	DisplayID   int
	Image       image.Image
	AppName     string
	AppBundleID string
	WindowTitle string
}

// Engine captures frames and emits pause/resume signals from the OS.
type Engine interface {
	Start(ctx context.Context) (<-chan CapturedFrame, <-chan contracts.PauseReason, error)
	Stop() error
}

// DHash64 computes a 64-bit difference hash (9x8 grayscale grid) for fast
// static-frame deduplication.
func DHash64(img image.Image) uint64 {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return 0
	}
	var gray [8][9]uint32
	for y := 0; y < 8; y++ {
		sy := b.Min.Y + (y*h)/8 + h/16
		if sy >= b.Max.Y {
			sy = b.Max.Y - 1
		}
		for x := 0; x < 9; x++ {
			sx := b.Min.X + (x*w)/9 + w/18
			if sx >= b.Max.X {
				sx = b.Max.X - 1
			}
			r, g, bl, _ := img.At(sx, sy).RGBA()
			gray[y][x] = (299*r + 587*g + 114*bl) / 1000
		}
	}
	var hash uint64
	var bit uint
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			if gray[y][x] > gray[y][x+1] {
				hash |= 1 << bit
			}
			bit++
		}
	}
	return hash
}

// HammingDistance returns the number of differing bits between two dHashes.
func HammingDistance(a, b uint64) int {
	return bits.OnesCount64(a ^ b)
}

// ShouldSkip reports whether a frame is visually static relative to the
// previous retained frame.
func ShouldSkip(prevHash uint64, hasPrev bool, nextHash uint64, maxHamming int) bool {
	if !hasPrev {
		return false
	}
	return HammingDistance(prevHash, nextHash) <= maxHamming
}
