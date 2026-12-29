package mcp

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"screenlog-client/internal/contracts"
	"screenlog-client/internal/index"
)

const serverVersion = "0.4.0"

// QueryService supplies pre-indexed data to MCP tools so AI callers never
// ingest raw video streams.
type QueryService interface {
	GetMoment(ctx context.Context, timestamp string, windowSec int) (*contracts.FrameRecord, error)
	SearchFrames(ctx context.Context, query, startTime, endTime, appName string, limit int) ([]contracts.FrameRecord, error)
	GetDailyTimeline(ctx context.Context, date string, timezone string, minBlockSec int) ([]contracts.TimelineBlock, error)
	GetStatus(ctx context.Context) (map[string]any, error)
}

// hitSearcher is an optional extension implemented by *index.QueryService that
// preserves duplicate-merge metadata (RepeatCount, EndTime, Rank).
type hitSearcher interface {
	SearchHits(ctx context.Context, query, startTime, endTime, appName string, limit int) ([]index.SearchHit, error)
}

// pauseReader is an optional extension implemented by *index.QueryService to
// include lock/sleep/user pause intervals alongside the daily timeline.
type pauseReader interface {
	GetPauseEvents(ctx context.Context, date, timezone string) ([]index.PauseEventRow, error)
}

// MomentOutput is the compact response for screenlog_get_moment.
type MomentOutput struct {
	Found         bool   `json:"found"`
	RequestedTime string `json:"requested_time"`
	WindowSec     int    `json:"window_sec"`
	Time          string `json:"time,omitempty"`
	OffsetSec     int    `json:"offset_sec,omitempty"`
	App           string `json:"app,omitempty"`
	Window        string `json:"window,omitempty"`
	OCRText       string `json:"ocr_text,omitempty"`
	OCRLang       string `json:"ocr_lang,omitempty"`
	Truncated     bool   `json:"truncated,omitempty"`
	SegmentID     string `json:"segment_id,omitempty"`
	FrameIndex    int    `json:"frame_index,omitempty"`
}

// SearchItem represents one deduplicated search hit with a concise snippet.
type SearchItem struct {
	Time        string `json:"time"`
	EndTime     string `json:"end_time,omitempty"`
	RepeatCount int    `json:"repeat_count,omitempty"`
	App         string `json:"app"`
	Window      string `json:"window"`
	Snippet     string `json:"snippet"`
	SegmentID   string `json:"segment_id"`
	FrameIndex  int    `json:"frame_index"`
}

// SearchOutput is the compact response for screenlog_search.
type SearchOutput struct {
	Query   string       `json:"query"`
	Total   int          `json:"total"`
	HasMore bool         `json:"has_more,omitempty"`
	Items   []SearchItem `json:"items"`
}

// AppTotal summarizes total active duration spent in one application.
type AppTotal struct {
	App         string `json:"app"`
	DurationSec int    `json:"duration_sec"`
	Duration    string `json:"duration"`
}

// TimelineItem represents one merged contiguous activity block.
type TimelineItem struct {
	Start       string `json:"start"`
	End         string `json:"end"`
	DurationSec int    `json:"duration_sec"`
	Duration    string `json:"duration"`
	App         string `json:"app"`
	Window      string `json:"window"`
	Frames      int    `json:"frames"`
	Summary     string `json:"summary,omitempty"`
}

// PauseItem represents a paused→resumed interval (lock, sleep, display_off, user, excluded_app).
type PauseItem struct {
	Start       string `json:"start"`
	End         string `json:"end"`
	DurationSec int    `json:"duration_sec,omitempty"`
	Reason      string `json:"reason"`
}

// TimelineOutput is the compact response for screenlog_daily_timeline.
type TimelineOutput struct {
	Date           string         `json:"date"`
	Timezone       string         `json:"timezone"`
	TotalActiveSec int            `json:"total_active_sec"`
	TotalActive    string         `json:"total_active"`
	BlockCount     int            `json:"block_count"`
	Truncated      bool           `json:"truncated,omitempty"`
	AppTotals      []AppTotal     `json:"app_totals"`
	Blocks         []TimelineItem `json:"blocks"`
	Pauses         []PauseItem    `json:"pauses,omitempty"`
}

// StatusOutput is the compact response for screenlog_status.
type StatusOutput struct {
	Initialized      bool   `json:"initialized"`
	DataDir          string `json:"data_dir,omitempty"`
	RetentionDays    int    `json:"retention_days,omitempty"`
	DiskCapBytes     int64  `json:"disk_cap_bytes,omitempty"`
	PayloadBytes     int64  `json:"payload_bytes,omitempty"`
	SegmentCount     int    `json:"segment_count"`
	FrameCount       int    `json:"frame_count"`
	UniqueOCRTexts   int    `json:"unique_ocr_texts"`
	PendingOCRCount  int    `json:"pending_ocr_count"`
	MergedDupFrames  int    `json:"merged_dup_frames"`
	UploadQueueDepth int    `json:"upload_queue_depth"`
	OCRMode          string `json:"ocr_mode,omitempty"`
}

