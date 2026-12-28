package webui

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"screenlog-client/internal/contracts"
	"screenlog-client/internal/index"
)

type dateSummary struct {
	Date         string `json:"date"`
	FrameCount   int    `json:"frame_count"`
	SegmentCount int    `json:"segment_count"`
	FirstTSMs    int64  `json:"first_ts_ms"`
	LastTSMs     int64  `json:"last_ts_ms"`
}

type frameSummary struct {
	FrameID      string `json:"frame_id"`
	SegmentID    string `json:"segment_id"`
	FrameIndex   int    `json:"frame_index"`
	TSMs         int64  `json:"ts_ms"`
	AppName      string `json:"app_name"`
	WindowTitle  string `json:"window_title"`
	OCRStatus    string `json:"ocr_status"`
	RepeatCount  int    `json:"repeat_count"`
	DeletedLocal bool   `json:"deleted_local"`
	Encrypted    bool   `json:"encrypted"`
}

type frameDetail struct {
	FrameID      string `json:"frame_id"`
	SegmentID    string `json:"segment_id"`
	FrameIndex   int    `json:"frame_index"`
	FrameCount   int    `json:"frame_count"`
	TSMs         int64  `json:"ts_ms"`
	Date         string `json:"date"`
	AppName      string `json:"app_name"`
	AppBundleID  string `json:"app_bundle_id"`
	WindowTitle  string `json:"window_title"`
	OCREngine    string `json:"ocr_engine"`
	OCRLang      string `json:"ocr_lang"`
	OCRStatus    string `json:"ocr_status"`
	OCRText      string `json:"ocr_text"`
	RepeatCount  int    `json:"repeat_count"`
	DeletedLocal bool   `json:"deleted_local"`
	Encrypted    bool   `json:"encrypted"`
	HasImage     bool   `json:"has_image"`
	Codec        string `json:"codec"`
	Width        int    `json:"width"`
	Height       int    `json:"height"`
}

type pauseItem struct {
	TSMs   int64  `json:"ts_ms"`
	State  string `json:"state"`
	Reason string `json:"reason"`
}

type dayResponse struct {
	Date        string                    `json:"date"`
	Timezone    string                    `json:"tz"`
	Frames      []frameSummary            `json:"frames"`
	Blocks      []contracts.TimelineBlock `json:"blocks"`
	PauseEvents []pauseItem               `json:"pause_events"`
}

type searchResultItem struct {
	FrameID     string  `json:"frame_id"`
	SegmentID   string  `json:"segment_id"`
	FrameIndex  int     `json:"frame_index"`
	TSMs        int64   `json:"ts_ms"`
	Date        string  `json:"date"`
	EndTime     string  `json:"end_time,omitempty"`
	AppName     string  `json:"app_name"`
	WindowTitle string  `json:"window_title"`
	Snippet     string  `json:"snippet"`
	RepeatCount int     `json:"repeat_count"`
	Rank        float64 `json:"rank,omitempty"`
}

func resolveLocation(tzName string) (*time.Location, error) {
	if strings.TrimSpace(tzName) == "" {
		return time.Local, nil
	}
	return time.LoadLocation(strings.TrimSpace(tzName))
}

