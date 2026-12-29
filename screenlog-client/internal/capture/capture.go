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
// static-frame deduplication. Each grid cell uses area-averaged multi-tap
// sampling so thin UI text and sparse changes are not missed by point sampling.
func DHash64(img image.Image) uint64 {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return 0
	}
	const cols = 9
	const rows = 8
	const tapsX = 8
	const tapsY = 8
	var gray [rows][cols]uint32
	for y := 0; y < rows; y++ {
		y0 := b.Min.Y + (y*h)/rows
		y1 := b.Min.Y + ((y+1)*h)/rows
		if y1 <= y0 {
			y1 = y0 + 1
		}
		ch := y1 - y0
		for x := 0; x < cols; x++ {
			x0 := b.Min.X + (x*w)/cols
			x1 := b.Min.X + ((x+1)*w)/cols
			if x1 <= x0 {
				x1 = x0 + 1
			}
			cw := x1 - x0
			var sum uint64
			var count uint64
			for ty := 0; ty < tapsY; ty++ {
				sy := y0 + ((2*ty+1)*ch)/(2*tapsY)
				if sy >= b.Max.Y {
					sy = b.Max.Y - 1
				}
				for tx := 0; tx < tapsX; tx++ {
					sx := x0 + ((2*tx+1)*cw)/(2*tapsX)
					if sx >= b.Max.X {
						sx = b.Max.X - 1
					}
					r, g, bl, _ := img.At(sx, sy).RGBA()
					sum += uint64((299*r + 587*g + 114*bl) / 1000)
					count++
				}
			}
			gray[y][x] = uint32(sum / count)
		}
	}
	var hash uint64
	var bit uint
	for y := 0; y < rows; y++ {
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
