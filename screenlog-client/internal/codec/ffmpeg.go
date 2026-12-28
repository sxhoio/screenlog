package codec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// FFmpegEncoder encodes raw RGBA frames into a fragmented MP4 segment via a
// working ffmpeg binary (skipping broken installations whose dynamic libs fail
// to load).
type FFmpegEncoder struct {
	opts       Options
	ffmpegBin  string
	videoCodec string
	codecTag   string
	outputPath string
	width      int
	height     int
	frameCount int

	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stderr bytes.Buffer
}

// FindWorkingFFmpeg probes candidate ffmpeg binaries and returns the first one
// that executes cleanly along with its advertised encoder list.
func FindWorkingFFmpeg(override string) (bin string, encoders string, err error) {
	candidates := []string{}
	if override != "" {
		candidates = append(candidates, override)
	}
	if p, err := exec.LookPath("ffmpeg"); err == nil {
		candidates = append(candidates, p)
	}
	candidates = append(candidates,
		"/opt/homebrew/opt/ffmpeg-full/bin/ffmpeg",
		"/opt/homebrew/bin/ffmpeg",
		"/usr/local/bin/ffmpeg",
	)
	seen := make(map[string]bool)
	for _, c := range candidates {
		if c == "" || seen[c] {
			continue
		}
		seen[c] = true
		out, err := exec.Command(c, "-hide_banner", "-encoders").Output()
		if err != nil {
			continue
		}
		return c, string(out), nil
	}
	return "", "", errors.New("no working ffmpeg binary found")
}

// NewFFmpegEncoder creates a SegmentEncoder backed by ffmpeg.
func NewFFmpegEncoder(opts Options) (*FFmpegEncoder, error) {
	opts = opts.Normalized()
	bin, encList, err := FindWorkingFFmpeg(opts.FFmpegPath)
	if err != nil {
		return nil, err
	}
	vc, tag := selectFFmpegCodec(opts.Codec, encList)
	if vc == "" {
		return nil, fmt.Errorf("requested codec %q unavailable in ffmpeg %s", opts.Codec, bin)
	}
	return &FFmpegEncoder{
		opts:       opts,
		ffmpegBin:  bin,
		videoCodec: vc,
		codecTag:   tag,
	}, nil
}

func selectFFmpegCodec(pref, encList string) (ffmpegCodec, manifestCodec string) {
	has := func(name string) bool {
		return strings.Contains(encList, " "+name+" ") || strings.Contains(encList, "\n "+name)
	}
	switch pref {
	case "hevc_vt":
		if has("hevc_videotoolbox") {
			return "hevc_videotoolbox", "hevc_hvc1"
		}
	case "svtav1":
		if has("libsvtav1") {
			return "libsvtav1", "av1"
		}
	case "x265":
		if has("libx265") {
			return "libx265", "hevc_hvc1"
		}
	case "auto":
		if has("hevc_videotoolbox") {
			return "hevc_videotoolbox", "hevc_hvc1"
		}
		if has("libsvtav1") {
			return "libsvtav1", "av1"
		}
		if has("libx265") {
			return "libx265", "hevc_hvc1"
		}
	}
	return "", ""
}

func (e *FFmpegEncoder) Open(outputPath string, width, height int) error {
	e.outputPath = outputPath
	e.width = EvenDim(width)
	e.height = EvenDim(height)
	e.frameCount = 0
	e.stderr.Reset()

	fpsStr := strconv.FormatFloat(e.opts.FPS, 'f', 2, 64)
	fragUS := strconv.Itoa(e.opts.FragmentSeconds * 1_000_000)

	args := []string{
		"-hide_banner", "-loglevel", "error", "-y",
		"-f", "rawvideo",
		"-pix_fmt", "rgba",
		"-s", fmt.Sprintf("%dx%d", e.width, e.height),
		"-r", fpsStr,
		"-i", "pipe:0",
		"-an",
	}

	switch e.videoCodec {
	case "hevc_videotoolbox":
		args = append(args,
			"-c:v", "hevc_videotoolbox",
			"-tag:v", "hvc1",
			"-pix_fmt", "yuv420p",
			"-q:v", strconv.Itoa(e.opts.Quality),
			"-g", strconv.Itoa(e.opts.GOP),
			"-allow_sw", "1",
		)
	case "libsvtav1":
		// Map quality (10..100) inversely to CRF (55..25). Default 65 -> CRF 40.
		crf := 40
		if e.opts.Quality > 0 {
			crf = 60 - (e.opts.Quality * 30 / 100)
			if crf < 22 {
				crf = 22
			}
			if crf > 55 {
				crf = 55
			}
		}
		args = append(args,
			"-c:v", "libsvtav1",
			"-pix_fmt", "yuv420p",
			"-preset", "8",
			"-crf", strconv.Itoa(crf),
			"-g", strconv.Itoa(e.opts.GOP),
		)
	case "libx265":
		crf := 30
		args = append(args,
			"-c:v", "libx265",
			"-tag:v", "hvc1",
			"-pix_fmt", "yuv420p",
			"-preset", "fast",
			"-crf", strconv.Itoa(crf),
			"-g", strconv.Itoa(e.opts.GOP),
		)
	}

	// Fragmented MP4 for crash resilience: playable up to last flushed fragment.
	args = append(args,
		"-movflags", "+frag_keyframe+empty_moov+default_base_moof",
		"-frag_duration", fragUS,
		"-f", "mp4",
		outputPath,
	)

	cmd := exec.Command(e.ffmpegBin, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = &e.stderr
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return fmt.Errorf("start ffmpeg: %w", err)
	}
	e.cmd = cmd
	e.stdin = stdin
	return nil
}

func (e *FFmpegEncoder) WriteFrame(ctx context.Context, _ time.Time, img image.Image) error {
	if e.stdin == nil {
		return errors.New("encoder not open")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	pix := imageToRGBA(img, e.width, e.height)
	if _, err := e.stdin.Write(pix); err != nil {
		return fmt.Errorf("write ffmpeg frame: %w", err)
	}
	e.frameCount++
	return nil
}

func (e *FFmpegEncoder) Close(_ context.Context) (SegmentOutput, error) {
	if e.cmd == nil {
		return SegmentOutput{}, errors.New("encoder not open")
	}
	_ = e.stdin.Close()
	e.stdin = nil
	err := e.cmd.Wait()
	e.cmd = nil
	if err != nil {
		return SegmentOutput{}, fmt.Errorf("ffmpeg close failed: %w: %s", err, strings.TrimSpace(e.stderr.String()))
	}
	if e.frameCount == 0 {
		return SegmentOutput{}, errors.New("no frames encoded")
	}
	size, sha, err := FileSizeAndSHA256(e.outputPath)
	if err != nil {
		return SegmentOutput{}, err
	}
	return SegmentOutput{
		Path:       e.outputPath,
		Codec:      e.codecTag,
		FrameCount: e.frameCount,
		Width:      e.width,
		Height:     e.height,
		ByteSize:   size,
		SHA256Hex:  sha,
	}, nil
}
