package codec

import (
	"context"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func makePatternFrame(w, h, step int) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			r := uint8((x + step*23) % 256)
			g := uint8((y + step*41) % 256)
			b := uint8(((x ^ y) + step*17) % 256)
			img.SetRGBA(x, y, color.RGBA{R: r, G: g, B: b, A: 255})
		}
	}
	return img
}

func TestInspectMP4InvalidAndEmpty(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty.mp4")
	_ = os.WriteFile(empty, nil, 0o600)
	insp, err := InspectMP4(empty)
	if err != nil {
		t.Fatal(err)
	}
	if insp.Recoverable() {
		t.Fatal("empty file must not be recoverable")
	}

	garbage := filepath.Join(dir, "bad.mp4")
	_ = os.WriteFile(garbage, []byte("not-an-mp4-file"), 0o600)
	insp, err = InspectMP4(garbage)
	if err != nil {
		t.Fatal(err)
	}
	if insp.Recoverable() {
		t.Fatal("garbage file must not be recoverable")
	}
}

func TestDarwinVideoToolboxAndFFmpegEncoders(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()

	// 1. Default encoder (native VideoToolbox helper on macOS).
	enc, err := NewSegmentEncoder(Options{
		Codec:           "auto",
		Quality:         65,
		GOP:             30,
		FPS:             1.0,
		FragmentSeconds: 2,
	})
	if err != nil {
		t.Skipf("no video encoder available (screenlog-darwin-helper/ffmpeg): %v", err)
	}
	outPath := filepath.Join(dir, "seg_vt.mp4")
	if err := enc.Open(outPath, 640, 360); err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	base := time.Now()
	for i := 0; i < 6; i++ {
		if err := enc.WriteFrame(ctx, base.Add(time.Duration(i)*time.Second), makePatternFrame(640, 360, i)); err != nil {
			t.Fatalf("WriteFrame %d failed: %v", i, err)
		}
	}
	res, err := enc.Close(ctx)
	if err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if res.FrameCount != 6 || res.ByteSize <= 0 || res.SHA256Hex == "" {
		t.Fatalf("unexpected VT output: %+v", res)
	}
	insp, err := InspectMP4(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if !insp.Recoverable() {
		t.Fatalf("VT MP4 failed inspection: %+v", insp)
	}
	t.Logf("VT encoded %s: codec=%s frames=%d bytes=%d moof=%d mdat=%d", outPath, res.Codec, res.FrameCount, res.ByteSize, insp.MoofCount, insp.MdatCount)

	// 2. FFmpeg AV1 fallback encoder (auto-skips broken /opt/homebrew/bin/ffmpeg).
	av1Enc, err := NewFFmpegEncoder(Options{
		Codec:           "svtav1",
		Quality:         60,
		GOP:             30,
		FPS:             1.0,
		FragmentSeconds: 2,
	})
	if err != nil {
		t.Skipf("libsvtav1 unavailable: %v", err)
	}
	av1Path := filepath.Join(dir, "seg_av1.mp4")
	if err := av1Enc.Open(av1Path, 640, 360); err != nil {
		t.Fatalf("av1 Open failed: %v", err)
	}
	for i := 0; i < 4; i++ {
		if err := av1Enc.WriteFrame(ctx, base.Add(time.Duration(i)*time.Second), makePatternFrame(640, 360, i+10)); err != nil {
			t.Fatalf("av1 WriteFrame %d failed: %v", i, err)
		}
	}
	av1Res, err := av1Enc.Close(ctx)
	if err != nil {
		t.Fatalf("av1 Close failed: %v", err)
	}
	av1Insp, err := InspectMP4(av1Path)
	if err != nil {
		t.Fatal(err)
	}
	if !av1Insp.Recoverable() || av1Res.Codec != "av1" {
		t.Fatalf("AV1 MP4 failed inspection: res=%+v insp=%+v", av1Res, av1Insp)
	}
	t.Logf("AV1 encoded %s: codec=%s frames=%d bytes=%d moof=%d mdat=%d", av1Path, av1Res.Codec, av1Res.FrameCount, av1Res.ByteSize, av1Insp.MoofCount, av1Insp.MdatCount)
}
