package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"screenlog-client/internal/config"
	"screenlog-client/internal/contracts"
	"screenlog-client/internal/index"
)

func seedTestDB(t *testing.T) (string, config.Config, time.Time) {
	t.Helper()
	dataDir := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.DataDir = dataDir
	cfg.RetentionDays = 30
	cfg.MaxDiskBytes = 500 * 1024 * 1024
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	db, err := index.Open(context.Background(), cfg.DBPath())
	if err != nil {
		t.Fatalf("index.Open: %v", err)
	}
	defer db.Close()

	// Use UTC 2026-12-29 so dates are deterministic across machines.
	base := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	longOCR := strings.Join([]string{
		"Sidebar Header",
		"Sidebar Header",
		"func StartMCPServer() error {",
		"    // 实现 ScreenLog 客户端 MCP 服务器，支持 stdio 与仅 127.0.0.1 的 HTTP",
		strings.Repeat("日志填充行 extra padding line for truncation test ", 40),
		"}",
	}, "\n")

	seg := index.SegmentRow{
		SegmentID:      "seg-mcp-1",
		DeviceID:       "dev-test",
		StartTSMs:      base.UnixMilli(),
		EndTSMs:        base.Add(2 * time.Hour).UnixMilli(),
		Codec:          "hevc_hvc1",
		FrameCount:     7,
		LocalPath:      filepath.Join(cfg.SegmentsDir(), "seg-mcp-1.mp4"),
		PlaintextBytes: 123456,
	}
	frames := []index.FrameRow{
		{
			FrameID:     "f-1",
			FrameIndex:  0,
			TSMs:        base.UnixMilli(),
			AppName:     "VS Code",
			AppBundleID: "com.microsoft.VSCode",
			WindowTitle: "server.go — screenlog",
			DHash:       0xdeadbeef,
			OCREngine:   "apple_vision_accurate",
			OCRLang:     "mul:han+latin",
			OCRText:     longOCR,
			OCRStatus:   "done",
		},
		{
			FrameID:     "f-2",
			FrameIndex:  1,
			TSMs:        base.Add(2 * time.Minute).UnixMilli(),
			AppName:     "VS Code",
			WindowTitle: "server.go — screenlog",
			OCREngine:   "apple_vision_accurate",
			OCRText:     "编写单元测试\n验证 stdio 与 HTTP 客户端",
			OCRStatus:   "done",
		},
		// Consecutive duplicate text under same app/window (whitespace/case jitter) -> merges with f-2!
		{
			FrameID:     "f-3",
			FrameIndex:  2,
			TSMs:        base.Add(3 * time.Minute).UnixMilli(),
			AppName:     "VS Code",
			WindowTitle: "server.go — screenlog",
			OCREngine:   "apple_vision_accurate",
			OCRText:     "  编写单元测试 \n 验证 STDIO 与 http 客户端  ",
			OCRStatus:   "done",
		},
		// Short flicker under same app (1s) -> should fold nicely into timeline.
		{
			FrameID:     "f-4",
			FrameIndex:  3,
			TSMs:        base.Add(3*time.Minute + 20*time.Second).UnixMilli(),
			AppName:     "VS Code",
			WindowTitle: "format.go — screenlog",
			OCREngine:   "apple_vision_accurate",
			OCRText:     "extractSnippet compactOCRText",
			OCRStatus:   "done",
		},
		// After lock pause -> Safari session.
		{
			FrameID:     "f-5",
			FrameIndex:  4,
			TSMs:        base.Add(30 * time.Minute).UnixMilli(),
			AppName:     "Safari",
			WindowTitle: "MCP Specification",
			OCREngine:   "apple_vision_accurate",
			OCRText:     "Streamable HTTP transport\nDNS rebinding protection 127.0.0.1",
			OCRStatus:   "done",
		},
		{
			FrameID:     "f-6",
			FrameIndex:  5,
			TSMs:        base.Add(35 * time.Minute).UnixMilli(),
			AppName:     "Safari",
			WindowTitle: "MCP Specification",
			OCREngine:   "apple_vision_accurate",
			OCRText:     "MCP tool annotations readOnlyHint\n屏幕回溯 关键词搜索",
			OCRStatus:   "done",
		},
		{
			FrameID:     "f-7",
			FrameIndex:  6,
			TSMs:        base.Add(40 * time.Minute).UnixMilli(),
			AppName:     "Terminal",
			WindowTitle: "zsh — screenlog",
			OCREngine:   "apple_vision_accurate",
			OCRText:     "go test -v ./internal/mcp\n关键词搜索 返回精简内容",
			OCRStatus:   "done",
		},
	}

	if err := index.SaveSegmentWithFrames(context.Background(), db, seg, frames); err != nil {
		t.Fatalf("SaveSegmentWithFrames: %v", err)
	}
	if err := index.RecordPauseEvent(context.Background(), db, base.Add(10*time.Minute).UnixMilli(), "paused", "lock"); err != nil {
		t.Fatalf("RecordPauseEvent paused: %v", err)
	}
	if err := index.RecordPauseEvent(context.Background(), db, base.Add(25*time.Minute).UnixMilli(), "resumed", "lock"); err != nil {
		t.Fatalf("RecordPauseEvent resumed: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO upload_queue(segment_id, backend, status, updated_at_ms) VALUES ('seg-mcp-1', 's3', 'pending', ?)`, base.UnixMilli()); err != nil {
		t.Fatalf("insert upload_queue: %v", err)
	}

	return dataDir, cfg, base
}

func firstText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if res == nil || len(res.Content) == 0 {
		t.Fatalf("empty CallToolResult: %+v", res)
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("expected TextContent, got %T", res.Content[0])
	}
	return tc.Text
}

