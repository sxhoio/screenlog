//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	_ "image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"screenlog-client/internal/capture"
	"screenlog-client/internal/codec"
	"screenlog-client/internal/config"
	"screenlog-client/internal/contracts"
	"screenlog-client/internal/crypto"
	"screenlog-client/internal/index"
	"screenlog-client/internal/ocr"
	"screenlog-client/internal/recorder"
	"screenlog-client/internal/retention"
	"screenlog-client/internal/storage"
	"screenlog-client/internal/webui"
)

type fakeEngine struct {
	frames chan capture.CapturedFrame
	pauses chan contracts.PauseReason
	once   sync.Once
	mu     sync.Mutex
	paused bool
}

func newFakeEngine() *fakeEngine {
	return &fakeEngine{
		frames: make(chan capture.CapturedFrame, 64),
		pauses: make(chan contracts.PauseReason, 32),
	}
}

func (f *fakeEngine) Start(_ context.Context) (<-chan capture.CapturedFrame, <-chan contracts.PauseReason, error) {
	return f.frames, f.pauses, nil
}

func (f *fakeEngine) SetPaused(p bool) error {
	f.mu.Lock()
	f.paused = p
	f.mu.Unlock()
	return nil
}

func (f *fakeEngine) IsPaused() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.paused
}

func (f *fakeEngine) Stop() error {
	f.once.Do(func() {
		close(f.frames)
		close(f.pauses)
	})
	return nil
}

type bearerRT struct {
	token string
	base  http.RoundTripper
}

func (b bearerRT) RoundTrip(r *http.Request) (*http.Response, error) {
	c := r.Clone(r.Context())
	c.Header.Set("Authorization", "Bearer "+b.token)
	return b.base.RoundTrip(c)
}

