package webui

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"screenlog-client/internal/codec"
	"screenlog-client/internal/config"
	"screenlog-client/internal/index"
)

type fakeAutostart struct {
	supported bool
	enabled   bool
	path      string
}

func (f *fakeAutostart) Supported() bool             { return f.supported }
func (f *fakeAutostart) Enabled() (bool, error)      { return f.enabled, nil }
func (f *fakeAutostart) Path() string                { return f.path }
func (f *fakeAutostart) SetEnabled(en bool, _ string, _ []string) error {
	f.enabled = en
	return nil
}

func seedTestDB(t *testing.T) (config.Config, *index.Stats, string, string) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.DataDir = dir
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatal(err)
	}

	db, err := index.Open(context.Background(), cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	base := time.Date(2026, 12, 29, 9, 30, 0, 0, time.Local)
	segID := "seg-test-1"
	segPath := filepath.Join(cfg.SegmentsDir(), "2026", "12", "29", segID+".mp4")
	if err := os.MkdirAll(filepath.Dir(segPath), 0o700); err != nil {
		t.Fatal(err)
	}

	// Create a tiny real MP4 segment using ffmpeg or darwin helper if available.
	hasVideo := false
	if enc, err := codec.NewSegmentEncoder(codec.Options{Codec: "auto", Quality: 60, GOP: 10, FPS: 1, FragmentSeconds: 5}); err == nil {
		if err := enc.Open(segPath, 320, 180); err == nil {
			for i := 0; i < 2; i++ {
				img := image.NewRGBA(image.Rect(0, 0, 320, 180))
				c := color.RGBA{R: uint8(40 + i*120), G: 90, B: 180, A: 255}
				for y := 0; y < 180; y++ {
					for x := 0; x < 320; x++ {
						img.SetRGBA(x, y, c)
					}
				}
				_ = enc.WriteFrame(context.Background(), base.Add(time.Duration(i)*10*time.Second), img)
			}
			if _, err := enc.Close(context.Background()); err == nil {
				hasVideo = true
			}
		}
	}
	if !hasVideo {
		_ = os.WriteFile(segPath, []byte{}, 0o600)
	}

	seg := index.SegmentRow{
		SegmentID:  segID,
		DeviceID:   "dev-test",
		DisplayID:  1,
		StartTSMs:  base.UnixMilli(),
		EndTSMs:    base.Add(20 * time.Second).UnixMilli(),
		Codec:      "hevc_hvc1",
		FrameCount: 2,
		Width:      320,
		Height:     180,
		LocalPath:  segPath,
	}
	frames := []index.FrameRow{
		{
			FrameID:     "f-1",
			SegmentID:   segID,
			FrameIndex:  0,
			TSMs:        base.UnixMilli(),
			AppName:     "VS Code",
			WindowTitle: "timeline.go",
			OCREngine:   "vision_v3",
			OCRLang:     "zh",
			OCRText:     "ScreenLog 时间轴回溯模块开发中 hello world",
			OCRStatus:   "done",
		},
		{
			FrameID:     "f-2",
			SegmentID:   segID,
			FrameIndex:  1,
			TSMs:        base.Add(15 * time.Second).UnixMilli(),
			AppName:     "Safari",
			WindowTitle: "设计文档",
			OCREngine:   "vision_v3",
			OCRLang:     "zh",
			OCRText:     "关键词搜索与点击跳转测试 KeywordJump",
			OCRStatus:   "done",
		},
	}
	if err := index.SaveSegmentWithFrames(context.Background(), db, seg, frames); err != nil {
		t.Fatal(err)
	}
	_ = index.RecordPauseEvent(context.Background(), db, base.Add(5*time.Second).UnixMilli(), "paused", "user")
	_ = index.RecordPauseEvent(context.Background(), db, base.Add(10*time.Second).UnixMilli(), "resumed", "user")

	st, _ := index.GetStats(context.Background(), db)
	flag := "no-video"
	if hasVideo {
		flag = "has-video"
	}
	return cfg, &st, segPath, flag
}

