package capture

import "image"

// Deduplicator tracks consecutive retained frame dHashes to skip static or
// near-identical frames before OCR and video encoding.
type Deduplicator struct {
	MaxHamming int
	hasPrev    bool
	prevHash   uint64
	Retained   int64
	Skipped    int64
}

// NewDeduplicator creates a Deduplicator with the given maximum Hamming distance.
func NewDeduplicator(maxHamming int) *Deduplicator {
	if maxHamming < 0 {
		maxHamming = 0
	}
	return &Deduplicator{MaxHamming: maxHamming}
}

// Check computes the frame's dHash and reports whether the frame should be
// retained (keep=true) or skipped as static/near-duplicate (keep=false).
func (d *Deduplicator) Check(img image.Image) (hash uint64, keep bool, dist int) {
	hash = DHash64(img)
	if !d.hasPrev {
		d.hasPrev = true
		d.prevHash = hash
		d.Retained++
		return hash, true, 64
	}
	dist = HammingDistance(d.prevHash, hash)
	if dist <= d.MaxHamming {
		d.Skipped++
		return hash, false, dist
	}
	d.prevHash = hash
	d.Retained++
	return hash, true, dist
}

// Reset clears the previous hash so the next frame is always retained (e.g.,
// after resuming from pause or opening a new segment).
func (d *Deduplicator) Reset() {
	d.hasPrev = false
	d.prevHash = 0
}
