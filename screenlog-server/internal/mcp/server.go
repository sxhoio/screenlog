package mcp

import (
	"context"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"screenlog-server/internal/contracts"
)

// QueryService supplies pre-indexed multi-device activity data to MCP callers.
// Note: available only when client syncs searchable metadata/OCR to server.
type QueryService interface {
	GetMoment(ctx context.Context, deviceID, timestamp string, windowSec int) (*contracts.FrameRecord, error)
	SearchFrames(ctx context.Context, deviceID, query, startTime, endTime, appName string, limit int) ([]contracts.FrameRecord, error)
	GetDailyTimeline(ctx context.Context, deviceID, date, timezone string, minBlockSec int) ([]contracts.TimelineBlock, error)
}

// NewServer constructs the server-side MCP tool registry.
func NewServer(qs QueryService) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{
		Name:    "screenlog-server",
		Version: "0.1.0",
	}, nil)

	type momentArgs struct {
		DeviceID  string `json:"device_id,omitempty" jsonschema:"Optional device ID filter"`
		Timestamp string `json:"timestamp" jsonschema:"RFC3339 timestamp to query"`
		WindowSec int    `json:"window_sec,omitempty" jsonschema:"Window in seconds (default 60)"`
	}
	mcp.AddTool(s, &mcp.Tool{
		Name:        "screenlog_get_moment",
		Description: "Return synced app, window title, and OCR text at a specific timestamp.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args momentArgs) (*mcp.CallToolResult, any, error) {
		if qs == nil {
			return textResult("server query backend not configured"), nil, nil
		}
		if args.WindowSec <= 0 {
			args.WindowSec = 60
		}
		rec, err := qs.GetMoment(ctx, args.DeviceID, args.Timestamp, args.WindowSec)
		if err != nil {
			return nil, nil, err
		}
		return textResult("frame matched"), rec, nil
	})

	type searchArgs struct {
		DeviceID  string `json:"device_id,omitempty" jsonschema:"Optional device ID filter"`
		Query     string `json:"query" jsonschema:"Keyword or phrase to search"`
		StartTime string `json:"start_time,omitempty" jsonschema:"Optional RFC3339 start"`
		EndTime   string `json:"end_time,omitempty" jsonschema:"Optional RFC3339 end"`
		AppName   string `json:"app_name,omitempty" jsonschema:"Optional app filter"`
		Limit     int    `json:"limit,omitempty" jsonschema:"Max results (default 20, max 100)"`
	}
	mcp.AddTool(s, &mcp.Tool{
		Name:        "screenlog_search",
		Description: "Search synced OCR records across devices.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args searchArgs) (*mcp.CallToolResult, any, error) {
		if qs == nil {
			return textResult("[]"), nil, nil
		}
		if args.Limit <= 0 || args.Limit > 100 {
			args.Limit = 20
		}
		items, err := qs.SearchFrames(ctx, args.DeviceID, args.Query, args.StartTime, args.EndTime, args.AppName, args.Limit)
		if err != nil {
			return nil, nil, err
		}
		return textResult("search complete"), items, nil
	})

	type timelineArgs struct {
		DeviceID    string `json:"device_id,omitempty" jsonschema:"Optional device ID filter"`
		Date        string `json:"date" jsonschema:"Date in YYYY-MM-DD format"`
		Timezone    string `json:"timezone,omitempty" jsonschema:"IANA timezone"`
		MinBlockSec int    `json:"min_block_sec,omitempty" jsonschema:"Minimum merged block duration (default 30)"`
	}
	mcp.AddTool(s, &mcp.Tool{
		Name:        "screenlog_daily_timeline",
		Description: "Return a deduplicated daily activity timeline for synced devices.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args timelineArgs) (*mcp.CallToolResult, any, error) {
		if qs == nil {
			return textResult("[]"), nil, nil
		}
		if args.MinBlockSec <= 0 {
			args.MinBlockSec = 30
		}
		blocks, err := qs.GetDailyTimeline(ctx, args.DeviceID, args.Date, args.Timezone, args.MinBlockSec)
		if err != nil {
			return nil, nil, err
		}
		return textResult("timeline ready"), blocks, nil
	})

	return s
}

// NewHTTPHandler returns the Streamable HTTP handler. Callers MUST wrap this
// with Bearer token authentication middleware.
func NewHTTPHandler(qs QueryService) http.Handler {
	srv := NewServer(qs)
	return mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return srv
	}, nil)
}

func textResult(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: s}},
	}
}