func decodeStructured[T any](t *testing.T, res *mcp.CallToolResult) T {
	t.Helper()
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshal StructuredContent: %v", err)
	}
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal StructuredContent %s: %v", string(raw), err)
	}
	return out
}

func verifyAllTools(t *testing.T, ctx context.Context, session *mcp.ClientSession, base time.Time) {
	t.Helper()

	toolsResp, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	names := make(map[string]*mcp.Tool)
	for _, tl := range toolsResp.Tools {
		names[tl.Name] = tl
	}
	for _, want := range []string{"screenlog_get_moment", "screenlog_search", "screenlog_daily_timeline", "screenlog_status"} {
		tl, ok := names[want]
		if !ok {
			t.Fatalf("missing tool %q in %+v", want, names)
		}
		if tl.Annotations == nil || !tl.Annotations.ReadOnlyHint {
			t.Fatalf("expected ReadOnlyHint=true on %q", want)
		}
	}

	// 1. Moment hit + truncation + duplicate line removal.
	momRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "screenlog_get_moment",
		Arguments: map[string]any{
			"timestamp":  base.Add(5 * time.Second).Format(time.RFC3339),
			"window_sec": 30,
			"max_chars":  220,
		},
	})
	if err != nil {
		t.Fatalf("get_moment failed: %v", err)
	}
	mom := decodeStructured[MomentOutput](t, momRes)
	if !mom.Found || mom.App != "VS Code" || !mom.Truncated || mom.OffsetSec != -5 {
		t.Fatalf("unexpected moment output: %+v", mom)
	}
	if strings.Count(mom.OCRText, "Sidebar Header") != 1 {
		t.Fatalf("expected duplicate 'Sidebar Header' collapsed, got %q", mom.OCRText)
	}
	momText := firstText(t, momRes)
	if !strings.Contains(momText, "VS Code") || !strings.Contains(momText, "[truncated]") || len([]rune(momText)) > 400 {
		t.Fatalf("moment text not concise: %q", momText)
	}

	// 2. Moment miss.
	missRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "screenlog_get_moment",
		Arguments: map[string]any{
			"timestamp":  base.Add(-3 * time.Hour).Format(time.RFC3339),
			"window_sec": 60,
		},
	})
	if err != nil {
		t.Fatalf("get_moment miss failed: %v", err)
	}
	miss := decodeStructured[MomentOutput](t, missRes)
	if miss.Found || !strings.Contains(firstText(t, missRes), "No recorded screen activity") {
		t.Fatalf("unexpected miss output: %+v %q", miss, firstText(t, missRes))
	}

	// 3. Search CJK with duplicate merging.
	srchRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "screenlog_search",
		Arguments: map[string]any{
			"query": "单元测试",
			"limit": 10,
		},
	})
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	srch := decodeStructured[SearchOutput](t, srchRes)
	if srch.Total != 1 || srch.HasMore || len(srch.Items) != 1 {
		t.Fatalf("expected 1 merged hit for 单元测试, got %+v", srch)
	}
	if srch.Items[0].RepeatCount != 2 || srch.Items[0].EndTime == "" {
		t.Fatalf("expected repeat_count=2 and end_time set, got %+v", srch.Items[0])
	}
	if !strings.Contains(firstText(t, srchRes), "(×2)") {
		t.Fatalf("expected (×2) in search text: %q", firstText(t, srchRes))
	}

	// 4. Search with app filter + has_more detection.
	moreRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "screenlog_search",
		Arguments: map[string]any{
			"query":         "关键词搜索",
			"limit":         1,
			"snippet_chars": 80,
		},
	})
	if err != nil {
		t.Fatalf("search has_more failed: %v", err)
	}
	more := decodeStructured[SearchOutput](t, moreRes)
	if more.Total != 1 || !more.HasMore {
		t.Fatalf("expected total=1 has_more=true, got %+v", more)
	}
	if !strings.Contains(firstText(t, moreRes), "1+") {
		t.Fatalf("expected 1+ in search text: %q", firstText(t, moreRes))
	}

	// 5. Search with snippet centered on keyword inside long OCR text.
	snipRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "screenlog_search",
		Arguments: map[string]any{
			"query":         "127.0.0.1",
			"app_name":      "safari",
			"snippet_chars": 100,
		},
	})
	if err != nil {
		t.Fatalf("search snippet failed: %v", err)
	}
	snip := decodeStructured[SearchOutput](t, snipRes)
	if snip.Total != 1 || !strings.Contains(snip.Items[0].Snippet, "127.0.0.1") {
		t.Fatalf("unexpected snippet result: %+v", snip)
	}

	// 6. Daily timeline (deduplicated blocks, app totals, pause interval).
	tlRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "screenlog_daily_timeline",
		Arguments: map[string]any{
			"date":              "2026-12-29",
			"timezone":          "UTC",
			"min_block_sec":     30,
			"max_summary_chars": 120,
		},
	})
	if err != nil {
		t.Fatalf("timeline failed: %v", err)
	}
	tl := decodeStructured[TimelineOutput](t, tlRes)
	if tl.Date != "2026-12-29" || tl.Timezone != "UTC" || tl.BlockCount < 3 {
		t.Fatalf("unexpected timeline: %+v", tl)
	}
	if len(tl.AppTotals) != 3 {
		t.Fatalf("expected 3 app totals, got %+v", tl.AppTotals)
	}
	if len(tl.Pauses) != 1 || tl.Pauses[0].Reason != "lock" || tl.Pauses[0].DurationSec != 900 {
		t.Fatalf("expected 1 lock pause of 900s, got %+v", tl.Pauses)
	}
	tlText := firstText(t, tlRes)
	if !strings.Contains(tlText, "[paused: lock]") || !strings.Contains(tlText, "By app:") {
		t.Fatalf("timeline text missing pause or app totals:\n%s", tlText)
	}
	if strings.Count(tlText, "编写单元测试") > 1 {
		t.Fatalf("expected duplicate lines collapsed in timeline:\n%s", tlText)
	}

	// 7. Status (stats + upload_queue_depth).
	stRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "screenlog_status",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatalf("status failed: %v", err)
	}
	st := decodeStructured[StatusOutput](t, stRes)
	if !st.Initialized || st.SegmentCount != 1 || st.FrameCount != 7 || st.MergedDupFrames != 1 || st.UploadQueueDepth != 1 {
		t.Fatalf("unexpected status: %+v", st)
	}
}