func queryDates(ctx context.Context, db *sql.DB, tzName string) ([]dateSummary, error) {
	if db == nil {
		return []dateSummary{}, nil
	}
	loc, err := resolveLocation(tzName)
	if err != nil {
		return nil, err
	}
	// Group in Go using the requested IANA timezone so DST and non-local tz are exact.
	rows, err := db.QueryContext(ctx, `SELECT ts_ms, segment_id FROM frames ORDER BY ts_ms ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byDate := make(map[string]*dateSummary)
	segSeen := make(map[string]map[string]bool)
	var order []string
	for rows.Next() {
		var tsMs int64
		var segID string
		if err := rows.Scan(&tsMs, &segID); err != nil {
			return nil, err
		}
		d := time.UnixMilli(tsMs).In(loc).Format("2006-01-02")
		ds, ok := byDate[d]
		if !ok {
			ds = &dateSummary{Date: d, FirstTSMs: tsMs, LastTSMs: tsMs}
			byDate[d] = ds
			segSeen[d] = make(map[string]bool)
			order = append(order, d)
		}
		ds.FrameCount++
		if tsMs < ds.FirstTSMs {
			ds.FirstTSMs = tsMs
		}
		if tsMs > ds.LastTSMs {
			ds.LastTSMs = tsMs
		}
		if !segSeen[d][segID] {
			segSeen[d][segID] = true
			ds.SegmentCount++
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Reverse so newest dates appear first.
	out := make([]dateSummary, 0, len(order))
	for i := len(order) - 1; i >= 0; i-- {
		out = append(out, *byDate[order[i]])
	}
	return out, nil
}

func queryDay(ctx context.Context, db *sql.DB, date, tzName string) (dayResponse, error) {
	loc, err := resolveLocation(tzName)
	if err != nil {
		return dayResponse{}, err
	}
	if strings.TrimSpace(date) == "" {
		date = time.Now().In(loc).Format("2006-01-02")
	}
	dayStart, err := time.ParseInLocation("2006-01-02", date, loc)
	if err != nil {
		return dayResponse{}, fmt.Errorf("invalid date %q: %w", date, err)
	}
	dayEnd := dayStart.Add(24 * time.Hour)
	startMs := dayStart.UnixMilli()
	endMs := dayEnd.UnixMilli() - 1

	resp := dayResponse{
		Date:        date,
		Timezone:    loc.String(),
		Frames:      []frameSummary{},
		Blocks:      []contracts.TimelineBlock{},
		PauseEvents: []pauseItem{},
	}
	if db == nil {
		return resp, nil
	}

	rows, err := db.QueryContext(ctx, `
		SELECT f.frame_id, f.segment_id, f.frame_index, f.ts_ms,
		       f.app_name, f.window_title, f.ocr_status, f.repeat_count,
		       s.deleted_local, s.local_path
		FROM frames f
		JOIN segments s ON s.segment_id = f.segment_id
		WHERE f.ts_ms BETWEEN ? AND ?
		ORDER BY f.ts_ms ASC, f.frame_index ASC
	`, startMs, endMs)
	if err != nil {
		return resp, err
	}
	defer rows.Close()
	for rows.Next() {
		var it frameSummary
		var deleted int
		var localPath string
		if err := rows.Scan(
			&it.FrameID, &it.SegmentID, &it.FrameIndex, &it.TSMs,
			&it.AppName, &it.WindowTitle, &it.OCRStatus, &it.RepeatCount,
			&deleted, &localPath,
		); err != nil {
			return resp, err
		}
		if it.RepeatCount < 1 {
			it.RepeatCount = 1
		}
		it.DeletedLocal = deleted != 0
		it.Encrypted = strings.HasSuffix(strings.ToLower(localPath), ".slg")
		resp.Frames = append(resp.Frames, it)
	}
	if err := rows.Err(); err != nil {
		return resp, err
	}

	blocks, err := index.GetDailyTimeline(ctx, db, date, tzName, 10)
	if err == nil && blocks != nil {
		resp.Blocks = blocks
	}

	pRows, err := db.QueryContext(ctx, `
		SELECT ts_ms, state, reason
		FROM pause_events
		WHERE ts_ms BETWEEN ? AND ?
		ORDER BY ts_ms ASC, id ASC
	`, startMs, endMs)
	if err == nil {
		defer pRows.Close()
		for pRows.Next() {
			var p pauseItem
			if err := pRows.Scan(&p.TSMs, &p.State, &p.Reason); err == nil {
				resp.PauseEvents = append(resp.PauseEvents, p)
			}
		}
	}

	return resp, nil
}

func queryFrameDetail(ctx context.Context, db *sql.DB, frameID, tzName string) (*frameDetail, FrameRef, error) {
	if db == nil {
		return nil, FrameRef{}, nil
	}
	loc, err := resolveLocation(tzName)
	if err != nil {
		return nil, FrameRef{}, err
	}
	var fd frameDetail
	var ref FrameRef
	var deleted int
	err = db.QueryRowContext(ctx, `
		SELECT f.frame_id, f.segment_id, f.frame_index, f.ts_ms,
		       f.app_name, f.app_bundle_id, f.window_title,
		       f.ocr_engine, f.ocr_lang, f.ocr_status,
		       COALESCE(NULLIF(f.ocr_text, ''), t.ocr_text, ''),
		       f.repeat_count,
		       s.frame_count, s.local_path, s.deleted_local, s.cipher_bytes,
		       s.codec, s.width, s.height
		FROM frames f
		JOIN segments s ON s.segment_id = f.segment_id
		LEFT JOIN ocr_texts t ON t.text_hash = f.text_hash
		WHERE f.frame_id = ?
	`, frameID).Scan(
		&fd.FrameID, &fd.SegmentID, &fd.FrameIndex, &fd.TSMs,
		&fd.AppName, &fd.AppBundleID, &fd.WindowTitle,
		&fd.OCREngine, &fd.OCRLang, &fd.OCRStatus, &fd.OCRText,
		&fd.RepeatCount,
		&fd.FrameCount, &ref.LocalPath, &deleted, &ref.CipherBytes,
		&fd.Codec, &fd.Width, &fd.Height,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, FrameRef{}, nil
	}
	if err != nil {
		return nil, FrameRef{}, err
	}
	if fd.RepeatCount < 1 {
		fd.RepeatCount = 1
	}
	fd.Date = time.UnixMilli(fd.TSMs).In(loc).Format("2006-01-02")
	fd.DeletedLocal = deleted != 0
	fd.Encrypted = strings.HasSuffix(strings.ToLower(ref.LocalPath), ".slg")
	fd.HasImage = !fd.DeletedLocal && ref.LocalPath != ""

	ref.FrameID = fd.FrameID
	ref.SegmentID = fd.SegmentID
	ref.FrameIndex = fd.FrameIndex
	ref.FrameCount = fd.FrameCount
	return &fd, ref, nil
}

func makeSnippet(text, query string, maxRunes int) string {
	cleaned := strings.Join(strings.Fields(text), " ")
	if cleaned == "" {
		return ""
	}
	runes := []rune(cleaned)
	if len(runes) <= maxRunes {
		return cleaned
	}
	lowerText := strings.ToLower(cleaned)
	matchIdx := -1
	for _, term := range strings.Fields(strings.ToLower(query)) {
		if i := strings.Index(lowerText, term); i >= 0 {
			matchIdx = utf8.RuneCountInString(lowerText[:i])
			break
		}
	}
	if matchIdx < 0 {
		return string(runes[:maxRunes]) + "…"
	}
	start := matchIdx - maxRunes/3
	if start < 0 {
		start = 0
	}
	end := start + maxRunes
	if end > len(runes) {
		end = len(runes)
		start = max(0, end-maxRunes)
	}
	prefix := ""
	suffix := ""
	if start > 0 {
		prefix = "…"
	}
	if end < len(runes) {
		suffix = "…"
	}
	return prefix + string(runes[start:end]) + suffix
}