// HTTPOptions configures the loopback Streamable HTTP MCP handler.
type HTTPOptions struct {
	Stateless    bool
	JSONResponse bool
	Logger       *slog.Logger
}

func boolPtr(v bool) *bool { return &v }

func readOnlyAnnotations() *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{
		ReadOnlyHint:   true,
		IdempotentHint: true,
		OpenWorldHint:  boolPtr(false),
	}
}

// NewServer registers the standard ScreenLog client MCP toolset.
// All responses are pre-deduplicated and size-bounded for AI consumption.
func NewServer(qs QueryService) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{
		Name:    "screenlog-client",
		Version: serverVersion,
	}, nil)

	type momentArgs struct {
		Timestamp string `json:"timestamp" jsonschema:"RFC3339 timestamp to query, e.g. 2026-12-29T14:30:00+08:00"`
		WindowSec int    `json:"window_sec,omitempty" jsonschema:"Search window in seconds around timestamp (default 60, max 3600)"`
		MaxChars  int    `json:"max_chars,omitempty" jsonschema:"Maximum OCR text characters returned (default 1200, max 4000)"`
	}
	mcp.AddTool(s, &mcp.Tool{
		Name:        "screenlog_get_moment",
		Description: "Ask what was on screen at a specific timestamp. Returns active app, window title, and compact deduplicated OCR text.",
		Annotations: readOnlyAnnotations(),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args momentArgs) (*mcp.CallToolResult, MomentOutput, error) {
		win := args.WindowSec
		if win <= 0 {
			win = 60
		}
		if win > 3600 {
			win = 3600
		}
		maxChars := args.MaxChars
		if maxChars <= 0 {
			maxChars = 1200
		}
		if maxChars > 4000 {
			maxChars = 4000
		}
		out := MomentOutput{
			Found:         false,
			RequestedTime: strings.TrimSpace(args.Timestamp),
			WindowSec:     win,
		}
		if qs == nil {
			return textResult("ScreenLog index is not initialized yet (no recordings found)."), out, nil
		}
		reqTime, err := time.Parse(time.RFC3339, out.RequestedTime)
		if err != nil {
			return nil, out, fmt.Errorf("invalid RFC3339 timestamp %q: %w", args.Timestamp, err)
		}
		rec, err := qs.GetMoment(ctx, out.RequestedTime, win)
		if err != nil {
			return nil, out, err
		}
		if rec == nil {
			return textResult(formatMomentText(out)), out, nil
		}
		ocrText, truncated := compactOCRText(rec.OCRText, maxChars)
		out = MomentOutput{
			Found:         true,
			RequestedTime: out.RequestedTime,
			WindowSec:     win,
			Time:          rec.CapturedAt.In(reqTime.Location()).Format(time.RFC3339),
			OffsetSec:     int(rec.CapturedAt.Sub(reqTime).Round(time.Second).Seconds()),
			App:           rec.AppName,
			Window:        rec.WindowTitle,
			OCRText:       ocrText,
			OCRLang:       rec.OCRLang,
			Truncated:     truncated,
			SegmentID:     rec.SegmentID,
			FrameIndex:    rec.FrameIndex,
		}
		return textResult(formatMomentText(out)), out, nil
	})

	type searchArgs struct {
		Query        string `json:"query" jsonschema:"Keyword or phrase to search in OCR text, app names, and window titles (supports CJK, English, and multilingual text)"`
		StartTime    string `json:"start_time,omitempty" jsonschema:"Optional RFC3339 range start"`
		EndTime      string `json:"end_time,omitempty" jsonschema:"Optional RFC3339 range end"`
		AppName      string `json:"app_name,omitempty" jsonschema:"Optional application name filter"`
		Limit        int    `json:"limit,omitempty" jsonschema:"Max deduplicated results (default 20, max 100)"`
		SnippetChars int    `json:"snippet_chars,omitempty" jsonschema:"Max characters per match snippet (default 200, max 600)"`
	}
	mcp.AddTool(s, &mcp.Tool{
		Name:        "screenlog_search",
		Description: "Full-text keyword search across OCR text and window titles with duplicate merging and compact match snippets.",
		Annotations: readOnlyAnnotations(),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args searchArgs) (*mcp.CallToolResult, SearchOutput, error) {
		limit := args.Limit
		if limit <= 0 {
			limit = 20
		}
		if limit > 100 {
			limit = 100
		}
		snipChars := args.SnippetChars
		if snipChars <= 0 {
			snipChars = 200
		}
		if snipChars > 600 {
			snipChars = 600
		}
		out := SearchOutput{
			Query: args.Query,
			Items: []SearchItem{},
		}
		if qs == nil {
			return textResult("ScreenLog index is not initialized yet (no recordings found)."), out, nil
		}

		fetchLimit := limit
		if limit < 100 {
			fetchLimit = limit + 1
		}

		var items []SearchItem
		var hasMore bool
		if hs, ok := qs.(hitSearcher); ok {
			hits, err := hs.SearchHits(ctx, args.Query, args.StartTime, args.EndTime, args.AppName, fetchLimit)
			if err != nil {
				return nil, out, err
			}
			if limit < 100 && len(hits) > limit {
				hasMore = true
				hits = hits[:limit]
			} else if limit == 100 && len(hits) == 100 {
				hasMore = true
			}
			items = make([]SearchItem, 0, len(hits))
			for _, h := range hits {
				ts := h.CapturedAt.Local().Format(time.RFC3339)
				endTime := ""
				if h.EndTime != "" {
					if et, err := time.Parse(time.RFC3339, h.EndTime); err == nil {
						endTime = et.Local().Format(time.RFC3339)
					} else {
						endTime = h.EndTime
					}
					if endTime == ts {
						endTime = ""
					}
				}
				rep := 0
				if h.RepeatCount > 1 {
					rep = h.RepeatCount
				}
				items = append(items, SearchItem{
					Time:        ts,
					EndTime:     endTime,
					RepeatCount: rep,
					App:         h.AppName,
					Window:      h.WindowTitle,
					Snippet:     extractSnippet(h.OCRText, args.Query, snipChars),
					SegmentID:   h.SegmentID,
					FrameIndex:  h.FrameIndex,
				})
			}
		} else {
			recs, err := qs.SearchFrames(ctx, args.Query, args.StartTime, args.EndTime, args.AppName, fetchLimit)
			if err != nil {
				return nil, out, err
			}
			if limit < 100 && len(recs) > limit {
				hasMore = true
				recs = recs[:limit]
			} else if limit == 100 && len(recs) == 100 {
				hasMore = true
			}
			items = make([]SearchItem, 0, len(recs))
			for _, r := range recs {
				items = append(items, SearchItem{
					Time:       r.CapturedAt.Local().Format(time.RFC3339),
					App:        r.AppName,
					Window:     r.WindowTitle,
					Snippet:    extractSnippet(r.OCRText, args.Query, snipChars),
					SegmentID:  r.SegmentID,
					FrameIndex: r.FrameIndex,
				})
			}
		}

		out.Items = items
		out.Total = len(items)
		out.HasMore = hasMore
		return textResult(formatSearchText(out)), out, nil
	})

	type timelineArgs struct {
		Date            string `json:"date" jsonschema:"Local date in YYYY-MM-DD format"`
		Timezone        string `json:"timezone,omitempty" jsonschema:"IANA timezone name, e.g. Asia/Shanghai (default local)"`
		MinBlockSec     int    `json:"min_block_sec,omitempty" jsonschema:"Merge flicker blocks shorter than this duration in seconds (default 30, max 3600)"`
		MaxBlocks       int    `json:"max_blocks,omitempty" jsonschema:"Max timeline blocks returned for token efficiency (default 80, max 200)"`
		MaxSummaryChars int    `json:"max_summary_chars,omitempty" jsonschema:"Max summary characters per block (default 160, max 500)"`
	}
	mcp.AddTool(s, &mcp.Tool{
		Name:        "screenlog_daily_timeline",
		Description: "Generate a merged, deduplicated daily activity timeline grouped by app and window title, with per-app duration totals and pause intervals.",
		Annotations: readOnlyAnnotations(),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args timelineArgs) (*mcp.CallToolResult, TimelineOutput, error) {
		minBlock := args.MinBlockSec
		if minBlock <= 0 {
			minBlock = 30
		}
		if minBlock > 3600 {
			minBlock = 3600
		}
		maxBlocks := args.MaxBlocks
		if maxBlocks <= 0 {
			maxBlocks = 80
		}
		if maxBlocks > 200 {
			maxBlocks = 200
		}
		maxSum := args.MaxSummaryChars
		if maxSum <= 0 {
			maxSum = 160
		}
		if maxSum > 500 {
			maxSum = 500
		}

		loc := time.Local
		if tz := strings.TrimSpace(args.Timezone); tz != "" {
			loaded, err := time.LoadLocation(tz)
			if err != nil {
				return nil, TimelineOutput{}, fmt.Errorf("invalid timezone %q: %w", tz, err)
			}
			loc = loaded
		}
		if qs == nil {
			empty := TimelineOutput{
				Date:        args.Date,
				Timezone:    loc.String(),
				TotalActive: "0s",
				AppTotals:   []AppTotal{},
				Blocks:      []TimelineItem{},
			}
			return textResult("ScreenLog index is not initialized yet (no recordings found)."), empty, nil
		}

		blocks, err := qs.GetDailyTimeline(ctx, args.Date, args.Timezone, minBlock)
		if err != nil {
			return nil, TimelineOutput{}, err
		}
		var pauses []index.PauseEventRow
		if pr, ok := qs.(pauseReader); ok {
			if p, pErr := pr.GetPauseEvents(ctx, args.Date, args.Timezone); pErr == nil {
				pauses = p
			}
		}
		out := buildTimelineOutput(blocks, pauses, args.Date, loc, maxBlocks, maxSum)
		return textResult(formatTimelineText(out)), out, nil
	})

	type emptyArgs struct{}
	mcp.AddTool(s, &mcp.Tool{
		Name:        "screenlog_status",
		Description: "Return compact index statistics, retention/disk cap settings, OCR mode, and upload queue depth.",
		Annotations: readOnlyAnnotations(),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ emptyArgs) (*mcp.CallToolResult, StatusOutput, error) {
		if qs == nil {
			out := StatusOutput{Initialized: false}
			return textResult(formatStatusText(out)), out, nil
		}
		raw, err := qs.GetStatus(ctx)
		if err != nil {
			return nil, StatusOutput{}, err
		}
		out := statusFromMap(raw)
		return textResult(formatStatusText(out)), out, nil
	})

	return s
}