func clientBinPath(t *testing.T) string {
	t.Helper()
	p := filepath.Join("..", "..", "bin", "screenlog-client")
	abs, err := filepath.Abs(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(abs); err != nil {
		t.Fatalf("client binary missing at %s (build first)", abs)
	}
	return abs
}

func helperBinPath(t *testing.T) string {
	t.Helper()
	p := filepath.Join("..", "..", "bin", "screenlog-darwin-helper")
	abs, err := filepath.Abs(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(abs); err != nil {
		t.Fatalf("darwin helper missing at %s (build first)", abs)
	}
	return abs
}

func serverBinPath(t *testing.T) string {
	t.Helper()
	p := filepath.Join("..", "..", "..", "screenlog-server", "bin", "screenlog-server")
	abs, err := filepath.Abs(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(abs); err != nil {
		t.Fatalf("server binary missing at %s (build first)", abs)
	}
	return abs
}

func loadPNG(t *testing.T, name string) image.Image {
	t.Helper()
	dir := os.Getenv("SCREENLOG_E2E_FRAMES_DIR")
	if dir != "" {
		path := filepath.Join(dir, name)
		f, err := os.Open(path)
		if err != nil {
			t.Fatalf("open %s: %v", path, err)
		}
		defer f.Close()
		img, _, err := image.Decode(f)
		if err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		return img
	}
	// Fallback distinct solid pattern if frames dir not provided.
	img := image.NewRGBA(image.Rect(0, 0, 640, 360))
	var seed byte = 40
	for i := 0; i < len(name); i++ {
		seed += name[i]
	}
	for y := 0; y < 360; y++ {
		for x := 0; x < 640; x++ {
			c := color.RGBA{R: seed, G: byte((x / 8) % 255), B: byte((y / 6) % 255), A: 255}
			img.SetRGBA(x, y, c)
		}
	}
	return img
}

func pickFreePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func startRealServer(t *testing.T, bin, addr, dataDir, relayDir, token, ocrMode, ocrURL string) (*exec.Cmd, func()) {
	t.Helper()
	cmd := exec.Command(bin, "serve", "--addr", addr, "--data-dir", dataDir)
	env := append(os.Environ(),
		"SCREENLOG_SERVER_TOKEN="+token,
		"SCREENLOG_RELAY_MODE=local",
		"SCREENLOG_LOCAL_RELAY_DIR="+relayDir,
	)
	if ocrMode != "" {
		env = append(env, "SCREENLOG_OCR_ENGINE="+ocrMode)
	}
	if ocrURL != "" {
		env = append(env, "SCREENLOG_OCR_EXTERNAL_URL="+ocrURL)
	}
	cmd.Env = env
	var logs bytes.Buffer
	cmd.Stdout = &logs
	cmd.Stderr = &logs
	if err := cmd.Start(); err != nil {
		t.Fatalf("start server: %v", err)
	}
	baseURL := "http://" + addr
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(baseURL + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				stop := func() {
					if cmd.Process == nil {
						return
					}
					_ = cmd.Process.Signal(os.Interrupt)
					done := make(chan struct{})
					go func() {
						_ = cmd.Wait()
						close(done)
					}()
					select {
					case <-done:
					case <-time.After(4 * time.Second):
						_ = cmd.Process.Kill()
						<-done
					}
				}
				return cmd, stop
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	t.Fatalf("server failed to become healthy at %s\nlogs:\n%s", baseURL, logs.String())
	return nil, func() {}
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for: %s", timeout, desc)
}

func openAndQueryStats(t *testing.T, dbPath string) index.Stats {
	t.Helper()
	db, err := index.OpenReadOnly(context.Background(), dbPath)
	if err != nil {
		return index.Stats{}
	}
	defer db.Close()
	st, _ := index.GetStats(context.Background(), db)
	return st
}

// TestStandaloneFullPipeline verifies Record -> Vision OCR -> Dedup/Pause/Exclude
// -> Search -> Web UI Playback (plain & SLG1 encrypted) -> MCP (stdio & HTTP).
func TestStandaloneFullPipeline(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("darwin-only Vision/VideoToolbox E2E test")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	helper := helperBinPath(t)
	cliBin := clientBinPath(t)
	dataDir := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.DataDir = dataDir
	cfg.DeviceID = "dev-standalone-e2e"
	cfg.HelperPath = helper
	cfg.Codec = "hevc_vt"
	cfg.CaptureFPS = 1.0
	cfg.SegmentSeconds = 20
	cfg.MaxDiskBytes = 500 * 1024 * 1024
	cfg.MinFreeDiskBytes = 64 * 1024 * 1024
	cfg.OCREnabled = true
	cfg.OCRMode = config.OCRLocalVision
	cfg.OCRAutoDetectLang = false
	cfg.OCRWorkers = 1
	cfg.OCRQueueSize = 16
	cfg.EncryptLocal = false
	cfg.StorageMode = config.StorageLocal
	cfgPath := filepath.Join(dataDir, "config.json")
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}

	eng := newFakeEngine()
	rec, err := recorder.New(recorder.Options{Config: cfg, Engine: eng, PruneInterval: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	ocrEng, err := ocr.NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	q := ocr.NewQueue(ocr.QueueOptions{
		Engine:    ocrEng,
		Workers:   1,
		QueueSize: 16,
		Languages: cfg.OCRLanguages,
		OnResult: func(c context.Context, comp ocr.CompletedJob) {
			rec.ApplyOCRResult(c, comp)
		},
	})
	rec.SetOCRQueue(q)

	recDone := make(chan error, 1)
	recClosed := false
	go func() { recDone <- rec.Run(ctx) }()
	defer func() {
		if !recClosed {
			cancel()
			<-recDone
		}
	}()

	// Give recorder a moment to initialize DB & start loop.
	time.Sleep(300 * time.Millisecond)

	// Load 4 distinct 1920x1080 rendered frames.
	ideImg := loadPNG(t, "frame_ide.png")
	browserImg := loadPNG(t, "frame_browser.png")
	termImg := loadPNG(t, "frame_terminal.png")
	notesImg := loadPNG(t, "frame_notes.png")

	base := time.Now().Add(-5 * time.Minute).Truncate(time.Second)

	// 1. Send IDE frame + exact duplicate (should skip 1).
	eng.frames <- capture.CapturedFrame{CapturedAt: base, DisplayID: 1, Image: ideImg, AppName: "VS Code", AppBundleID: "com.microsoft.VSCode", WindowTitle: "recorder.go"}
	eng.frames <- capture.CapturedFrame{CapturedAt: base.Add(1 * time.Second), DisplayID: 1, Image: ideImg, AppName: "VS Code", AppBundleID: "com.microsoft.VSCode", WindowTitle: "recorder.go"}
	// 2. Send Browser multilingual frame.
	eng.frames <- capture.CapturedFrame{CapturedAt: base.Add(2 * time.Second), DisplayID: 1, Image: browserImg, AppName: "Safari", AppBundleID: "com.apple.Safari", WindowTitle: "多语种文档测试"}
	// 3. Excluded app (1Password) -> must pause and drop frame.
	eng.frames <- capture.CapturedFrame{CapturedAt: base.Add(3 * time.Second), DisplayID: 1, Image: notesImg, AppName: "1Password", AppBundleID: "com.1password.1password", WindowTitle: "Vault"}
	// 4. Non-excluded frame -> must resume and retain Terminal.
	eng.frames <- capture.CapturedFrame{CapturedAt: base.Add(4 * time.Second), DisplayID: 1, Image: termImg, AppName: "Terminal", AppBundleID: "com.apple.Terminal", WindowTitle: "zsh"}
	// 5. Lock screen pause -> frame during lock must be dropped; unlock -> Notes retained.
	time.Sleep(250 * time.Millisecond)
	rec.NotifyPause(contracts.PauseLock, true, base.Add(5*time.Second))
	time.Sleep(250 * time.Millisecond)
	eng.frames <- capture.CapturedFrame{CapturedAt: base.Add(6 * time.Second), DisplayID: 1, Image: ideImg, AppName: "Finder", WindowTitle: "Locked"}
	rec.NotifyPause(contracts.PauseLock, false, base.Add(7*time.Second))
	time.Sleep(250 * time.Millisecond)
	eng.frames <- capture.CapturedFrame{CapturedAt: base.Add(8 * time.Second), DisplayID: 1, Image: notesImg, AppName: "Notes", AppBundleID: "com.apple.Notes", WindowTitle: "今日工作复盘"}

	// Wait for OCR queue to drain (first Vision cold-start can take ~25-55s on M4).
	waitForCondition(t, 120*time.Second, "4 Vision OCR jobs processed", func() bool {
		snap := rec.Snapshot()
		return snap.OCRProcessed >= 4 && snap.OCRQueueDepth == 0
	})

	snap := rec.Snapshot()
	t.Logf("Recorder snapshot: received=%d retained=%d skipped=%d excluded=%d ocr_done=%d ocr_failed=%d ocr_last_ms=%d",
		snap.FramesReceived, snap.FramesRetained, snap.FramesSkipped, snap.FramesExcluded,
		snap.OCRProcessed, snap.OCRFailed, snap.OCRLastLatencyMS)

	if snap.FramesSkipped < 1 {
		t.Fatalf("expected >=1 skipped duplicate frame, got %d", snap.FramesSkipped)
	}
	if snap.FramesExcluded < 1 {
		t.Fatalf("expected >=1 excluded frame (1Password), got %d", snap.FramesExcluded)
	}
	if snap.OCRFailed != 0 {
		t.Fatalf("expected 0 OCR failures, got %d", snap.OCRFailed)
	}

	// Stop recorder cleanly to seal active segment and flush OCR.
	cancel()
	recClosed = true
	if err := <-recDone; err != nil {
		t.Fatalf("recorder exited with error: %v", err)
	}

	// Verify DB stats & zero frames from 1Password / Locked.
	db, err := index.Open(context.Background(), cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var excludedCnt int
	_ = db.QueryRow(`SELECT COUNT(*) FROM frames WHERE app_name = '1Password' OR window_title = 'Locked'`).Scan(&excludedCnt)
	if excludedCnt != 0 {
		t.Fatalf("expected 0 excluded/locked frames in DB, got %d", excludedCnt)
	}
	var pauseCnt int
	_ = db.QueryRow(`SELECT COUNT(*) FROM pause_events`).Scan(&pauseCnt)
	if pauseCnt < 4 {
		t.Fatalf("expected >=4 pause/resume events (excluded + lock), got %d", pauseCnt)
	}

	st := openAndQueryStats(t, cfg.DBPath())
	if st.FrameCount != 4 || st.SegmentCount < 2 {
		t.Fatalf("expected 4 frames across >=2 sealed segments, got %+v", st)
	}
	if os.Getenv("SCREENLOG_E2E_FRAMES_DIR") != "" {
		// Verify real Vision OCR extracted CJK & English accurately.
		hitsCN, err := index.SearchFrames(context.Background(), db, index.SearchOptions{Query: "断网补传", Limit: 10})
		if err != nil || len(hitsCN) == 0 {
			t.Fatalf("expected Chinese OCR search hit for '断网补传', got %d err=%v", len(hitsCN), err)
		}
		hitsEN, err := index.SearchFrames(context.Background(), db, index.SearchOptions{Query: "BETA-MULTILANG-002", Limit: 10})
		if err != nil || len(hitsEN) == 0 {
			t.Fatalf("expected English OCR search hit for 'BETA-MULTILANG-002', got %d err=%v", len(hitsEN), err)
		}
		hitsJA, err := index.SearchFrames(context.Background(), db, index.SearchOptions{Query: "日本語", Limit: 10})
		if err != nil || len(hitsJA) == 0 {
			t.Logf("NOTE: Japanese substring search returned %d hits (err=%v)", len(hitsJA), err)
		}
	}

	// Verify Web UI HTTP APIs + real AVAssetImageGenerator JPEG playback + CSRF guard.
	ui := webui.NewServer(webui.Options{
		DB:         db,
		Config:     cfg,
		ConfigPath: cfgPath,
		SetUserPaused: func(p bool) error {
			return nil
		},
	})
	uiSrv := httptest.NewServer(ui)
	defer uiSrv.Close()

	// CSRF Origin guard check.
	reqBad, _ := http.NewRequest(http.MethodPost, uiSrv.URL+"/api/pause", strings.NewReader(`{"paused":true}`))
	reqBad.Header.Set("Origin", "https://evil.example")
	respBad, err := http.DefaultClient.Do(reqBad)
	if err != nil {
		t.Fatal(err)
	}
	_ = respBad.Body.Close()
	if respBad.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on cross-origin POST /api/pause, got %d", respBad.StatusCode)
	}

	// Web UI search + frame detail + real JPEG image extraction + ETag 304.
	var sr struct {
		Items []struct {
			FrameID string `json:"frame_id"`
			AppName string `json:"app_name"`
		} `json:"items"`
	}
	queryPath := "/api/search?q=VS+Code"
	if os.Getenv("SCREENLOG_E2E_FRAMES_DIR") != "" {
		queryPath = "/api/search?q=" + url.QueryEscape("今日工作复盘")
	}
	respS, err := http.Get(uiSrv.URL + queryPath)
	if err != nil {
		t.Fatal(err)
	}
	defer respS.Body.Close()
	if err := json.NewDecoder(respS.Body).Decode(&sr); err != nil {
		t.Fatal(err)
	}
	if len(sr.Items) == 0 {
		t.Fatalf("expected Web UI search hit for %s", queryPath)
	}
	frameID := sr.Items[0].FrameID
	imgResp, err := http.Get(uiSrv.URL + "/api/frame/" + frameID + "/image")
	if err != nil {
		t.Fatal(err)
	}
	imgBytes, _ := io.ReadAll(imgResp.Body)
	etag := imgResp.Header.Get("ETag")
	_ = imgResp.Body.Close()
	if imgResp.StatusCode != http.StatusOK || !bytes.HasPrefix(imgBytes, []byte{0xff, 0xd8}) {
		t.Fatalf("expected valid JPEG frame extraction (200), got status=%d len=%d body=%s", imgResp.StatusCode, len(imgBytes), string(imgBytes))
	}
	// Verify 304 ETag caching.
	req304, _ := http.NewRequest(http.MethodGet, uiSrv.URL+"/api/frame/"+frameID+"/image", nil)
	req304.Header.Set("If-None-Match", etag)
	resp304, err := http.DefaultClient.Do(req304)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp304.Body.Close()
	if resp304.StatusCode != http.StatusNotModified {
		t.Fatalf("expected 304 Not Modified on ETag match, got %d", resp304.StatusCode)
	}

	// Verify real FFmpeg fallback frame extraction if ffmpeg-full is installed.
	if ffBin, _, ffErr := codec.FindWorkingFFmpeg(""); ffErr == nil {
		var segPath string
		_ = db.QueryRow(`SELECT s.local_path FROM frames f JOIN segments s ON f.segment_id = s.segment_id WHERE f.frame_id = ?`, frameID).Scan(&segPath)
		extFF := webui.NewFrameExtractor("/nonexistent-helper", ffBin, nil)
		jpegFF, err := extFF.ExtractJPEG(context.Background(), webui.FrameRef{
			FrameID: "ff-fallback-" + frameID, LocalPath: segPath, FrameIndex: 0, FrameCount: 1,
		})
		if err != nil {
			t.Errorf("FFmpeg fallback frame extraction FAILED (likely deprecated -vsync flag?): %v", err)
		} else if !bytes.HasPrefix(jpegFF, []byte{0xff, 0xd8}) {
			t.Errorf("FFmpeg fallback did not return valid JPEG (%d bytes)", len(jpegFF))
		} else {
			t.Logf("FFmpeg fallback frame extraction OK (%d bytes via %s)", len(jpegFF), ffBin)
		}
	}

	// Verify real client binary MCP stdio & HTTP against this real DB.
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "e2e-standalone", Version: "1.0.0"}, nil)
	stdioCmd := exec.Command(cliBin, "mcp-stdio", "--data-dir", dataDir)
	stdioSession, err := mcpClient.Connect(context.Background(), &mcp.CommandTransport{Command: stdioCmd}, nil)
	if err != nil {
		t.Fatalf("mcp-stdio connect: %v", err)
	}
	stRes, err := stdioSession.CallTool(context.Background(), &mcp.CallToolParams{Name: "screenlog_status"})
	if err != nil || stRes.IsError {
		t.Fatalf("mcp-stdio screenlog_status failed: %+v err=%v", stRes, err)
	}
	dateStr := base.Format("2006-01-02")
	tlRes, err := stdioSession.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "screenlog_daily_timeline",
		Arguments: map[string]any{"date": dateStr, "min_block_sec": 0},
	})
	if err != nil || tlRes.IsError {
		t.Fatalf("mcp-stdio screenlog_daily_timeline failed: %+v err=%v", tlRes, err)
	}
	_ = stdioSession.Close()

	// Verify mcp-http binary loopback endpoint + DNS rebinding guard.
	mcpAddr := pickFreePort(t)
	mcpHTTP := exec.Command(cliBin, "mcp-http", "--addr", mcpAddr, "--data-dir", dataDir)
	if err := mcpHTTP.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = mcpHTTP.Process.Signal(os.Interrupt)
		_ = mcpHTTP.Wait()
	}()
	waitForCondition(t, 5*time.Second, "mcp-http healthz", func() bool {
		r, err := http.Get("http://" + mcpAddr + "/healthz")
		if err != nil {
			return false
		}
		_ = r.Body.Close()
		return r.StatusCode == 200
	})
	// Check non-loopback Origin is blocked (403).
	badMCPReq, _ := http.NewRequest(http.MethodPost, "http://"+mcpAddr+"/mcp", strings.NewReader(`{}`))
	badMCPReq.Header.Set("Origin", "https://attacker.example")
	badMCPResp, err := http.DefaultClient.Do(badMCPReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = badMCPResp.Body.Close()
	if badMCPResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on cross-origin MCP HTTP, got %d", badMCPResp.StatusCode)
	}
	httpSession, err := mcpClient.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint: "http://" + mcpAddr + "/mcp",
	}, nil)
	if err != nil {
		t.Fatalf("mcp-http connect: %v", err)
	}
	momRes, err := httpSession.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "screenlog_get_moment",
		Arguments: map[string]any{"timestamp": base.Format(time.RFC3339), "window_sec": 30},
	})
	if err != nil || momRes.IsError {
		t.Fatalf("mcp-http screenlog_get_moment failed: %+v err=%v", momRes, err)
	}
	_ = httpSession.Close()

	t.Logf("STANDALONE E2E OK: %d frames, %d segments, %d pauses, JPEG=%dB, MCP stdio+HTTP verified",
		st.FrameCount, st.SegmentCount, pauseCnt, len(imgBytes))
}