func TestHelpersAndSecurityGuards(t *testing.T) {
	// Loopback listen address checks.
	allowed := []string{"127.0.0.1:47890", "127.0.0.1:0", "[::1]:47890", "localhost:47890"}
	for _, addr := range allowed {
		if !IsLoopbackListenAddr(addr) {
			t.Fatalf("expected %q to be allowed loopback", addr)
		}
	}
	rejected := []string{"", ":47890", "0.0.0.0:47890", "[::]:47890", "192.168.1.10:47890", "example.com:47890", "127.0.0.1.evil.com:47890", "localhost.evil.com:47890"}
	for _, addr := range rejected {
		if IsLoopbackListenAddr(addr) {
			t.Fatalf("expected %q to be rejected as non-loopback", addr)
		}
	}

	// HTTP Host/Origin guard checks.
	h := NewLoopbackHTTPHandler(nil)
	badOrigins := []string{
		"https://evil.example",
		"http://127.0.0.1.evil.example",
		"http://localhost.evil.example:47890",
		"file:///tmp/x.html",
		"null",
	}
	for _, origin := range badOrigins {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:47890/mcp", strings.NewReader(`{}`))
		req.Header.Set("Origin", origin)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("origin %q expected 403, got %d", origin, rec.Code)
		}
	}
	badHosts := []string{"evil.example", "evil.example:47890", "127.0.0.1.evil.example:47890"}
	for _, host := range badHosts {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:47890/mcp", strings.NewReader(`{}`))
		req.Host = host
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("host %q expected 403, got %d", host, rec.Code)
		}
	}

	// Snippet & duration & timeline compaction helpers.
	snip := extractSnippet(strings.Repeat("无关前缀文字 ", 30)+"核心关键词屏幕回溯"+strings.Repeat(" 无关后缀文字", 30), "屏幕回溯", 60)
	if !strings.Contains(snip, "屏幕回溯") || !strings.HasPrefix(snip, "…") || !strings.HasSuffix(snip, "…") {
		t.Fatalf("unexpected snippet: %q", snip)
	}
	if got := formatDuration(45); got != "45s" {
		t.Fatalf("formatDuration(45)=%q", got)
	}
	if got := formatDuration(135); got != "2m15s" {
		t.Fatalf("formatDuration(135)=%q", got)
	}
	if got := formatDuration(5400); got != "1h30m" {
		t.Fatalf("formatDuration(5400)=%q", got)
	}
}

