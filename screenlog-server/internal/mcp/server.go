package mcp

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"screenlog-server/internal/contracts"
	"screenlog-server/internal/store"
)

const serverVersion = "0.2.0"

// QueryService supplies pre-indexed multi-device activity data to MCP callers.
// Available when clients sync searchable OCR metadata or run cloud OCR.
type QueryService interface {
	GetMoment(ctx context.Context, deviceID, timestamp string, windowSec int) (*contracts.FrameRecord, error)
	SearchFrames(ctx context.Context, deviceID, query, startTime, endTime, appName string, limit int) ([]contracts.FrameRecord, error)
	GetDailyTimeline(ctx context.Context, deviceID, date, timezone string, minBlockSec int) ([]contracts.TimelineBlock, error)
}

type pauseProvider interface {
	GetPauseEvents(ctx context.Context, deviceID, date, timezone string) ([]store.PauseEventRow, error)
}

type deviceProvider interface {
	ListDevices(ctx context.Context) ([]contracts.DeviceInfo, error)
}

type statusProvider interface {
	GetServerStatus(ctx context.Context) (map[string]any, error)
}

func boolPtr(v bool) *bool { return &v }

func readOnlyAnnotations() *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{
		ReadOnlyHint:   true,
		IdempotentHint: true,
		OpenWorldHint:  boolPtr(false),
	}
}

