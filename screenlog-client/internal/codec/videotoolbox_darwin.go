//go:build darwin

package codec

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"os/exec"
	"strconv"
	"time"

	"screenlog-client/internal/capture"
)

type darwinVTEncoder struct {
	opts       Options
	helperPath string
	outputPath string
	width      int
	height     int
	frameCount int

	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout bytes.Buffer
	stderr bytes.Buffer
}

func newDarwinVideoToolboxEncoder(opts Options) (SegmentEncoder, error) {
	helper, err := capture.FindDarwinHelper(opts.HelperPath)
	if err != nil {
		return nil, err
	}
	return &darwinVTEncoder{opts: opts.Normalized(), helperPath: helper}, nil
}

func (e *darwinVTEncoder) Open(outputPath string, width, height int) error {
	e.outputPath = outputPath
	e.width = EvenDim(width)
	e.height = EvenDim(height)
	e.frameCount = 0
	e.stdout.Reset()
	e.stderr.Reset()

	cmd := exec.Command(e.helperPath,
		"--encode",
		"--out", outputPath,
		"--width", strconv.Itoa(e.width),
		"--height", strconv.Itoa(e.height),
		"--fps", strconv.FormatFloat(e.opts.FPS, 'f', 2, 64),
		"--quality", strconv.Itoa(e.opts.Quality),
		"--gop", strconv.Itoa(e.opts.GOP),
		"--frag-sec", strconv.Itoa(e.opts.FragmentSeconds),
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	cmd.Stdout = &e.stdout
	cmd.Stderr = &e.stderr
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return fmt.Errorf("start darwin vt encoder: %w", err)
	}
	e.cmd = cmd
	e.stdin = stdin
	return nil
}

func (e *darwinVTEncoder) WriteFrame(ctx context.Context, ts time.Time, img image.Image) error {
	if e.stdin == nil {
		return errors.New("encoder not open")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var hdr [8]byte
	binary.LittleEndian.PutUint64(hdr[:], uint64(ts.UnixMilli()))
	if _, err := e.stdin.Write(hdr[:]); err != nil {
		return fmt.Errorf("write frame header: %w", err)
	}
	pix := imageToRGBA(img, e.width, e.height)
	if _, err := e.stdin.Write(pix); err != nil {
		return fmt.Errorf("write frame pixels: %w", err)
	}
	e.frameCount++
	return nil
}

func (e *darwinVTEncoder) Close(_ context.Context) (SegmentOutput, error) {
	if e.cmd == nil {
		return SegmentOutput{}, errors.New("encoder not open")
	}
	var sentinel [8]byte
	binary.LittleEndian.PutUint64(sentinel[:], ^uint64(0)) // -1
	_, _ = e.stdin.Write(sentinel[:])
	_ = e.stdin.Close()
	e.stdin = nil

	waitErr := e.cmd.Wait()
	e.cmd = nil

	var resp struct {
		OK         bool   `json:"ok"`
		Path       string `json:"path"`
		Codec      string `json:"codec"`
		FrameCount int    `json:"frame_count"`
		Width      int    `json:"width"`
		Height     int    `json:"height"`
		Bytes      int64  `json:"bytes"`
		Error      string `json:"error"`
	}
	_ = json.Unmarshal(bytes.TrimSpace(e.stdout.Bytes()), &resp)
	if waitErr != nil || !resp.OK {
		msg := resp.Error
		if msg == "" {
			msg = e.stderr.String()
		}
		if msg == "" && waitErr != nil {
			msg = waitErr.Error()
		}
		return SegmentOutput{}, fmt.Errorf("darwin vt encode failed: %s", msg)
	}

	size, sha, err := FileSizeAndSHA256(e.outputPath)
	if err != nil {
		return SegmentOutput{}, err
	}
	return SegmentOutput{
		Path:       e.outputPath,
		Codec:      "hevc_hvc1",
		FrameCount: resp.FrameCount,
		Width:      resp.Width,
		Height:     resp.Height,
		ByteSize:   size,
		SHA256Hex:  sha,
	}, nil
}
