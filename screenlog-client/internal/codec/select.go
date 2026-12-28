package codec

import (
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/draw"
	"io"
	"os"
	"runtime"
)

// Options configures a SegmentEncoder.
type Options struct {
	Codec           string  // "auto" | "hevc_vt" | "svtav1" | "x265"
	Quality         int     // 10..100 for VideoToolbox, or mapped to CRF for software encoders
	GOP             int     // keyframe interval in frames
	FPS             float64 // presentation frame rate (default 1.0)
	FragmentSeconds int     // fragmented MP4 flush interval for crash safety (default 10)
	FFmpegPath      string  // optional override path to ffmpeg
	HelperPath      string  // optional override path to screenlog-darwin-helper
}

// Normalized fills safe defaults on Options.
func (o Options) Normalized() Options {
	if o.Codec == "" {
		o.Codec = "auto"
	}
	if o.Quality <= 0 || o.Quality > 100 {
		o.Quality = 65
	}
	if o.GOP <= 0 {
		o.GOP = 60
	}
	if o.FPS <= 0 {
		o.FPS = 1.0
	}
	if o.FragmentSeconds <= 0 {
		o.FragmentSeconds = 10
	}
	return o
}

// NewSegmentEncoder selects the best available SegmentEncoder for the platform
// and configured codec preference.
func NewSegmentEncoder(opts Options) (SegmentEncoder, error) {
	opts = opts.Normalized()
	if runtime.GOOS == "darwin" && (opts.Codec == "auto" || opts.Codec == "hevc_vt") {
		if enc, err := newDarwinVideoToolboxEncoder(opts); err == nil {
			return enc, nil
		}
	}
	return NewFFmpegEncoder(opts)
}

// EvenDim rounds a dimension down to the nearest even integer >= 2 (required
// by 4:2:0 H.265 / AV1 encoders).
func EvenDim(n int) int {
	if n < 2 {
		return 2
	}
	if n%2 != 0 {
		return n - 1
	}
	return n
}

// imageToRGBA returns tightly packed width*height*4 RGBA pixels, cropping/padding
// into the requested target dimensions if needed.
func imageToRGBA(img image.Image, width, height int) []byte {
	dstRect := image.Rect(0, 0, width, height)
	if rgba, ok := img.(*image.RGBA); ok && rgba.Bounds().Eq(dstRect) && rgba.Stride == width*4 {
		return rgba.Pix
	}
	dst := image.NewRGBA(dstRect)
	draw.Draw(dst, dstRect, img, img.Bounds().Min, draw.Src)
	return dst.Pix
}

// FileSizeAndSHA256 returns the file size and lowercase hex SHA-256 digest.
func FileSizeAndSHA256(path string) (int64, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return 0, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}