// NewServer constructs the server-side MCP tool registry with compact,
// AI-friendly outputs.
func NewServer(qs QueryService) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{
		Name:    "screenlog-server",
		Version: serverVersion,
	}, nil)

	type momentArgs struct {
		DeviceID  string `json:"device_id,omitempty" jsonschema:"Optional device ID filter"`
		Timestamp string `json:"timestamp" jsonschema:"RFC3339 timestamp to query"`
		WindowSec int    `json:"window_sec,omitempty" jsonschema:"Search window in seconds (default 60, max 3600)"`
		MaxChars  int    `json:"max_chars,omitempty" jsonschema:"Max OCR text chars returned (default 1200, max 4000)"`
	}
	mcp.AddTool(s, &mcp.Tool{
		Name:        "screenlog_get_moment",
		Description: "Return synced app, window title, and compact deduplicated OCR text at a specific timestamp across devices.",
		Annotations: readOnlyAnnotations(),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args momentArgs) (*mcp.CallToolResult, any, error) {
		if qs == nil {
			return textResult("server query backend not configured"), map[string]any{"found": false}, nil
		}
		win := clamp(args.WindowSec, 60, 1, 3600)
		maxChars := clamp(args.MaxChars, 1200, 100, 4000)
		rec, err := qs.GetMoment(ctx, args.DeviceID, args.Timestamp, win)
		if err != nil {
			return nil, nil, err
		}
		if rec == nil {
			return textResult(fmt.Sprintf("No synced screen activity within ±%ds of %s.", win, args.Timestamp)), map[string]any{"found": false, "requested_time": args.Timestamp, "window_sec": win}, nil
		}
		ocrText, truncated := truncateRunes(store.MergeDuplicateLines(rec.OCRText), maxChars)
		summary := fmt.Sprintf("%s [%s] | %s — %s\n%s",
			rec.CapturedAt.Format(time.RFC3339), nonEmpty(rec.DeviceID, "device"),
			nonEmpty(rec.AppName, "(unknown)"), rec.WindowTitle, ocrText)
		return textResult(summary), map[string]any{
			"found":       true,
			"device_id":   rec.DeviceID,
			"time":        rec.CapturedAt.Format(time.RFC3339),
			"app":         rec.AppName,
			"window":      rec.WindowTitle,
			"ocr_text":    ocrText,
			"truncated":   truncated,
			"segment_id":  rec.SegmentID,
			"frame_index": rec.FrameIndex,
		}, nil
	})

	type searchArgs struct {
		DeviceID     string `json:"device_id,omitempty" jsonschema:"Optional device ID filter"`
		Query        string `json:"query" jsonschema:"Keyword or phrase to search (supports CJK, English, multilingual)"`
		StartTime    string `json:"start_time,omitempty" jsonschema:"Optional RFC3339 start"`
		EndTime      string `json:"end_time,omitempty" jsonschema:"Optional RFC3339 end"`
		AppName      string `json:"app_name,omitempty" jsonschema:"Optional app filter"`
		Limit        int    `json:"limit,omitempty" jsonschema:"Max results (default 20, max 100)"`
		SnippetChars int    `json:"snippet_chars,omitempty" jsonschema:"Max snippet chars (default 200, max 600)"`
	}
	mcp.AddTool(s, &mcp.Tool{
		Name:        "screenlog_search",
		Description: "Full-text search synced OCR records across devices with compact match snippets.",
		Annotations: readOnlyAnnotations(),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args searchArgs) (*mcp.CallToolResult, any, error) {
		if qs == nil {
			return textResult("server query backend not configured"), map[string]any{"query": args.Query, "items": []any{}}, nil
		}
		limit := clamp(args.Limit, 20, 1, 100)
		snipLen := clamp(args.SnippetChars, 200, 60, 600)
		items, err := qs.SearchFrames(ctx, args.DeviceID, args.Query, args.StartTime, args.EndTime, args.AppName, limit)
		if err != nil {
			return nil, nil, err
		}
		if len(items) == 0 {
			return textResult(fmt.Sprintf("No matches found for %q.", args.Query)), map[string]any{"query": args.Query, "total": 0, "items": []any{}}, nil
		}
		type itemOut struct {
			DeviceID   string `json:"device_id"`
			Time       string `json:"time"`
			App        string `json:"app"`
			Window     string `json:"window"`
			Snippet    string `json:"snippet"`
			SegmentID  string `json:"segment_id"`
			FrameIndex int    `json:"frame_index"`
		}
		outs := make([]itemOut, 0, len(items))
		var b strings.Builder
		fmt.Fprintf(&b, "Found %d match(es) for %q:\n", len(items), args.Query)
		for i, r := range items {
			snip := extractSnippet(r.OCRText, args.Query, snipLen)
			outs = append(outs, itemOut{
				DeviceID:   r.DeviceID,
				Time:       r.CapturedAt.Format(time.RFC3339),
				App:        r.AppName,
				Window:     r.WindowTitle,
				Snippet:    snip,
				SegmentID:  r.SegmentID,
				FrameIndex: r.FrameIndex,
			})
			fmt.Fprintf(&b, "%d. %s [%s | %s — %s] %s\n",
				i+1, r.CapturedAt.Format(time.RFC3339), nonEmpty(r.DeviceID, "device"),
				nonEmpty(r.AppName, "(unknown)"), r.WindowTitle, snip)
		}
		return textResult(strings.TrimSpace(b.String())), map[string]any{
			"query": args.Query,
			"total": len(outs),
			"items": outs,
		}, nil
	})

	type timelineArgs struct {
		DeviceID        string `json:"device_id,omitempty" jsonschema:"Optional device ID filter"`
		Date            string `json:"date" jsonschema:"Date in YYYY-MM-DD format"`
		Timezone        string `json:"timezone,omitempty" jsonschema:"IANA timezone (default Local)"`
		MinBlockSec     int    `json:"min_block_sec,omitempty" jsonschema:"Minimum merged block duration (default 30)"`
		MaxSummaryChars int    `json:"max_summary_chars,omitempty" jsonschema:"Max summary chars per block (default 160)"`
	}
	mcp.AddTool(s, &mcp.Tool{
		Name:        "screenlog_daily_timeline",
		Description: "Return a deduplicated daily activity timeline for synced devices with per-app totals.",
		Annotations: readOnlyAnnotations(),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args timelineArgs) (*mcp.CallToolResult, any, error) {
		if qs == nil {
			return textResult("server query backend not configured"), map[string]any{"date": args.Date, "blocks": []any{}}, nil
		}
		minBlock := clamp(args.MinBlockSec, 30, 1, 3600)
		maxSum := clamp(args.MaxSummaryChars, 160, 40, 500)
		blocks, err := qs.GetDailyTimeline(ctx, args.DeviceID, args.Date, args.Timezone, minBlock)
		if err != nil {
			return nil, nil, err
		}
		appTotals := map[string]int{}
		totalSec := 0
		for _, blk := range blocks {
			totalSec += blk.DurationSec
			appTotals[nonEmpty(blk.AppName, "(unknown)")] += blk.DurationSec
		}
		type appSum struct {
			App         string `json:"app"`
			DurationSec int    `json:"duration_sec"`
		}
		totals := make([]appSum, 0, len(appTotals))
		for k, v := range appTotals {
			totals = append(totals, appSum{App: k, DurationSec: v})
		}
		sort.Slice(totals, func(i, j int) bool { return totals[i].DurationSec > totals[j].DurationSec })

		var b strings.Builder
		fmt.Fprintf(&b, "Timeline %s — active %ds, %d block(s)", args.Date, totalSec, len(blocks))
		for _, blk := range blocks {
			sum, _ := truncateRunes(strings.Join(strings.Fields(blk.SummaryText), " "), maxSum)
			fmt.Fprintf(&b, "\n- %s–%s (%ds) %s — %s | %s",
				blk.StartTime.Format("15:04:05"), blk.EndTime.Format("15:04:05"),
				blk.DurationSec, nonEmpty(blk.AppName, "(unknown)"), blk.WindowTitle, sum)
		}
		var pauses []store.PauseEventRow
		if pp, ok := qs.(pauseProvider); ok {
			pauses, _ = pp.GetPauseEvents(ctx, args.DeviceID, args.Date, args.Timezone)
		}
		return textResult(b.String()), map[string]any{
			"date":             args.Date,
			"device_id":        args.DeviceID,
			"total_active_sec": totalSec,
			"app_totals":       totals,
			"blocks":           blocks,
			"pause_events":     len(pauses),
		}, nil
	})

	type emptyArgs struct{}
	mcp.AddTool(s, &mcp.Tool{
		Name:        "screenlog_devices",
		Description: "List registered client devices with synced segment and frame counts.",
		Annotations: readOnlyAnnotations(),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ emptyArgs) (*mcp.CallToolResult, any, error) {
		dp, ok := qs.(deviceProvider)
		if !ok || qs == nil {
			return textResult("[]"), map[string]any{"devices": []any{}}, nil
		}
		devs, err := dp.ListDevices(ctx)
		if err != nil {
			return nil, nil, err
		}
		var b strings.Builder
		fmt.Fprintf(&b, "%d device(s) registered", len(devs))
		for _, d := range devs {
			fmt.Fprintf(&b, "\n- %s (%s): %d segments, %d frames, last seen %s",
				d.DeviceID, d.Platform, d.SegmentCount, d.FrameCount, d.LastSeenAt)
		}
		return textResult(b.String()), map[string]any{"devices": devs}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "screenlog_status",
		Description: "Return server storage usage, retention settings, OCR/relay mode, and index counts.",
		Annotations: readOnlyAnnotations(),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ emptyArgs) (*mcp.CallToolResult, any, error) {
		sp, ok := qs.(statusProvider)
		if !ok || qs == nil {
			return textResult("server status unavailable"), map[string]any{}, nil
		}
		st, err := sp.GetServerStatus(ctx)
		if err != nil {
			return nil, nil, err
		}
		return textResult("screenlog-server ready"), st, nil
	})

	return s
}

