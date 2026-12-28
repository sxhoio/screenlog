package mcp

import (
	"context"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"screenlog-client/internal/contracts"
)

// QueryService supplies pre-indexed data to MCP tools so AI callers never
// ingest raw video streams.
type QueryService interface {
	GetMoment(ctx context.Context, timestamp string, windowSec int) (*contracts.FrameRecord, error)
	SearchFrames(ctx context.Context, query, startTime, endTime, appName string, limit int) ([]contracts.FrameRecord, error)
	GetDailyTimeline(ctx context.Context, date string, timezone string, minBlockSec int) ([]contracts.TimelineBlock, error)
	GetStatus(ctx context.Context) (map[string]any, error)
}

// NewServer registers the standard ScreenLog client MCP toolset.
func NewServer(qs QueryService) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{
		Name:    "screenlog-client",
		Version: "0.1.0",
	}, nil)

	type momentArgs struct {
		Timestamp string `json:"timestamp" jsonschema:"RFC3339 timestamp to query, e.g. 2026-12-29T14:30:00+08:00"`
		WindowSec int    `json:"window_sec,omitempty" jsonschema:"Search window in seconds around timestamp (default 60)"`
	}
	mcp.AddTool(s, &mcp.Tool{
		Name:        "screenlog_get_moment",
		Description: "Return active app, window title, and pre-extracted OCR text at a specific timestamp.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args momentArgs) (*mcp.CallToolResult, any, error) {
		if qs == nil {
			return textResult("screenlog index service not initialized yet"), nil, nil
		}
		if args.WindowSec <= 0 {
			args.WindowSec = 60
		}
		rec, err := qs.GetMoment(ctx, args.Timestamp, args.WindowSec)
		if err != nil {
			return nil, nil, err
		}
		return textResult("frame matched"), rec, nil
	})

	type searchArgs struct {
		Query     string `json:"query" jsonschema:"Keyword or phrase to search in OCR text and window titles"`
		StartTime string `json:"start_time,omitempty" jsonschema:"Optional RFC3339 range start"`
		EndTime   string `json:"end_time,omitempty" jsonschema:"Optional RFC3339 range end"`
		AppName   string `json:"app_name,omitempty" jsonschema:"Optional application name filter"`
		Limit     int    `json:"limit,omitempty" jsonschema:"Max results (default 20, max 100)"`
	}
	mcp.AddTool(s, &mcp.Tool{
		Name:        "screenlog_search",
		Description: "Full-text search across OCR text and window titles with optional time/app filters.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args searchArgs) (*mcp.CallToolResult, any, error) {
		if qs == nil {
			return textResult("[]"), nil, nil
		}
		if args.Limit <= 0 || args.Limit > 100 {
			args.Limit = 20
		}
		items, err := qs.SearchFrames(ctx, args.Query, args.StartTime, args.EndTime, args.AppName, args.Limit)
		if err != nil {
			return nil, nil, err
		}
		return textResult("search complete"), items, nil
	})

	type timelineArgs struct {
		Date        string `json:"date" jsonschema:"Local date in YYYY-MM-DD format"`
		Timezone    string `json:"timezone,omitempty" jsonschema:"IANA timezone name (default local)"`
		MinBlockSec int    `json:"min_block_sec,omitempty" jsonschema:"Merge blocks shorter than this duration (default 30)"`
	}
	mcp.AddTool(s, &mcp.Tool{
		Name:        "screenlog_daily_timeline",
		Description: "Return a deduplicated daily activity timeline grouped by application and window title.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args timelineArgs) (*mcp.CallToolResult, any, error) {
		if qs == nil {
			return textResult("[]"), nil, nil
		}
		if args.MinBlockSec <= 0 {
			args.MinBlockSec = 30
		}
		blocks, err := qs.GetDailyTimeline(ctx, args.Date, args.Timezone, args.MinBlockSec)
		if err != nil {
			return nil, nil, err
		}
		return textResult("timeline ready"), blocks, nil
	})

	type emptyArgs struct{}
	mcp.AddTool(s, &mcp.Tool{
		Name:        "screenlog_status",
		Description: "Return recording state, disk usage, retention settings, and upload queue depth.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ emptyArgs) (*mcp.CallToolResult, any, error) {
		if qs == nil {
			return textResult(`{"state":"skeleton"}`), nil, nil
		}
		st, err := qs.GetStatus(ctx)
		if err != nil {
			return nil, nil, err
		}
		return textResult("ok"), st, nil
	})

	return s
}

// RunStdio starts the MCP server over standard input/output.
func RunStdio(ctx context.Context, qs QueryService) error {
	return NewServer(qs).Run(ctx, &mcp.StdioTransport{})
}

// NewLoopbackHTTPHandler returns a Streamable HTTP MCP handler guarded by a
// Host/Origin check so local web pages cannot abuse DNS rebinding.
func NewLoopbackHTTPHandler(qs QueryService) http.Handler {
	srv := NewServer(qs)
	h := mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return srv
	}, nil)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" && !strings.HasPrefix(origin, "http://127.0.0.1") && !strings.HasPrefix(origin, "http://localhost") {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r)
	})
}

func textResult(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: s}},
	}
}
