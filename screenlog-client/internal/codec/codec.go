package codec

import (
	"context"
	"image"
	"time"
)

// SegmentOutput describes the encoded video file written by an Encoder.
type SegmentOutput struct {
	Path       string
	Codec      string // "hevc_hvc1" | "av1"
	FrameCount int
	Width      int
	Height     int
	ByteSize   int64
	SHA256Hex  string
}

// SegmentEncoder encodes a sequence of deduplicated frames into a standalone
// playable MP4 segment (faststart / fragmented MP4 for crash resilience).
type SegmentEncoder interface {
	Open(outputPath string, width, height int) error
	WriteFrame(ctx context.Context, ts time.Time, img image.Image) error
	Close(ctx context.Context) (SegmentOutput, error)
}