func statusFromMap(m map[string]any) StatusOutput {
	out := StatusOutput{Initialized: true}
	if v, ok := m["data_dir"].(string); ok {
		out.DataDir = v
	}
	if v, ok := m["ocr_mode"].(string); ok {
		out.OCRMode = v
	}
	out.RetentionDays = asInt(m["retention_days"])
	out.DiskCapBytes = asInt64(m["disk_cap_bytes"])
	out.UploadQueueDepth = asInt(m["upload_queue_depth"])
	switch idx := m["index"].(type) {
	case index.Stats:
		out.SegmentCount = idx.SegmentCount
		out.FrameCount = idx.FrameCount
		out.UniqueOCRTexts = idx.UniqueOCRTexts
		out.PendingOCRCount = idx.PendingOCRCount
		out.MergedDupFrames = idx.MergedDupFrames
		out.PayloadBytes = idx.PayloadBytes
	case map[string]any:
		out.SegmentCount = asInt(idx["segment_count"])
		out.FrameCount = asInt(idx["frame_count"])
		out.UniqueOCRTexts = asInt(idx["unique_ocr_texts"])
		out.PendingOCRCount = asInt(idx["pending_ocr_count"])
		out.MergedDupFrames = asInt(idx["merged_dup_frames"])
		out.PayloadBytes = asInt64(idx["payload_bytes"])
	}
	return out
}

func asInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	default:
		return 0
	}
}

func asInt64(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case float64:
		return int64(n)
	default:
		return 0
	}
}

// RunStdio starts the MCP server over standard input/output.
// Callers must never write logs or debug output to stdout.
func RunStdio(ctx context.Context, qs QueryService) error {
	return NewServer(qs).Run(ctx, &mcp.StdioTransport{})
}

// NewLoopbackHTTPHandler returns a Streamable HTTP MCP handler guarded by
// strict Host and Origin validation so browser pages cannot abuse DNS rebinding.
func NewLoopbackHTTPHandler(qs QueryService) http.Handler {
	return NewLoopbackHTTPHandlerWithOptions(qs, HTTPOptions{})
}

// NewLoopbackHTTPHandlerWithOptions returns a loopback-guarded Streamable HTTP
// MCP handler configured with opts.
func NewLoopbackHTTPHandlerWithOptions(qs QueryService, opts HTTPOptions) http.Handler {
	srv := NewServer(qs)
	h := mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return srv
	}, &mcp.StreamableHTTPOptions{
		Stateless:    opts.Stateless,
		JSONResponse: opts.JSONResponse,
		Logger:       opts.Logger,
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "" && !isLoopbackHost(r.Host) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" && !isLoopbackOrigin(origin) {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// IsLoopbackListenAddr reports whether addr binds strictly to a loopback host
// (127.0.0.1, ::1, or localhost). Empty host, 0.0.0.0, LAN IPs, and non-local
// hostnames are rejected.
func IsLoopbackListenAddr(addr string) bool {
	host, port, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil || host == "" || port == "" {
		return false
	}
	return isLoopbackHostname(host)
}

func isLoopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	return isLoopbackHostname(host)
}

func isLoopbackOrigin(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	return isLoopbackHostname(u.Hostname())
}

func isLoopbackHostname(host string) bool {
	host = strings.Trim(strings.TrimSpace(host), "[]")
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func textResult(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: s}},
	}
}