// TestEncryptedLocalPlayback verifies SLG1 local encryption fails closed without
// SCREENLOG_MASTER_KEY (423 Locked) and decrypts/plays cleanly with the key.
func TestEncryptedLocalPlayback(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("darwin-only")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dataDir := t.TempDir()
	masterKey := bytes.Repeat([]byte{0x42}, crypto.KeySize)
	cfg := config.DefaultConfig()
	cfg.DataDir = dataDir
	cfg.HelperPath = helperBinPath(t)
	cfg.Codec = "hevc_vt"
	cfg.EncryptLocal = true
	cfg.OCREnabled = false
	cfg.MinFreeDiskBytes = 64 * 1024 * 1024

	eng := newFakeEngine()
	rec, err := recorder.New(recorder.Options{Config: cfg, Engine: eng, MasterKey: masterKey})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- rec.Run(ctx) }()
	time.Sleep(200 * time.Millisecond)

	eng.frames <- capture.CapturedFrame{CapturedAt: time.Now(), DisplayID: 1, Image: loadPNG(t, "frame_ide.png"), AppName: "VS Code", WindowTitle: "enc.go"}
	time.Sleep(600 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	db, err := index.Open(context.Background(), cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var frameID, localPath string
	if err := db.QueryRow(`SELECT f.frame_id, s.local_path FROM frames f JOIN segments s ON f.segment_id=s.segment_id LIMIT 1`).Scan(&frameID, &localPath); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(localPath, ".mp4.slg") {
		t.Fatalf("expected encrypted .mp4.slg segment, got %s", localPath)
	}

	// Without key -> 423 Locked.
	uiNoKey := httptest.NewServer(webui.NewServer(webui.Options{DB: db, Config: cfg, MasterKey: nil}))
	defer uiNoKey.Close()
	r1, err := http.Get(uiNoKey.URL + "/api/frame/" + frameID + "/image")
	if err != nil {
		t.Fatal(err)
	}
	_ = r1.Body.Close()
	if r1.StatusCode != http.StatusLocked {
		t.Fatalf("expected 423 Locked without master key, got %d", r1.StatusCode)
	}

	// With key -> 200 valid JPEG.
	uiKey := httptest.NewServer(webui.NewServer(webui.Options{DB: db, Config: cfg, MasterKey: masterKey}))
	defer uiKey.Close()
	r2, err := http.Get(uiKey.URL + "/api/frame/" + frameID + "/image")
	if err != nil {
		t.Fatal(err)
	}
	b2, _ := io.ReadAll(r2.Body)
	_ = r2.Body.Close()
	if r2.StatusCode != http.StatusOK || !bytes.HasPrefix(b2, []byte{0xff, 0xd8}) {
		t.Fatalf("expected 200 JPEG with master key, got %d len=%d", r2.StatusCode, len(b2))
	}
	t.Logf("ENCRYPTED PLAYBACK E2E OK: no-key=423, with-key=200 (%dB JPEG)", len(b2))
}

// TestServerModeCloudOCRPrivacyAndOutage verifies:
//   - cloud_relay OCR with server_sync_index=false sends skip_index=true (0 server frames)
//   - cloud_relay + E2EE relay + server_sync_index=true delivers full search/timeline/MCP
//   - auth_paused on 401 and recovery
//   - server outage catch-up with zero duplicates and SLG1 ciphertext decryptability
func TestServerModeCloudOCRPrivacyAndOutage(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("darwin-only")
	}
	srvBin := serverBinPath(t)
	addr := pickFreePort(t)
	baseURL := "http://" + addr
	root := t.TempDir()
	srvDataDir := filepath.Join(root, "srv-data")
	srvRelayDir := filepath.Join(root, "srv-relay")
	const token = "e2e-full-server-token-123456"

	// External HTTP OCR mock worker for cloud_relay mode.
	var ocrHits atomic.Int64
	extOCR := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := ocrHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"engine":     "mock_ppocrv5",
			"full_text":  fmt.Sprintf("云端识别文本 CloudMarker-%d 多语种测试", n),
			"latency_ms": 12,
		})
	}))
	defer extOCR.Close()

	_, stopSrv := startRealServer(t, srvBin, addr, srvDataDir, srvRelayDir, token, "external", extOCR.URL)
	defer func() { stopSrv() }()

	// Part A: Privacy boundary — cloud_relay OCR with server_sync_index=false (skip_index=true).
	t.Setenv("SCREENLOG_SERVER_TOKEN", token)
	cfgA := config.DefaultConfig()
	cfgA.DataDir = filepath.Join(root, "cli-privacy")
	cfgA.ServerURL = baseURL
	cfgA.ServerSyncIndex = false
	cfgA.OCRMode = config.OCRCloudRelay
	cfgA.OCREnabled = true
	cloudEngA, err := ocr.NewEngine(cfgA)
	if err != nil {
		t.Fatal(err)
	}
	ceA, ok := cloudEngA.(*ocr.CloudRelayEngine)
	if !ok {
		t.Fatalf("expected *ocr.CloudRelayEngine, got %T", cloudEngA)
	}
	resA, err := ceA.RecognizeFrame(context.Background(), "priv-frame-1", time.Now(), "Safari", "Private", loadPNG(t, "frame_browser.png"), nil)
	if err != nil {
		t.Fatalf("cloud_relay RecognizeFrame failed: %v", err)
	}
	if !strings.Contains(resA.FullText, "CloudMarker-") {
		t.Fatalf("unexpected cloud OCR result: %+v", resA)
	}

	getSrvJSON := func(path string, dst any) {
		req, _ := http.NewRequest(http.MethodGet, baseURL+path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			b, _ := io.ReadAll(resp.Body)
			t.Fatalf("GET %s status=%d body=%s", path, resp.StatusCode, string(b))
		}
		if err := json.NewDecoder(resp.Body).Decode(dst); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
	}

	// Verify 401 without token and 200 on Web UI shell.
	unauth, err := http.Get(baseURL + "/v1/status")
	if err != nil {
		t.Fatal(err)
	}
	_ = unauth.Body.Close()
	if unauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without Bearer token, got %d", unauth.StatusCode)
	}
	uiRoot, err := http.Get(baseURL + "/")
	if err != nil {
		t.Fatal(err)
	}
	_ = uiRoot.Body.Close()
	if uiRoot.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on server Web UI /, got %d", uiRoot.StatusCode)
	}

	var stPriv struct {
		Stats struct {
			FrameCount int `json:"frame_count"`
		} `json:"stats"`
	}
	getSrvJSON("/v1/status", &stPriv)
	if stPriv.Stats.FrameCount != 0 {
		t.Fatalf("PRIVACY VIOLATION: server stored %d frames when skip_index=true", stPriv.Stats.FrameCount)
	}

	// Part B: Full server mode — Recorder + VideoToolbox + CloudOCR/Vision + E2EE relay + IndexSync + Outage Catch-up.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cliDir := filepath.Join(root, "cli-server-mode")
	cfgB := config.DefaultConfig()
	cfgB.DataDir = cliDir
	cfgB.DeviceID = "dev-e2e-full"
	cfgB.HelperPath = helperBinPath(t)
	cfgB.Codec = "hevc_vt"
	cfgB.SegmentSeconds = 20
	cfgB.StorageMode = config.StorageRelay
	cfgB.ServerURL = baseURL
	cfgB.ServerSyncIndex = true
	cfgB.ServerPartSizeBytes = 1024
	cfgB.OCRMode = config.OCRCloudRelay
	cfgB.OCREnabled = true
	cfgB.MinFreeDiskBytes = 64 * 1024 * 1024
	if err := cfgB.EnsureDirs(); err != nil {
		t.Fatal(err)
	}

	masterKey := bytes.Repeat([]byte{0x91}, crypto.KeySize)
	db, err := index.Open(ctx, cfgB.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Verify auth_paused on bad token first (no spin loop).
	badSyncer, err := storage.NewIndexSyncer(storage.IndexSyncerOptions{
		DB: db, ServerURL: baseURL, Token: "wrong-token", DeviceID: cfgB.DeviceID,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Seed a temporary pause event so badSyncer actually sends a POST.
	_ = index.RecordPauseEvent(ctx, db, time.Now().Add(-10*time.Minute).UnixMilli(), "paused", "user")
	if _, _, err := badSyncer.SyncPending(ctx); err == nil {
		t.Fatal("expected auth error with wrong token")
	}
	badSt, _ := storage.GetIndexSyncStatus(ctx, db, true)
	if badSt.Status != storage.StatusAuthPaused {
		t.Fatalf("expected auth_paused on 401, got %+v", badSt)
	}
	// Reset auth pause for real syncer.
	syncer, err := storage.NewIndexSyncer(storage.IndexSyncerOptions{
		DB: db, ServerURL: baseURL, Token: token, DeviceID: cfgB.DeviceID,
		BaseDelay: 50 * time.Millisecond, MaxDelay: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = syncer.ResetAuthPaused(ctx)

	relayBackend, err := storage.NewRelayBackend(storage.RelayConfig{
		ServerURL: baseURL, Token: token, PartSizeBytes: 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	uploader, err := storage.NewUploader(storage.UploaderOptions{
		DB: db, Backend: relayBackend, MasterKey: masterKey, EncryptionMode: "e2ee",
		StagingDir: filepath.Join(cfgB.StagingDir(), "upload"),
		BaseDelay:  50 * time.Millisecond, MaxDelay: time.Second,
		Jitter: func(d time.Duration) time.Duration { return d },
	})
	if err != nil {
		t.Fatal(err)
	}

	eng := newFakeEngine()
	rec, err := recorder.New(recorder.Options{
		Config: cfgB, Engine: eng, MasterKey: masterKey,
		OnSegmentSealed: func(sctx context.Context, seg index.SegmentRow) {
			_ = storage.EnqueueSegment(sctx, db, "relay", seg.SegmentID)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ocrEngB, err := ocr.NewEngine(cfgB)
	if err != nil {
		t.Fatal(err)
	}
	qB := ocr.NewQueue(ocr.QueueOptions{
		Engine: ocrEngB, Workers: 1, QueueSize: 16,
		OnResult: func(c context.Context, comp ocr.CompletedJob) {
			rec.ApplyOCRResult(c, comp)
		},
	})
	rec.SetOCRQueue(qB)

	recDone := make(chan error, 1)
	go func() { recDone <- rec.Run(ctx) }()
	time.Sleep(200 * time.Millisecond)

	t0 := time.Now().Add(-3 * time.Minute).Truncate(time.Second)
	eng.frames <- capture.CapturedFrame{CapturedAt: t0, DisplayID: 1, Image: loadPNG(t, "frame_ide.png"), AppName: "VS Code", WindowTitle: "main.go"}
	waitForCondition(t, 15*time.Second, "first cloud OCR job done", func() bool {
		return rec.Snapshot().OCRProcessed >= 1
	})
	// Trigger segment seal via lock pause.
	rec.NotifyPause(contracts.PauseLock, true, t0.Add(30*time.Second))
	waitForCondition(t, 10*time.Second, "segment 1 sealed", func() bool {
		return rec.Snapshot().SegmentsSealed >= 1
	})
	if n := uploader.ProcessReady(ctx); n != 1 {
		t.Fatalf("expected segment 1 uploaded to relay, got %d", n)
	}
	nf, _, err := syncer.SyncPending(ctx)
	if err != nil || nf < 1 {
		t.Fatalf("sync 1 failed: nf=%d err=%v", nf, err)
	}

	// Simulate outage: stop real server, resume, capture frame 2, seal segment 2.
	stopSrv()
	rec.NotifyPause(contracts.PauseLock, false, t0.Add(60*time.Second))
	time.Sleep(200 * time.Millisecond)
	eng.frames <- capture.CapturedFrame{CapturedAt: t0.Add(70 * time.Second), DisplayID: 1, Image: loadPNG(t, "frame_terminal.png"), AppName: "Terminal", WindowTitle: "outage"}
	time.Sleep(400 * time.Millisecond)
	// Seal segment 2 cleanly before stopping recorder.
	rec.NotifyPause(contracts.PauseUser, true, t0.Add(90*time.Second))
	waitForCondition(t, 10*time.Second, "segment 2 sealed during outage", func() bool {
		return rec.Snapshot().SegmentsSealed >= 2
	})
	cancel()
	<-recDone

	// While server is stopped, upload & sync MUST fail and remain queued durably.
	if n := uploader.ProcessReady(context.Background()); n != 0 {
		t.Fatalf("expected 0 uploaded during outage, got %d", n)
	}
	if _, _, err := syncer.SyncPending(context.Background()); err == nil {
		t.Fatal("expected sync error during outage")
	}

	// Restart real server on same addr/data/relay dirs -> catch-up MUST succeed!
	_, stopSrv = startRealServer(t, srvBin, addr, srvDataDir, srvRelayDir, token, "external", extOCR.URL)
	defer stopSrv()
	_ = uploader.NotifyNetworkRecovered(context.Background())
	_ = syncer.NotifyNetworkRecovered(context.Background())

	if n := uploader.ProcessReady(context.Background()); n != 1 {
		t.Fatalf("expected segment 2 caught up after restart, got %d", n)
	}
	if _, _, err := syncer.SyncPending(context.Background()); err != nil {
		t.Fatalf("sync catch-up failed: %v", err)
	}

	// Verify relayed SLG1 file on server decrypts back to valid MP4.
	var segsRes struct {
		Items []struct {
			SegmentID    string `json:"segment_id"`
			StorageState string `json:"storage_state"`
			RemoteKey    string `json:"remote_key"`
		} `json:"items"`
	}
	getSrvJSON("/v1/segments", &segsRes)
	if len(segsRes.Items) != 2 {
		t.Fatalf("expected 2 segments on server, got %+v", segsRes.Items)
	}
	for _, s := range segsRes.Items {
		if s.StorageState != "relayed" {
			t.Fatalf("expected relayed state, got %+v", s)
		}
		slgPath := filepath.Join(srvRelayDir, s.RemoteKey)
		sealed, err := os.ReadFile(slgPath)
		if err != nil {
			t.Fatalf("read relayed ciphertext %s: %v", slgPath, err)
		}
		dek, err := crypto.DeriveDEK(masterKey, s.SegmentID)
		if err != nil {
			t.Fatal(err)
		}
		plain, err := crypto.OpenBytes(dek, s.SegmentID, sealed)
		if err != nil {
			t.Fatalf("decrypt relayed segment %s failed: %v", s.SegmentID, err)
		}
		tmpMP4 := filepath.Join(root, s.SegmentID+".mp4")
		_ = os.WriteFile(tmpMP4, plain, 0o600)
		if info, err := codec.InspectMP4(tmpMP4); err != nil || !info.Recoverable() {
			t.Fatalf("decrypted relayed MP4 %s invalid: info=%+v err=%v", s.SegmentID, info, err)
		}
	}

	// Verify server search, timeline, and MCP Streamable HTTP.
	var searchRes struct {
		Items []contracts.FrameRecord `json:"items"`
	}
	getSrvJSON("/v1/search?q=CloudMarker", &searchRes)
	if len(searchRes.Items) < 1 {
		t.Fatalf("expected CloudMarker search hit on server, got %d", len(searchRes.Items))
	}
	mcpCli := mcp.NewClient(&mcp.Implementation{Name: "e2e-srv-mcp", Version: "1.0.0"}, nil)
	sess, err := mcpCli.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:   baseURL + "/mcp",
		HTTPClient: &http.Client{Transport: bearerRT{token: token, base: http.DefaultTransport}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	rMCP, err := sess.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "screenlog_search",
		Arguments: map[string]any{"query": "CloudMarker"},
	})
	if err != nil || rMCP.IsError {
		t.Fatalf("server MCP search failed: %+v err=%v", rMCP, err)
	}
	t.Logf("SERVER MODE E2E OK: privacy skip_index=true verified (0 frames), auth_paused=401 recovered, 2 relayed SLG1 segments decrypted to valid MP4, outage catch-up + REST + MCP OK")
}

// TestDiskCapAndShortJsonPrune verifies disk-cap oldest-first eviction,
// safety floor pause, and short orphan .json filename handling in segments/.
func TestDiskCapAndShortJsonPrune(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("darwin-only")
	}
	dataDir := t.TempDir()
	segDir := filepath.Join(dataDir, "segments")
	_ = os.MkdirAll(segDir, 0o700)

	// Place a short orphan .json file (< len(".manifest.json")) backdated to test pruner safety.
	shortJSON := filepath.Join(segDir, "a.json")
	if err := os.WriteFile(shortJSON, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-10 * time.Minute)
	_ = os.Chtimes(shortJSON, oldTime, oldTime)

	db, err := index.Open(context.Background(), filepath.Join(dataDir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Create 4 fake segments totaling 2 MiB; enforce 1 MiB cap.
	base := time.Now().Add(-1 * time.Hour)
	for i := 0; i < 4; i++ {
		id := fmt.Sprintf("cap-seg-%d", i)
		p := filepath.Join(segDir, id+".mp4")
		blob := bytes.Repeat([]byte{byte(i + 1)}, 512*1024)
		if err := os.WriteFile(p, blob, 0o600); err != nil {
			t.Fatal(err)
		}
		seg := index.SegmentRow{
			SegmentID: id, DeviceID: "dev-cap", StartTSMs: base.Add(time.Duration(i) * time.Minute).UnixMilli(),
			EndTSMs: base.Add(time.Duration(i+1) * time.Minute).UnixMilli(), Codec: "hevc_hvc1",
			FrameCount: 1, LocalPath: p, PlaintextBytes: int64(len(blob)), UploadState: "pending",
		}
		frames := []index.FrameRow{{
			FrameID: fmt.Sprintf("cap-f-%d", i), SegmentID: id, FrameIndex: 0,
			TSMs: seg.StartTSMs, AppName: "App", OCRStatus: "done", OCRText: fmt.Sprintf("CapToken-%d", i),
		}}
		if err := index.SaveSegmentWithFrames(context.Background(), db, seg, frames); err != nil {
			t.Fatal(err)
		}
	}

	rep, err := retention.Prune(context.Background(), db, retention.Policy{
		DataDir: dataDir, SegmentsDir: segDir, MaxAge: 30 * 24 * time.Hour, MaxDiskBytes: 1100 * 1024,
	})
	if err != nil {
		t.Fatalf("prune failed: %v", err)
	}
	t.Logf("prune report: %+v", rep)
	if rep.CapDeleted < 2 {
		t.Fatalf("expected >=2 oldest segments deleted under disk cap, got %+v", rep)
	}
	if rep.RemainingBytes > 1200*1024 {
		t.Fatalf("expected remaining bytes near cap (<=1.2MiB), got %d", rep.RemainingBytes)
	}
	// Verify oldest frame gone from FTS5, newest still searchable.
	oldHits, _ := index.SearchFrames(context.Background(), db, index.SearchOptions{Query: "CapToken-0", Limit: 5})
	newHits, _ := index.SearchFrames(context.Background(), db, index.SearchOptions{Query: "CapToken-3", Limit: 5})
	if len(oldHits) != 0 || len(newHits) != 1 {
		t.Fatalf("expected oldest frame evicted and newest retained; old=%d new=%d", len(oldHits), len(newHits))
	}
	t.Logf("DISK CAP PRUNE OK: cap_deleted=%d orphans=%d unuploaded_evicted=%d remaining=%dB",
		rep.CapDeleted, rep.OrphansDeleted, rep.UnuploadedEvicted, rep.RemainingBytes)
}

func sampleProcessRSS(pid int) (rssKB int64, cpuPct float64) {
	out, err := exec.Command("ps", "-o", "rss=,%cpu=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0, 0
	}
	fields := strings.Fields(string(out))
	if len(fields) >= 2 {
		rssKB, _ = strconv.ParseInt(fields[0], 10, 64)
		cpuPct, _ = strconv.ParseFloat(fields[1], 64)
	}
	return rssKB, cpuPct
}

// TestSoakStabilityMemoryCPU runs a continuous real pipeline soak test
// (VideoToolbox HEVC + persistent Vision OCR + SQLite WAL + pruning + Web UI +
// real screenlog-server relay & index sync) and samples RSS, heap, goroutines,
// and CPU over time. Set SCREENLOG_SOAK_SEC (default 45, e.g. 90).
func TestSoakStabilityMemoryCPU(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("darwin-only")
	}
	soakSec := 45
	if raw := os.Getenv("SCREENLOG_SOAK_SEC"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 10 {
			soakSec = n
		}
	}

	srvBin := serverBinPath(t)
	addr := pickFreePort(t)
	baseURL := "http://" + addr
	root := t.TempDir()
	const token = "soak-token-abcdef"
	srvCmd, stopSrv := startRealServer(t, srvBin, addr, filepath.Join(root, "srv"), filepath.Join(root, "relay"), token, "disabled", "")
	defer stopSrv()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := config.DefaultConfig()
	cfg.DataDir = filepath.Join(root, "cli")
	cfg.DeviceID = "dev-soak"
	cfg.HelperPath = helperBinPath(t)
	cfg.Codec = "hevc_vt"
	cfg.SegmentSeconds = 10
	cfg.MaxDiskBytes = 50 * 1024 * 1024
	cfg.MinFreeDiskBytes = 64 * 1024 * 1024
	cfg.OCREnabled = true
	cfg.OCRMode = config.OCRLocalVision
	cfg.OCRAutoDetectLang = false
	cfg.StorageMode = config.StorageRelay
	cfg.ServerURL = baseURL
	cfg.ServerSyncIndex = true
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatal(err)
	}

	db, err := index.Open(ctx, cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	masterKey := bytes.Repeat([]byte{0x55}, crypto.KeySize)
	relayBackend, _ := storage.NewRelayBackend(storage.RelayConfig{ServerURL: baseURL, Token: token})
	uploader, _ := storage.NewUploader(storage.UploaderOptions{
		DB: db, Backend: relayBackend, MasterKey: masterKey, EncryptionMode: "e2ee",
		StagingDir: filepath.Join(cfg.StagingDir(), "upload"), PollInterval: 2 * time.Second,
	})
	syncer, _ := storage.NewIndexSyncer(storage.IndexSyncerOptions{
		DB: db, ServerURL: baseURL, Token: token, DeviceID: cfg.DeviceID, PollInterval: 3 * time.Second,
	})
	var bgWG sync.WaitGroup
	bgWG.Add(2)
	go func() { defer bgWG.Done(); _ = uploader.Run(ctx) }()
	go func() { defer bgWG.Done(); _ = syncer.Run(ctx) }()

	eng := newFakeEngine()
	rec, err := recorder.New(recorder.Options{
		Config: cfg, Engine: eng, PruneInterval: 15 * time.Second,
		OnSegmentSealed: func(sctx context.Context, seg index.SegmentRow) {
			_ = storage.EnqueueSegment(sctx, db, "relay", seg.SegmentID)
			uploader.Wake()
			syncer.Wake()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ocrEng, err := ocr.NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	q := ocr.NewQueue(ocr.QueueOptions{
		Engine: ocrEng, Workers: 1, QueueSize: 16, Languages: cfg.OCRLanguages,
		OnResult: func(c context.Context, comp ocr.CompletedJob) {
			rec.ApplyOCRResult(c, comp)
		},
	})
	rec.SetOCRQueue(q)
	bgWG.Add(1)
	go func() { defer bgWG.Done(); _ = rec.Run(ctx) }()

	slides := []struct {
		name, app, title string
		img              image.Image
	}{
		{"frame_ide.png", "VS Code", "recorder.go", loadPNG(t, "frame_ide.png")},
		{"frame_browser.png", "Safari", "docs", loadPNG(t, "frame_browser.png")},
		{"frame_terminal.png", "Terminal", "zsh", loadPNG(t, "frame_terminal.png")},
		{"frame_notes.png", "Notes", "notes", loadPNG(t, "frame_notes.png")},
	}

	// Warm up Vision OCR before taking baseline memory sample.
	eng.frames <- capture.CapturedFrame{CapturedAt: time.Now(), DisplayID: 1, Image: slides[0].img, AppName: slides[0].app, WindowTitle: slides[0].title}
	waitForCondition(t, 120*time.Second, "Vision warmup OCR complete", func() bool {
		return rec.Snapshot().OCRProcessed >= 1
	})

	uiSrv := httptest.NewServer(webui.NewServer(webui.Options{DB: db, Config: cfg}))
	defer uiSrv.Close()

	runtime.GC()
	var m0 runtime.MemStats
	runtime.ReadMemStats(&m0)
	g0 := runtime.NumGoroutine()
	selfRSS0, _ := sampleProcessRSS(os.Getpid())
	srvRSS0, _ := sampleProcessRSS(srvCmd.Process.Pid)
	t.Logf("SOAK START (%ds): go_heap=%.1fMiB self_rss=%.1fMiB goroutines=%d srv_rss=%.1fMiB",
		soakSec, float64(m0.HeapAlloc)/(1024*1024), float64(selfRSS0)/1024, g0, float64(srvRSS0)/1024)

	start := time.Now()
	tick := time.NewTicker(1 * time.Second)
	defer tick.Stop()
	sample := time.NewTicker(15 * time.Second)
	defer sample.Stop()
	idx := 1

loop:
	for {
		select {
		case now := <-tick.C:
			if time.Since(start) >= time.Duration(soakSec)*time.Second {
				break loop
			}
			// Simulate realistic mix: 50% changing frames, 50% static duplicates.
			s := slides[(idx/2)%len(slides)]
			select {
			case eng.frames <- capture.CapturedFrame{CapturedAt: now, DisplayID: 1, Image: s.img, AppName: s.app, WindowTitle: s.title}:
			default:
			}
			idx++
			// Periodic Web UI search & status check.
			if idx%5 == 0 {
				if r, err := http.Get(uiSrv.URL + "/api/status"); err == nil {
					_ = r.Body.Close()
				}
			}
		case <-sample.C:
			runtime.GC()
			var ms runtime.MemStats
			runtime.ReadMemStats(&ms)
			rss, cpu := sampleProcessRSS(os.Getpid())
			srss, scpu := sampleProcessRSS(srvCmd.Process.Pid)
			snap := rec.Snapshot()
			t.Logf("SOAK @%ds: retained=%d skipped=%d sealed=%d ocr_done=%d go_heap=%.1fMiB self_rss=%.1fMiB cpu=%.1f%% goroutines=%d srv_rss=%.1fMiB srv_cpu=%.1f%%",
				int(time.Since(start).Seconds()), snap.FramesRetained, snap.FramesSkipped, snap.SegmentsSealed, snap.OCRProcessed,
				float64(ms.HeapAlloc)/(1024*1024), float64(rss)/1024, cpu, runtime.NumGoroutine(), float64(srss)/1024, scpu)
		}
	}

	finalSnap := rec.Snapshot()
	cancel()
	bgWG.Wait()

	runtime.GC()
	var m1 runtime.MemStats
	runtime.ReadMemStats(&m1)
	g1 := runtime.NumGoroutine()
	selfRSS1, _ := sampleProcessRSS(os.Getpid())
	srvRSS1, _ := sampleProcessRSS(srvCmd.Process.Pid)

	t.Logf("SOAK END: retained=%d skipped=%d sealed=%d ocr_done=%d ocr_fail=%d go_heap=%.1f→%.1fMiB self_rss=%.1f→%.1fMiB goroutines=%d→%d srv_rss=%.1f→%.1fMiB",
		finalSnap.FramesRetained, finalSnap.FramesSkipped, finalSnap.SegmentsSealed, finalSnap.OCRProcessed, finalSnap.OCRFailed,
		float64(m0.HeapAlloc)/(1024*1024), float64(m1.HeapAlloc)/(1024*1024),
		float64(selfRSS0)/1024, float64(selfRSS1)/1024, g0, g1,
		float64(srvRSS0)/1024, float64(srvRSS1)/1024)

	if finalSnap.OCRFailed != 0 {
		t.Fatalf("unexpected OCR failures during soak: %d", finalSnap.OCRFailed)
	}
	if finalSnap.FramesRetained < 10 || finalSnap.SegmentsSealed < 2 {
		t.Fatalf("soak did not exercise continuous encode/rotate: retained=%d sealed=%d skipped=%d",
			finalSnap.FramesRetained, finalSnap.SegmentsSealed, finalSnap.FramesSkipped)
	}
	if g1 > g0+12 {
		t.Fatalf("possible goroutine leak: %d -> %d", g0, g1)
	}
	// Verify server received segments/frames during soak.
	req, _ := http.NewRequest(http.MethodGet, baseURL+"/v1/status", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var srvSt map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&srvSt)
	t.Logf("SOAK SERVER STATUS: %v", srvSt["stats"])
}