func TestWebUIEndpointsAndSecurity(t *testing.T) {
	cfg, _, _, videoFlag := seedTestDB(t)
	db, err := index.Open(context.Background(), cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	paused := false
	auto := &fakeAutostart{supported: true, enabled: false, path: "/tmp/test.plist"}
	srv := NewServer(Options{
		DB:         db,
		Config:     cfg,
		ConfigPath: cfg.ConfigPath(),
		Autostart:  auto,
		GetRuntimeState: func() RuntimeState {
			return RuntimeState{Running: true, Paused: paused, PauseReason: map[bool]string{true: "user"}[paused]}
		},
		SetUserPaused: func(p bool) error {
			paused = p
			return nil
		},
	})

	// 1. Index HTML served
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("ScreenLog")) {
		t.Fatalf("GET / unexpected: %d", rec.Code)
	}

	// 2. Dates & Day
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/dates", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/dates: %d %s", rec.Code, rec.Body.String())
	}
	var datesResp struct {
		Dates []dateSummary `json:"dates"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &datesResp)
	if len(datesResp.Dates) != 1 || datesResp.Dates[0].Date != "2026-12-29" || datesResp.Dates[0].FrameCount != 2 {
		t.Fatalf("unexpected dates: %+v", datesResp.Dates)
	}

	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/day?date=2026-12-29", nil))
	var dayResp dayResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &dayResp)
	if len(dayResp.Frames) != 2 || len(dayResp.PauseEvents) != 2 {
		t.Fatalf("unexpected day response: frames=%d pauses=%d", len(dayResp.Frames), len(dayResp.PauseEvents))
	}

	// 3. Search Chinese + English
	for _, q := range []string{"时间轴", "KeywordJump"} {
		rec = httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/search?q="+q, nil))
		var sResp struct {
			Items []searchResultItem `json:"items"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &sResp)
		if len(sResp.Items) != 1 {
			t.Fatalf("search %q expected 1 hit, got %d (%s)", q, len(sResp.Items), rec.Body.String())
		}
	}

	// 4. Pause & Autostart toggle
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/pause", bytes.NewBufferString(`{"paused":true}`)))
	if rec.Code != http.StatusOK || !paused {
		t.Fatalf("POST /api/pause failed: %d paused=%v %s", rec.Code, paused, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/autostart", bytes.NewBufferString(`{"enabled":true}`)))
	if rec.Code != http.StatusOK || !auto.enabled {
		t.Fatalf("POST /api/autostart failed: %d auto=%v %s", rec.Code, auto.enabled, rec.Body.String())
	}

	// 5. Settings save + validation + persistence
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/settings", bytes.NewBufferString(`{"retention_days":14,"excluded_apps":["1Password","Vaultwarden"],"capture_fps":0.5}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /api/settings failed: %d %s", rec.Code, rec.Body.String())
	}
	reloaded, err := config.Load(cfg.ConfigPath())
	if err != nil || reloaded.RetentionDays != 14 || reloaded.CaptureFPS != 0.5 || len(reloaded.ExcludedApps) != 2 {
		t.Fatalf("settings did not persist: %+v err=%v", reloaded, err)
	}

	// Reject invalid non-loopback address in settings
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/settings", bytes.NewBufferString(`{"mcp_http_addr":"0.0.0.0:47890"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-loopback addr, got %d", rec.Code)
	}

	// 6. Origin CSRF guard rejects external origins
	req := httptest.NewRequest(http.MethodPost, "/api/pause", bytes.NewBufferString(`{"paused":false}`))
	req.Header.Set("Origin", "https://evil.example")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin POST, got %d", rec.Code)
	}

	// 7. Frame JPEG extraction (when encoder worked in this environment)
	if videoFlag == "has-video" {
		rec = httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/frame/f-2/image", nil))
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/jpeg" || rec.Body.Len() < 100 {
			t.Fatalf("GET /api/frame/f-2/image failed: %d ct=%q len=%d body=%s",
				rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len(), rec.Body.String())
		}
	}
}