func TestUninitializedNilQueryService(t *testing.T) {
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	srv := NewServer(nil)
	sSess, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("srv.Connect: %v", err)
	}
	defer sSess.Close()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	cSess, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	defer cSess.Close()

	for _, name := range []string{"screenlog_get_moment", "screenlog_search", "screenlog_daily_timeline", "screenlog_status"} {
		args := map[string]any{}
		switch name {
		case "screenlog_get_moment":
			args["timestamp"] = "2026-12-29T10:00:00Z"
		case "screenlog_search":
			args["query"] = "test"
		case "screenlog_daily_timeline":
			args["date"] = "2026-12-29"
		}
		res, err := cSess.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("CallTool(%s) with nil qs failed: %v", name, err)
		}
		if !strings.Contains(firstText(t, res), "not initialized") {
			t.Fatalf("expected uninitialized message for %s, got %q", name, firstText(t, res))
		}
	}
}

func TestHTTPStreamableBothModes(t *testing.T) {
	_, cfg, base := seedTestDB(t)
	db, err := index.OpenReadOnly(context.Background(), cfg.DBPath())
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer db.Close()
	qs := index.NewQueryService(db, cfg)

	for _, tc := range []struct {
		name string
		opts HTTPOptions
	}{
		{"sessionful-sse", HTTPOptions{Stateless: false, JSONResponse: false}},
		{"stateless-json", HTTPOptions{Stateless: true, JSONResponse: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			httpSrv := httptest.NewServer(NewLoopbackHTTPHandlerWithOptions(qs, tc.opts))
			defer httpSrv.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			client := mcp.NewClient(&mcp.Implementation{Name: "test-http-client", Version: "1.0.0"}, nil)
			session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
				Endpoint:             httpSrv.URL,
				DisableStandaloneSSE: tc.opts.Stateless,
			}, nil)
			if err != nil {
				t.Fatalf("Connect(%s): %v", tc.name, err)
			}
			defer session.Close()

			verifyAllTools(t, ctx, session, base)
		})
	}
}