// NewHTTPHandler returns the Streamable HTTP handler. Callers MUST wrap this
// with Bearer token authentication middleware.
func NewHTTPHandler(qs QueryService) http.Handler {
	srv := NewServer(qs)
	return mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return srv
	}, &mcp.StreamableHTTPOptions{
		Stateless:    false,
		JSONResponse: false,
	})
}

func textResult(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: s}},
	}
}

func clamp(v, def, minV, maxV int) int {
	if v <= 0 {
		v = def
	}
	if v < minV {
		return minV
	}
	if v > maxV {
		return maxV
	}
	return v
}

func truncateRunes(s string, maxRunes int) (string, bool) {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s, false
	}
	r := []rune(s)
	return strings.TrimSpace(string(r[:maxRunes])) + "…", true
}

func extractSnippet(text, query string, maxRunes int) string {
	cleaned := strings.Join(strings.Fields(store.MergeDuplicateLines(text)), " ")
	if cleaned == "" {
		return ""
	}
	runes := []rune(cleaned)
	if len(runes) <= maxRunes {
		return cleaned
	}
	lower := strings.ToLower(cleaned)
	pos := -1
	for _, term := range append([]string{strings.ToLower(strings.TrimSpace(query))}, strings.Fields(strings.ToLower(query))...) {
		if term == "" {
			continue
		}
		if idx := strings.Index(lower, term); idx >= 0 {
			pos = utf8.RuneCountInString(lower[:idx])
			break
		}
	}
	if pos < 0 {
		return string(runes[:maxRunes]) + "…"
	}
	start := max(0, pos-maxRunes/3)
	end := min(len(runes), start+maxRunes)
	if end-start < maxRunes {
		start = max(0, end-maxRunes)
	}
	pre, suf := "", ""
	if start > 0 {
		pre = "…"
	}
	if end < len(runes) {
		suf = "…"
	}
	return pre + strings.TrimSpace(string(runes[start:end])) + suf
}

func nonEmpty(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}
