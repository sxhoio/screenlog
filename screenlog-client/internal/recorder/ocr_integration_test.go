package recorder

import (
	"context"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"screenlog-client/internal/capture"
	"screenlog-client/internal/codec"
	"screenlog-client/internal/config"
	"screenlog-client/internal/index"
	"screenlog-client/internal/ocr"
)

type mockOCREngine struct {
	delay time.Duration
	seq   atomic.Int64
}

func (m *mockOCREngine) Name() string { return "mock_ocr" }
func (m *mockOCREngine) Recognize(_ context.Context, _ image.Image, _ []string) (ocr.Result, error) {
	if m.delay > 0 {
		time.Sleep(m.delay)
	}
	n := m.seq.Add(1)
	text := "ScreenLog 测试页面 重复内容"
	if n == 3 {
		text = "ScreenLog 第三帧 唯一内容"
	}
	return ocr.Result{
		Engine:       "mock_ocr",
		FullText:     text,
		DetectedLang: "mul:han+latin",
		LatencyMS:    5,
	}, nil
}
func (m *mockOCREngine) Close() error { return nil }

type stubEncoder struct {
	path   string
	width  int
	height int
	frames int
}

func (s *stubEncoder) Open(outputPath string, width, height int) error {
	s.path = outputPath
	s.width = width
	s.height = height
	s.frames = 0
	return os.WriteFile(outputPath, []byte("fake-mp4"), 0o600)
}
func (s *stubEncoder) WriteFrame(_ context.Context, _ time.Time, _ image.Image) error {
	s.frames++
	return nil
}
func (s *stubEncoder) Close(_ context.Context) (codec.SegmentOutput, error) {
	return codec.SegmentOutput{
		Path:       s.path,
		Codec:      "hevc_hvc1",
		FrameCount: s.frames,
		Width:      s.width,
		Height:     s.height,
		ByteSize:   8,
		SHA256Hex:  "deadbeef",
	}, nil
}

func makeDistinctImage(seed byte) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for y := 0; y < 64; y++ {
		for x := 0; x < 64; x++ {
			v := byte(((x / 8) ^ (y / 8) ^ int(seed)) * 37)
			img.Set(x, y, color.RGBA{R: v, G: byte(int(v) + int(seed)*19), B: byte(x * 3), A: 255})
		}
	}
	return img
}

func TestRecorderAsyncOCRBeforeAndAfterFlush(t *testing.T) {
	for _, tc := range []struct {
		name  string
		delay time.Duration
	}{
		{"fast OCR before flush", 0},
		{"slow OCR draining after flush", 120 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := filepath.Join(t.TempDir(), "data")
			cfg := config.DefaultConfig()
			cfg.DataDir = dataDir
			cfg.CaptureFPS = 1
			cfg.SegmentSeconds = 60
			cfg.MaxDiskBytes = 100 * 1024 * 1024
			cfg.MinFreeDiskBytes = 0
			cfg.MinHammingDist = 0 // keep every synthetic frame

			base := time.Now().Truncate(time.Second)
			frames := make([]capture.CapturedFrame, 3)
			for i := range frames {
				frames[i] = capture.CapturedFrame{
					CapturedAt:  base.Add(time.Duration(i) * time.Second),
					DisplayID:   1,
					Image:       makeDistinctImage(byte(i + 1)),
					AppName:     "Code",
					AppBundleID: "com.microsoft.VSCode",
					WindowTitle: "ocr.go",
				}
			}
			eng := &fakeEngine{frames: frames}
			mockOCR := &mockOCREngine{delay: tc.delay}

			var rec *Recorder
			q := ocr.NewQueue(ocr.QueueOptions{
				Engine:    mockOCR,
				Workers:   1,
				QueueSize: 8,
				OnResult: func(ctx context.Context, c ocr.CompletedJob) {
					rec.ApplyOCRResult(ctx, c)
				},
			})

			var err error
			rec, err = New(Options{
				Config:         cfg,
				Engine:         eng,
				EncoderFactory: func() (codec.SegmentEncoder, error) { return &stubEncoder{}, nil },
				OCRQueue:       q,
				PruneInterval:  time.Minute,
			})
			if err != nil {
				t.Fatalf("New recorder failed: %v", err)
			}

			if err := rec.Run(context.Background()); err != nil {
				t.Fatalf("Recorder.Run failed: %v", err)
			}

			db, err := index.Open(context.Background(), cfg.DBPath())
			if err != nil {
				t.Fatalf("index.Open failed: %v", err)
			}
			defer db.Close()

			st, err := index.GetStats(context.Background(), db)
			if err != nil {
				t.Fatalf("GetStats failed: %v", err)
			}
			if st.FrameCount != 3 || st.PendingOCRCount != 0 {
				t.Fatalf("expected 3 completed OCR frames, got stats=%+v", st)
			}
			if st.UniqueOCRTexts != 2 || st.MergedDupFrames != 1 {
				t.Fatalf("expected 2 unique OCR texts & 1 merged duplicate, got stats=%+v", st)
			}

			hits, err := index.SearchFrames(context.Background(), db, index.SearchOptions{Query: "唯一内容", Limit: 5})
			if err != nil || len(hits) != 1 || !strings.Contains(hits[0].OCRText, "第三帧") {
				t.Fatalf("SearchFrames(唯一内容) failed: hits=%+v err=%v", hits, err)
			}
			dupHits, err := index.SearchFrames(context.Background(), db, index.SearchOptions{Query: "重复内容", Limit: 5})
			if err != nil || len(dupHits) != 1 || dupHits[0].RepeatCount != 2 {
				t.Fatalf("expected 1 merged hit with repeat_count=2, got hits=%+v err=%v", dupHits, err)
			}
		})
	}
}
