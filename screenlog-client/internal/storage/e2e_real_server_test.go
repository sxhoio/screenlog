package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"screenlog-client/internal/contracts"
	"screenlog-client/internal/crypto"
	"screenlog-client/internal/index"
)

type testBearerRT struct {
	token string
	base  http.RoundTripper
}

func (b testBearerRT) RoundTrip(r *http.Request) (*http.Response, error) {
	c := r.Clone(r.Context())
	c.Header.Set("Authorization", "Bearer "+b.token)
	return b.base.RoundTrip(c)
}

func TestRealServerE2EUploadIndexSyncMCPAndOutageCatchup(t *testing.T) {
	srvBin := os.Getenv("SCREENLOG_E2E_SERVER_BIN")
	if srvBin == "" {
		srvBin = filepath.Join("..", "..", "..", "screenlog-server", "bin", "screenlog-server")
	}
	absBin, err := filepath.Abs(srvBin)
	if err != nil {
		t.Skipf("server binary path invalid: %v", err)
	}
	if _, err := os.Stat(absBin); err != nil {
		t.Skipf("real screenlog-server binary not found at %s (build it first)", absBin)
	}

	// Pick a free 127.0.0.1 port and reuse it across server stop/restart.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pick free loopback port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	baseURL := "http://" + addr

	const token = "e2e-real-server-token-987654"
	root := t.TempDir()
	srvDataDir := filepath.Join(root, "srv-data")
	srvRelayDir := filepath.Join(root, "srv-relay")
	cliDataDir := filepath.Join(root, "cli-data")
	_ = os.MkdirAll(cliDataDir, 0o700)

	startServer := func() *exec.Cmd {
		cmd := exec.Command(absBin, "serve", "--addr", addr, "--data-dir", srvDataDir)
		cmd.Env = append(os.Environ(),
			"SCREENLOG_SERVER_TOKEN="+token,
			"SCREENLOG_RELAY_MODE=local",
			"SCREENLOG_LOCAL_RELAY_DIR="+srvRelayDir,
		)
		var logs bytes.Buffer
		cmd.Stdout = &logs
		cmd.Stderr = &logs
		if err := cmd.Start(); err != nil {
			t.Fatalf("start real server: %v", err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			resp, err := http.Get(baseURL + "/healthz")
			if err == nil {
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					return cmd
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("real server did not become healthy at %s; logs:\n%s", baseURL, logs.String())
		return nil
	}
	stopServer := func(cmd *exec.Cmd) {
		if cmd == nil || cmd.Process == nil {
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
		case <-time.After(3 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	}

	ctx := context.Background()
	srvCmd := startServer()
	defer func() { stopServer(srvCmd) }()

	// Open real client SQLite DB.
	db, err := index.Open(ctx, filepath.Join(cliDataDir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	masterKey := bytes.Repeat([]byte{0x7a}, crypto.KeySize)
	relayBackend, err := NewRelayBackend(RelayConfig{
		ServerURL:     baseURL,
		Token:         token,
		PartSizeBytes: 1024, // force multi-part upload
	})
	if err != nil {
		t.Fatal(err)
	}
	uploader, err := NewUploader(UploaderOptions{
		DB:             db,
		Backend:        relayBackend,
		MasterKey:      masterKey,
		EncryptionMode: "e2ee",
		StagingDir:     filepath.Join(cliDataDir, "staging", "upload"),
		BaseDelay:      50 * time.Millisecond,
		MaxDelay:       time.Second,
		Jitter:         func(d time.Duration) time.Duration { return d },
	})
	if err != nil {
		t.Fatal(err)
	}
	syncer, err := NewIndexSyncer(IndexSyncerOptions{
		DB:          db,
		ServerURL:   baseURL,
		Token:       token,
		DeviceID:    "dev-e2e-mac",
		BatchFrames: 10,
		BaseDelay:   50 * time.Millisecond,
		MaxDelay:    time.Second,
		Jitter:      func(d time.Duration) time.Duration { return d },
	})
	if err != nil {
		t.Fatal(err)
	}

	makeSegment := func(segID string, start time.Time, payload []byte, frames []index.FrameRow) {
		plainPath := filepath.Join(cliDataDir, segID+".mp4")
		if err := os.WriteFile(plainPath, payload, 0o600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(payload)
		seg := index.SegmentRow{
			SegmentID:      segID,
			DeviceID:       "dev-e2e-mac",
			DisplayID:      1,
			StartTSMs:      start.UnixMilli(),
			EndTSMs:        start.Add(2 * time.Minute).UnixMilli(),
			Codec:          "hevc_hvc1",
			FrameCount:     len(frames),
			Width:          1920,
			Height:         1080,
			LocalPath:      plainPath,
			PlaintextBytes: int64(len(payload)),
			SHA256Plain:    hex.EncodeToString(sum[:]),
		}
		if err := index.SaveSegmentWithFrames(ctx, db, seg, frames); err != nil {
			t.Fatal(err)
		}
		if err := EnqueueSegment(ctx, db, "relay", segID); err != nil {
			t.Fatal(err)
		}
	}

	base := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	makeSegment("seg-e2e-1", base, bytes.Repeat([]byte("video-segment-one-"), 200), []index.FrameRow{
		{
			FrameID: "f-e2e-1", SegmentID: "seg-e2e-1", FrameIndex: 0, TSMs: base.UnixMilli(),
			AppName: "VS Code", WindowTitle: "index_sync.go", OCRStatus: "done", OCREngine: "vision",
			OCRText: "ScreenLog 断点续传与索引同步实测\nfunc SyncPending() error",
		},
		{
			FrameID: "f-e2e-2", SegmentID: "seg-e2e-1", FrameIndex: 1, TSMs: base.Add(45 * time.Second).UnixMilli(),
			AppName: "VS Code", WindowTitle: "index_sync.go", OCRStatus: "done", OCREngine: "vision",
			OCRText: "ScreenLog 断点续传与索引同步实测\nfunc SyncPending() error",
		},
	})
	if err := index.RecordPauseEvent(ctx, db, base.Add(90*time.Second).UnixMilli(), "paused", "lock"); err != nil {
		t.Fatal(err)
	}

	// 1. Upload encrypted segment 1 & sync index batch 1.
	if n := uploader.ProcessReady(ctx); n != 1 {
		t.Fatalf("expected 1 segment uploaded, got %d", n)
	}
	nf, np, err := syncer.SyncPending(ctx)
	if err != nil || nf != 2 || np != 1 {
		t.Fatalf("initial sync failed: nf=%d np=%d err=%v", nf, np, err)
	}

	getJSON := func(path string, dst any) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s failed: %v", path, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("GET %s status=%d", path, resp.StatusCode)
		}
		if err := json.NewDecoder(resp.Body).Decode(dst); err != nil {
			t.Fatalf("decode GET %s: %v", path, err)
		}
	}

	// 2. Query real server REST APIs.
	var searchRes struct {
		Items []contracts.FrameRecord `json:"items"`
	}
	getJSON("/v1/search?q=%E7%B4%A2%E5%BC%95%E5%90%8C%E6%AD%A5", &searchRes)
	if len(searchRes.Items) != 2 {
		t.Fatalf("expected 2 CJK search hits on real server, got %d: %+v", len(searchRes.Items), searchRes.Items)
	}
	var tlRes struct {
		Blocks []contracts.TimelineBlock `json:"blocks"`
	}
	getJSON("/v1/timeline?date=2026-12-29&tz=UTC", &tlRes)
	if len(tlRes.Blocks) != 1 || tlRes.Blocks[0].FrameCount != 2 {
		t.Fatalf("expected 1 merged timeline block (2f), got %+v", tlRes.Blocks)
	}

	// 3. Query real server MCP endpoint with official Go MCP SDK + Bearer auth.
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "e2e-cli", Version: "1.0.0"}, nil)
	mcpSession, err := mcpClient.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   baseURL + "/mcp",
		HTTPClient: &http.Client{Transport: testBearerRT{token: token, base: http.DefaultTransport}},
	}, nil)
	if err != nil {
		t.Fatalf("MCP connect failed: %v", err)
	}
	callRes, err := mcpSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "screenlog_search",
		Arguments: map[string]any{"query": "断点续传"},
	})
	if err != nil || callRes.IsError {
		t.Fatalf("MCP screenlog_search failed: res=%+v err=%v", callRes, err)
	}
	tlCall, err := mcpSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "screenlog_daily_timeline",
		Arguments: map[string]any{"date": "2026-12-29", "timezone": "UTC"},
	})
	if err != nil || tlCall.IsError {
		t.Fatalf("MCP screenlog_daily_timeline failed: res=%+v err=%v", tlCall, err)
	}
	_ = mcpSession.Close()

	// 4. Stop real server to simulate outage, then produce segment 2 + frame 3 + resume event.
	stopServer(srvCmd)
	srvCmd = nil

	makeSegment("seg-e2e-2", base.Add(5*time.Minute), bytes.Repeat([]byte("video-segment-two-"), 200), []index.FrameRow{
		{
			FrameID: "f-e2e-3", SegmentID: "seg-e2e-2", FrameIndex: 0, TSMs: base.Add(5 * time.Minute).UnixMilli(),
			AppName: "Terminal", WindowTitle: "zsh", OCRStatus: "done", OCREngine: "vision",
			OCRText: "断网重启补传验证 catchup-token-ok",
		},
	})
	if err := index.RecordPauseEvent(ctx, db, base.Add(4*time.Minute).UnixMilli(), "resumed", "lock"); err != nil {
		t.Fatal(err)
	}

	// Both upload and sync must fail cleanly while server is down.
	if n := uploader.ProcessReady(ctx); n != 0 {
		t.Fatalf("expected 0 uploaded while server down, got %d", n)
	}
	if _, _, err := syncer.SyncPending(ctx); err == nil {
		t.Fatal("expected sync error while server is down")
	}
	stDown, _ := GetIndexSyncStatus(ctx, db, true)
	if stDown.PendingFrames != 1 || stDown.PendingPauses != 1 {
		t.Fatalf("expected 1 pending frame & 1 pending pause during outage, got %+v", stDown)
	}

	// 5. Restart real server on the same addr and data dir -> catch-up MUST succeed!
	srvCmd = startServer()
	_ = uploader.NotifyNetworkRecovered(ctx)
	_ = syncer.NotifyNetworkRecovered(ctx)

	if n := uploader.ProcessReady(ctx); n != 1 {
		t.Fatalf("expected segment 2 caught up after restart, got %d", n)
	}
	nf, np, err = syncer.SyncPending(ctx)
	if err != nil || nf != 1 || np != 1 {
		t.Fatalf("expected frame 3 & resume caught up after restart, got nf=%d np=%d err=%v", nf, np, err)
	}

	// 6. Verify all 3 frames & both segments appear on real server with no duplicates.
	var catchupSearch struct {
		Items []contracts.FrameRecord `json:"items"`
	}
	getJSON("/v1/search?q=catchup-token-ok", &catchupSearch)
	if len(catchupSearch.Items) != 1 || catchupSearch.Items[0].FrameID != "f-e2e-3" {
		t.Fatalf("expected f-e2e-3 after catch-up, got %+v", catchupSearch.Items)
	}
	var segsRes struct {
		Items []struct {
			SegmentID    string `json:"segment_id"`
			StorageState string `json:"storage_state"`
		} `json:"items"`
	}
	getJSON("/v1/segments", &segsRes)
	if len(segsRes.Items) != 2 {
		t.Fatalf("expected 2 segments on server, got %+v", segsRes.Items)
	}
	for _, s := range segsRes.Items {
		if s.StorageState != "relayed" {
			t.Fatalf("expected segment %s relayed locally on server, got %s", s.SegmentID, s.StorageState)
		}
	}
	var statusRes struct {
		Stats struct {
			SegmentCount int `json:"segment_count"`
			FrameCount   int `json:"frame_count"`
		} `json:"stats"`
	}
	getJSON("/v1/status", &statusRes)
	if statusRes.Stats.SegmentCount != 2 || statusRes.Stats.FrameCount != 3 {
		t.Fatalf("unexpected server stats after catch-up: %+v", statusRes.Stats)
	}

	// Also verify idempotency via server MCP after restart.
	mcpSession2, err := mcpClient.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   baseURL + "/mcp",
		HTTPClient: &http.Client{Transport: testBearerRT{token: token, base: http.DefaultTransport}},
	}, nil)
	if err != nil {
		t.Fatalf("MCP reconnect failed: %v", err)
	}
	defer mcpSession2.Close()
	devRes, err := mcpSession2.CallTool(ctx, &mcp.CallToolParams{Name: "screenlog_devices"})
	if err != nil || devRes.IsError {
		t.Fatalf("MCP screenlog_devices failed: %+v err=%v", devRes, err)
	}
	fmt.Printf("REAL E2E OK: %d segments relayed, %d frames searchable via REST + MCP after outage/restart\n",
		statusRes.Stats.SegmentCount, statusRes.Stats.FrameCount)
}