func TestRealBinaryStdioAndHTTP(t *testing.T) {
	dataDir, _, base := seedTestDB(t)

	binName := "screenlog-client"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binPath := filepath.Join(t.TempDir(), binName)
	build := exec.Command("go", "build", "-ldflags=-s -w", "-o", binPath, "../../cmd/screenlog-client")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, string(out))
	}

	// 1. Refuse non-loopback bind on mcp-http.
	bad := exec.Command(binPath, "mcp-http", "--addr", "0.0.0.0:47890", "--data-dir", dataDir)
	if out, err := bad.CombinedOutput(); err == nil {
		t.Fatalf("expected mcp-http to refuse 0.0.0.0:47890, got success: %s", string(out))
	}

	// 2. Real stdio MCP client calling compiled binary subprocess.
	t.Run("stdio", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		client := mcp.NewClient(&mcp.Implementation{Name: "real-stdio-client", Version: "1.0.0"}, nil)
		cmd := exec.CommandContext(ctx, binPath, "mcp-stdio", "--data-dir", dataDir)
		session, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
		if err != nil {
			t.Fatalf("stdio Connect: %v", err)
		}
		defer session.Close()

		verifyAllTools(t, ctx, session, base)
	})

	// 3. Real Streamable HTTP MCP client calling compiled mcp-http binary subprocess.
	t.Run("http", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		cmd := exec.CommandContext(ctx, binPath, "mcp-http", "--addr", "127.0.0.1:0", "--data-dir", dataDir)
		stderr, err := cmd.StderrPipe()
		if err != nil {
			t.Fatalf("StderrPipe: %v", err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatalf("cmd.Start: %v", err)
		}
		defer func() {
			if runtime.GOOS == "windows" {
				_ = cmd.Process.Kill()
			} else {
				_ = cmd.Process.Signal(os.Interrupt)
			}
			_ = cmd.Wait()
		}()

		var endpoint string
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			line := sc.Text()
			if idx := strings.Index(line, "http://127.0.0.1:"); idx >= 0 {
				rest := line[idx:]
				fields := strings.Fields(rest)
				endpoint = fields[0]
				break
			}
		}
		if endpoint == "" {
			t.Fatalf("failed to parse listening endpoint from mcp-http stderr")
		}

		// Verify /healthz on loopback.
		baseURL := strings.TrimSuffix(endpoint, "/mcp")
		resp, err := http.Get(baseURL + "/healthz")
		if err != nil {
			t.Fatalf("GET /healthz: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected /healthz 200, got %d", resp.StatusCode)
		}

		client := mcp.NewClient(&mcp.Implementation{Name: "real-http-client", Version: "1.0.0"}, nil)
		session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: endpoint}, nil)
		if err != nil {
			t.Fatalf("http Connect(%s): %v", endpoint, err)
		}
		defer session.Close()

		verifyAllTools(t, ctx, session, base)
		t.Logf("verified real mcp-http subprocess at %s", endpoint)
	})
}

func TestTimelineMaxBlocksCompaction(t *testing.T) {
	loc := time.UTC
	base := time.Date(2026, 12, 29, 8, 0, 0, 0, loc)

	// Generate 10 distinct blocks across 2 apps and cap at 4.
	input := make([]contracts.TimelineBlock, 0, 10)
	for i := 0; i < 10; i++ {
		app := "VS Code"
		if i%2 == 1 {
			app = "Safari"
		}
		dur := 60 + i*30
		st := base.Add(time.Duration(i*10) * time.Minute)
		input = append(input, contracts.TimelineBlock{
			StartTime:   st,
			EndTime:     st.Add(time.Duration(dur) * time.Second),
			DurationSec: dur,
			AppName:     app,
			WindowTitle: fmt.Sprintf("win-%d", i),
			FrameCount:  2,
			SummaryText: fmt.Sprintf("line %d\nline %d", i, i),
		})
	}
	out := buildTimelineOutput(input, nil, "2026-12-29", loc, 4, 80)
	if !out.Truncated || len(out.Blocks) != 4 {
		t.Fatalf("expected truncated=true len=4, got truncated=%v len=%d", out.Truncated, len(out.Blocks))
	}
	// Longest blocks are preserved in chronological order (win-6..win-9).
	if out.Blocks[0].Window != "win-6" || out.Blocks[3].Window != "win-9" {
		t.Fatalf("expected chronological longest blocks win-6..win-9, got %+v", out.Blocks)
	}
}
