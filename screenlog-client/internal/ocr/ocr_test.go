package ocr

import (
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"screenlog-client/internal/config"
	"screenlog-client/internal/contracts"
)

type fakeEngine struct {
	name      string
	fn        func(ctx context.Context, img image.Image, langs []string) (Result, error)
	closed    atomic.Bool
	callCount atomic.Int64
}

func (f *fakeEngine) Name() string { return f.name }
func (f *fakeEngine) Recognize(ctx context.Context, img image.Image, langs []string) (Result, error) {
	f.callCount.Add(1)
	return f.fn(ctx, img, langs)
}
func (f *fakeEngine) Close() error {
	f.closed.Store(true)
	return nil
}

func solidImg(w, h int) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.RGBA{R: 255, G: 255, B: 255, A: 255})
	return img
}

func TestQueueAsyncRetryAndDrain(t *testing.T) {
	var attempts atomic.Int64
	eng := &fakeEngine{
		name: "fake_ocr",
		fn: func(_ context.Context, _ image.Image, langs []string) (Result, error) {
			n := attempts.Add(1)
			if n == 1 {
				return Result{}, errors.New("transient error")
			}
			return Result{
				Engine:       "fake_ocr",
				FullText:     "ScreenLog 测试文本",
				DetectedLang: "mul:han+latin",
				LatencyMS:    12,
			}, nil
		},
	}

	var mu sync.Mutex
	var got []CompletedJob
	q := NewQueue(QueueOptions{
		Engine:       eng,
		Workers:      1,
		QueueSize:    4,
		Languages:    []string{"zh-Hans", "en-US"},
		MaxRetries:   2,
		RetryBackoff: 10 * time.Millisecond,
		OnResult: func(_ context.Context, c CompletedJob) {
			mu.Lock()
			got = append(got, c)
			mu.Unlock()
		},
	})

	if !q.Submit(Job{FrameID: "f1", SegmentID: "s1", Image: solidImg(16, 16)}) {
		t.Fatal("expected submit f1 to succeed")
	}
	if !q.Submit(Job{FrameID: "f2", SegmentID: "s1", Image: solidImg(16, 16)}) {
		t.Fatal("expected submit f2 to succeed")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := q.Close(ctx); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if !eng.closed.Load() {
		t.Fatal("expected underlying engine to be closed")
	}
	st := q.Stats()
	if st.Processed != 2 || st.Failed != 0 || st.Dropped != 0 {
		t.Fatalf("unexpected stats: %+v", st)
	}
	if attempts.Load() != 3 {
		t.Fatalf("expected 3 attempts (1 transient failure + 2 successes), got %d", attempts.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 || got[0].Result.FullText != "ScreenLog 测试文本" {
		t.Fatalf("unexpected results: %+v", got)
	}
	// Closing twice must be idempotent.
	if err := q.Close(ctx); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
}

func TestQueueNonBlockingDropWhenFull(t *testing.T) {
	gate := make(chan struct{})
	started := make(chan struct{})
	eng := &fakeEngine{
		name: "slow_ocr",
		fn: func(_ context.Context, _ image.Image, _ []string) (Result, error) {
			select {
			case <-started:
			default:
				close(started)
			}
			<-gate
			return Result{Engine: "slow_ocr", FullText: "ok"}, nil
		},
	}

	var dropped atomic.Int64
	q := NewQueue(QueueOptions{
		Engine:    eng,
		Workers:   1,
		QueueSize: 1,
		OnDrop:    func(_ Job) { dropped.Add(1) },
	})

	_ = q.Submit(Job{FrameID: "f1", Image: solidImg(8, 8)})
	<-started
	if !q.Submit(Job{FrameID: "f2", Image: solidImg(8, 8)}) {
		t.Fatal("expected queue slot f2 to be accepted")
	}
	if q.Submit(Job{FrameID: "f3", Image: solidImg(8, 8)}) {
		t.Fatal("expected f3 to be dropped non-blockingly when queue is full")
	}
	if dropped.Load() != 1 || q.Stats().Dropped != 1 {
		t.Fatalf("expected dropped=1, got callback=%d stats=%d", dropped.Load(), q.Stats().Dropped)
	}

	close(gate)
	_ = q.Close(context.Background())
}

type handlerTransport struct {
	handler http.Handler
}

func (ht handlerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	ht.handler.ServeHTTP(rec, req)
	return rec.Result(), nil
}

func TestCloudRelayEngineSyncAndPollingAndAuth(t *testing.T) {
	const token = "test-secret-token"
	var pollCount atomic.Int64

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/ocr/jobs":
			var req contracts.OCRJobRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if req.RetentionHours != 0 {
				http.Error(w, "expected retention_hours=0", http.StatusBadRequest)
				return
			}
			if req.FrameID == "sync-frame" {
				_ = json.NewEncoder(w).Encode(contracts.OCRJobResponse{
					JobID:     "job-sync",
					FrameID:   req.FrameID,
					Status:    "done",
					Engine:    "ppocrv5_onnx",
					FullText:  "你好 ScreenLog",
					LatencyMS: 42,
				})
				return
			}
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(contracts.OCRJobResponse{
				JobID:   "job-async",
				FrameID: req.FrameID,
				Status:  "queued",
				Engine:  "ppocrv5_onnx",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/ocr/jobs/job-async":
			n := pollCount.Add(1)
			if n < 2 {
				_ = json.NewEncoder(w).Encode(contracts.OCRJobResponse{
					JobID:  "job-async",
					Status: "queued",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(contracts.OCRJobResponse{
				JobID:     "job-async",
				FrameID:   "async-frame",
				Status:    "done",
				Engine:    "ppocrv5_onnx",
				FullText:  "多語種テスト 한국어 français",
				LatencyMS: 88,
			})
		default:
			http.NotFound(w, r)
		}
	})
	client := &http.Client{Transport: handlerTransport{handler: handler}}

	eng, err := NewCloudRelayEngine(CloudRelayConfig{
		ServerURL:    "http://relay.local",
		Token:        token,
		DeviceID:     "dev-test",
		HTTPClient:   client,
		PollInterval: 10 * time.Millisecond,
		MaxPollTime:  2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewCloudRelayEngine failed: %v", err)
	}

	res, err := eng.RecognizeFrame(context.Background(), "sync-frame", time.Now(), "Code", "main.go", solidImg(16, 16), []string{"zh-Hans", "en-US"})
	if err != nil {
		t.Fatalf("sync RecognizeFrame failed: %v", err)
	}
	if res.FullText != "你好 ScreenLog" || res.Engine != "ppocrv5_onnx" || res.LatencyMS != 42 {
		t.Fatalf("unexpected sync result: %+v", res)
	}

	res2, err := eng.RecognizeFrame(context.Background(), "async-frame", time.Now(), "Safari", "docs", solidImg(16, 16), nil)
	if err != nil {
		t.Fatalf("async RecognizeFrame failed: %v", err)
	}
	if res2.FullText != "多語種テスト 한국어 français" || pollCount.Load() != 2 {
		t.Fatalf("unexpected async result: %+v polls=%d", res2, pollCount.Load())
	}

	badEng, err := NewCloudRelayEngine(CloudRelayConfig{ServerURL: "http://relay.local", Token: "wrong", HTTPClient: client})
	if err != nil {
		t.Fatalf("NewCloudRelayEngine(wrong) failed: %v", err)
	}
	if _, err := badEng.Recognize(context.Background(), solidImg(8, 8), nil); err == nil || !strings.Contains(err.Error(), "auth failed") {
		t.Fatalf("expected auth failed error, got %v", err)
	}
}

func TestNewEngineUnsupportedModes(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.OCRMode = config.OCRLocalONNX
	if _, err := NewEngine(cfg); err == nil {
		t.Fatal("expected local_onnx to return explicit error when runtime/model absent")
	}
	cfg.OCRMode = config.OCRCloudRelay
	cfg.ServerURL = ""
	if _, err := NewEngine(cfg); err == nil {
		t.Fatal("expected cloud_relay without server_url to error")
	}
}
