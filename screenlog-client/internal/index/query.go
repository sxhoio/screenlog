package index

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"screenlog-client/internal/config"
	"screenlog-client/internal/contracts"
)

// SearchOptions filters full-text OCR searches.
type SearchOptions struct {
	Query       string
	StartTimeMs int64
	EndTimeMs   int64
	AppName     string
	Limit       int
	NoDedupe    bool // set true to disable duplicate-text result merging
}

// SearchHit extends FrameRecord with duplicate-merge metadata and relevance rank.
type SearchHit struct {
	contracts.FrameRecord
	RepeatCount int     `json:"repeat_count"`
	EndTime     string  `json:"end_time,omitempty"`
	Rank        float64 `json:"rank,omitempty"`
}

// SearchFrames runs multilingual mixed CJK/English full-text search across
// OCR text, app names, and window titles with optional time/app filters and
// duplicate-text result merging.
func SearchFrames(ctx context.Context, db *sql.DB, opts SearchOptions) ([]SearchHit, error) {
	limit := opts.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	fetchLimit := limit
	if !opts.NoDedupe {
		fetchLimit = limit * 3
		if fetchLimit > 300 {
			fetchLimit = 300
		}
	}

	pq := BuildFTSQuery(opts.Query)
	var args []any
	var where []string

	var baseSQL string
	if pq.FTSExpr != "" {
		baseSQL = `
			SELECT f.frame_id, f.segment_id, f.frame_index, f.ts_ms,
			       f.app_name, f.app_bundle_id, f.window_title, f.dhash,
			       f.ocr_engine, f.ocr_lang,
			       COALESCE(NULLIF(f.ocr_text, ''), t.ocr_text, '') AS resolved_text,
			       f.text_hash, f.repeat_count,
			       bm25(frames_fts, 0.0, 2.0, 3.0, 1.0) AS rank
			FROM frames_fts
			JOIN frames f ON f.frame_id = frames_fts.frame_id
			LEFT JOIN ocr_texts t ON t.text_hash = f.text_hash
		`
		where = append(where, "frames_fts MATCH ?")
		args = append(args, pq.FTSExpr)
	} else {
		baseSQL = `
			SELECT f.frame_id, f.segment_id, f.frame_index, f.ts_ms,
			       f.app_name, f.app_bundle_id, f.window_title, f.dhash,
			       f.ocr_engine, f.ocr_lang,
			       COALESCE(NULLIF(f.ocr_text, ''), t.ocr_text, '') AS resolved_text,
			       f.text_hash, f.repeat_count,
			       0.0 AS rank
			FROM frames f
			LEFT JOIN ocr_texts t ON t.text_hash = f.text_hash
		`
		if !opts.NoDedupe && pq.Empty {
			where = append(where, "f.dup_of_frame_id = ''")
		} else if !opts.NoDedupe && len(pq.SubstringLike) > 0 {
			where = append(where, "f.dup_of_frame_id = ''")
		}
	}

	for _, ch := range pq.SubstringLike {
		pattern := "%" + ch + "%"
		where = append(where, "(f.app_name LIKE ? OR f.window_title LIKE ? OR COALESCE(NULLIF(f.ocr_text, ''), t.ocr_text, '') LIKE ?)")
		args = append(args, pattern, pattern, pattern)
	}

	if opts.StartTimeMs > 0 {
		where = append(where, "f.ts_ms >= ?")
		args = append(args, opts.StartTimeMs)
	}
	if opts.EndTimeMs > 0 {
		where = append(where, "f.ts_ms <= ?")
		args = append(args, opts.EndTimeMs)
	}
	if app := strings.TrimSpace(opts.AppName); app != "" {
		where = append(where, "LOWER(f.app_name) LIKE ?")
		args = append(args, "%"+strings.ToLower(app)+"%")
	}

	q := baseSQL
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	if pq.FTSExpr != "" {
		q += " ORDER BY rank ASC, f.ts_ms DESC LIMIT ?"
	} else {
		q += " ORDER BY f.ts_ms DESC LIMIT ?"
	}
	args = append(args, fetchLimit)

	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("search frames: %w", err)
	}
	defer rows.Close()

	var results []SearchHit
	seenKey := make(map[string]int) // key -> index in results

	for rows.Next() {
		var h SearchHit
		var tsMs int64
		var dhash int64
		var textHash string
		var repeat int
		if err := rows.Scan(
			&h.FrameID, &h.SegmentID, &h.FrameIndex, &tsMs,
			&h.AppName, &h.AppBundleID, &h.WindowTitle, &dhash,
			&h.OCREngine, &h.OCRLang, &h.OCRText,
			&textHash, &repeat, &h.Rank,
		); err != nil {
			return nil, err
		}
		h.CapturedAt = time.UnixMilli(tsMs)
		h.DHash = uint64(dhash)
		if repeat < 1 {
			repeat = 1
		}
		h.RepeatCount = repeat

		if !opts.NoDedupe && textHash != "" {
			key := h.AppName + "\x00" + h.WindowTitle + "\x00" + textHash
			if idx, ok := seenKey[key]; ok {
				results[idx].RepeatCount += h.RepeatCount
				if h.CapturedAt.After(results[idx].CapturedAt) {
					results[idx].EndTime = h.CapturedAt.Format(time.RFC3339)
				}
				continue
			}
			seenKey[key] = len(results)
		}
		results = append(results, h)
		if len(results) >= limit {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Fill EndTime from any duplicate children merged under canonical frames.
	if !opts.NoDedupe {
		for i := range results {
			if results[i].RepeatCount <= 1 {
				continue
			}
			var maxTs sql.NullInt64
			_ = db.QueryRowContext(ctx, `SELECT MAX(ts_ms) FROM frames WHERE dup_of_frame_id = ?`, results[i].FrameID).Scan(&maxTs)
			if maxTs.Valid && maxTs.Int64 > results[i].CapturedAt.UnixMilli() {
				results[i].EndTime = time.UnixMilli(maxTs.Int64).Format(time.RFC3339)
			}
		}
	}
	return results, nil
}

// GetMoment returns the indexed frame closest to timestamp within ±windowSec.
func GetMoment(ctx context.Context, db *sql.DB, target time.Time, windowSec int) (*contracts.FrameRecord, error) {
	if windowSec <= 0 {
		windowSec = 60
	}
	targetMs := target.UnixMilli()
	winMs := int64(windowSec) * 1000
	var rec contracts.FrameRecord
	var tsMs int64
	var dhash int64
	err := db.QueryRowContext(ctx, `
		SELECT f.frame_id, f.segment_id, f.frame_index, f.ts_ms,
		       f.app_name, f.app_bundle_id, f.window_title, f.dhash,
		       f.ocr_engine, f.ocr_lang,
		       COALESCE(NULLIF(f.ocr_text, ''), t.ocr_text, '')
		FROM frames f
		LEFT JOIN ocr_texts t ON t.text_hash = f.text_hash
		WHERE f.ts_ms BETWEEN ? AND ?
		ORDER BY ABS(f.ts_ms - ?) ASC
		LIMIT 1
	`, targetMs-winMs, targetMs+winMs, targetMs).Scan(
		&rec.FrameID, &rec.SegmentID, &rec.FrameIndex, &tsMs,
		&rec.AppName, &rec.AppBundleID, &rec.WindowTitle, &dhash,
		&rec.OCREngine, &rec.OCRLang, &rec.OCRText,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rec.CapturedAt = time.UnixMilli(tsMs)
	rec.DHash = uint64(dhash)
	return &rec, nil
}

// GetDailyTimeline aggregates one local day's frames into merged activity blocks,
// splitting on pause events and gaps > 120s, merging short < minBlockSec
// flickers into neighbors, and deduplicating repeated OCR lines in summaries.
func GetDailyTimeline(ctx context.Context, db *sql.DB, date string, tzName string, minBlockSec int) ([]contracts.TimelineBlock, error) {
	if minBlockSec <= 0 {
		minBlockSec = 30
	}
	loc := time.Local
	if strings.TrimSpace(tzName) != "" {
		l, err := time.LoadLocation(tzName)
		if err != nil {
			return nil, fmt.Errorf("invalid timezone %q: %w", tzName, err)
		}
		loc = l
	}
	dayStart, err := time.ParseInLocation("2006-01-02", date, loc)
	if err != nil {
		return nil, fmt.Errorf("invalid date %q (expected YYYY-MM-DD): %w", date, err)
	}
	dayEnd := dayStart.Add(24 * time.Hour)

	startMs := dayStart.UnixMilli()
	endMs := dayEnd.UnixMilli() - 1

	rows, err := db.QueryContext(ctx, `
		SELECT f.ts_ms, f.app_name, f.window_title, f.segment_id,
		       COALESCE(NULLIF(f.ocr_text, ''), t.ocr_text, '')
		FROM frames f
		LEFT JOIN ocr_texts t ON t.text_hash = f.text_hash
		WHERE f.ts_ms BETWEEN ? AND ?
		ORDER BY f.ts_ms ASC, f.frame_index ASC
	`, startMs, endMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type frameItem struct {
		ts    time.Time
		app   string
		title string
		segID string
		text  string
	}
	var items []frameItem
	for rows.Next() {
		var tsMs int64
		var it frameItem
		if err := rows.Scan(&tsMs, &it.app, &it.title, &it.segID, &it.text); err != nil {
			return nil, err
		}
		it.ts = time.UnixMilli(tsMs).In(loc)
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return []contracts.TimelineBlock{}, nil
	}

	// Load pause event timestamps so gaps caused by pause/lock/sleep split blocks.
	pRows, err := db.QueryContext(ctx, `
		SELECT ts_ms FROM pause_events WHERE state = 'paused' AND ts_ms BETWEEN ? AND ? ORDER BY ts_ms ASC
	`, startMs, endMs)
	if err != nil {
		return nil, err
	}
	var pauseTimes []int64
	for pRows.Next() {
		var t int64
		if err := pRows.Scan(&t); err == nil {
			pauseTimes = append(pauseTimes, t)
		}
	}
	pRows.Close()

	hasPauseBetween := func(aMs, bMs int64) bool {
		for _, p := range pauseTimes {
			if p > aMs && p < bMs {
				return true
			}
		}
		return false
	}

	type rawBlock struct {
		start  time.Time
		end    time.Time
		app    string
		title  string
		frames int
		texts  []string
		segSet map[string]bool
		segIDs []string
	}
	var blocks []rawBlock
	const maxGap = 120 * time.Second

	for _, it := range items {
		if len(blocks) > 0 {
			last := &blocks[len(blocks)-1]
			gap := it.ts.Sub(last.end)
			if last.app == it.app && last.title == it.title && gap <= maxGap && !hasPauseBetween(last.end.UnixMilli(), it.ts.UnixMilli()) {
				last.end = it.ts
				last.frames++
				if it.text != "" {
					last.texts = append(last.texts, it.text)
				}
				if !last.segSet[it.segID] {
					last.segSet[it.segID] = true
					last.segIDs = append(last.segIDs, it.segID)
				}
				continue
			}
		}
		segSet := map[string]bool{it.segID: true}
		var texts []string
		if it.text != "" {
			texts = append(texts, it.text)
		}
		blocks = append(blocks, rawBlock{
			start:  it.ts,
			end:    it.ts,
			app:    it.app,
			title:  it.title,
			frames: 1,
			texts:  texts,
			segSet: segSet,
			segIDs: []string{it.segID},
		})
	}

	// Merge short flicker blocks into the preceding block when contiguous.
	var merged []rawBlock
	for _, b := range blocks {
		dur := int(b.end.Sub(b.start).Seconds())
		if len(merged) > 0 && dur < minBlockSec {
			prev := &merged[len(merged)-1]
			if prev.app == b.app && b.start.Sub(prev.end) <= maxGap && !hasPauseBetween(prev.end.UnixMilli(), b.start.UnixMilli()) {
				prev.end = b.end
				prev.frames += b.frames
				prev.texts = append(prev.texts, b.texts...)
				for _, sid := range b.segIDs {
					if !prev.segSet[sid] {
						prev.segSet[sid] = true
						prev.segIDs = append(prev.segIDs, sid)
					}
				}
				continue
			}
		}
		merged = append(merged, b)
	}

	out := make([]contracts.TimelineBlock, 0, len(merged))
	for _, b := range merged {
		dur := int(b.end.Sub(b.start).Seconds())
		if dur < 1 {
			dur = 1
		}
		summary := truncateRunes(MergeDuplicateLines(b.texts...), 320)
		out = append(out, contracts.TimelineBlock{
			StartTime:   b.start,
			EndTime:     b.end,
			DurationSec: dur,
			AppName:     b.app,
			WindowTitle: b.title,
			FrameCount:  b.frames,
			SummaryText: summary,
			SegmentIDs:  b.segIDs,
		})
	}
	return out, nil
}

func truncateRunes(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	r := []rune(s)
	return strings.TrimSpace(string(r[:maxRunes])) + "…"
}

// QueryService implements mcp.QueryService backed by the local SQLite index.
type QueryService struct {
	db  *sql.DB
	cfg config.Config
}

// NewQueryService wraps an open SQLite DB for MCP and CLI queries.
func NewQueryService(db *sql.DB, cfg config.Config) *QueryService {
	return &QueryService{db: db, cfg: cfg}
}

func (q *QueryService) GetMoment(ctx context.Context, timestamp string, windowSec int) (*contracts.FrameRecord, error) {
	ts, err := time.Parse(time.RFC3339, strings.TrimSpace(timestamp))
	if err != nil {
		return nil, fmt.Errorf("invalid RFC3339 timestamp %q: %w", timestamp, err)
	}
	return GetMoment(ctx, q.db, ts, windowSec)
}

func (q *QueryService) SearchFrames(ctx context.Context, query, startTime, endTime, appName string, limit int) ([]contracts.FrameRecord, error) {
	hits, err := q.SearchHits(ctx, query, startTime, endTime, appName, limit)
	if err != nil {
		return nil, err
	}
	out := make([]contracts.FrameRecord, len(hits))
	for i, h := range hits {
		out[i] = h.FrameRecord
	}
	return out, nil
}

// SearchHits preserves duplicate-merge metadata (RepeatCount, EndTime, Rank)
// for compact AI-friendly MCP search responses.
func (q *QueryService) SearchHits(ctx context.Context, query, startTime, endTime, appName string, limit int) ([]SearchHit, error) {
	var startMs, endMs int64
	if strings.TrimSpace(startTime) != "" {
		t, err := time.Parse(time.RFC3339, strings.TrimSpace(startTime))
		if err != nil {
			return nil, fmt.Errorf("invalid start_time: %w", err)
		}
		startMs = t.UnixMilli()
	}
	if strings.TrimSpace(endTime) != "" {
		t, err := time.Parse(time.RFC3339, strings.TrimSpace(endTime))
		if err != nil {
			return nil, fmt.Errorf("invalid end_time: %w", err)
		}
		endMs = t.UnixMilli()
	}
	return SearchFrames(ctx, q.db, SearchOptions{
		Query:       query,
		StartTimeMs: startMs,
		EndTimeMs:   endMs,
		AppName:     appName,
		Limit:       limit,
	})
}

func (q *QueryService) GetDailyTimeline(ctx context.Context, date, timezone string, minBlockSec int) ([]contracts.TimelineBlock, error) {
	return GetDailyTimeline(ctx, q.db, date, timezone, minBlockSec)
}

// GetPauseEvents returns pause/resume audit rows for the requested local date.
func (q *QueryService) GetPauseEvents(ctx context.Context, date, timezone string) ([]PauseEventRow, error) {
	loc := time.Local
	if strings.TrimSpace(timezone) != "" {
		l, err := time.LoadLocation(strings.TrimSpace(timezone))
		if err != nil {
			return nil, fmt.Errorf("invalid timezone %q: %w", timezone, err)
		}
		loc = l
	}
	dayStart, err := time.ParseInLocation("2006-01-02", date, loc)
	if err != nil {
		return nil, fmt.Errorf("invalid date %q (expected YYYY-MM-DD): %w", date, err)
	}
	startMs := dayStart.UnixMilli()
	endMs := dayStart.Add(24*time.Hour).UnixMilli() - 1
	rows, err := q.db.QueryContext(ctx, `
		SELECT id, ts_ms, state, reason
		FROM pause_events
		WHERE ts_ms BETWEEN ? AND ?
		ORDER BY ts_ms ASC, id ASC
	`, startMs, endMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PauseEventRow
	for rows.Next() {
		var e PauseEventRow
		if err := rows.Scan(&e.ID, &e.TSMs, &e.State, &e.Reason); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (q *QueryService) GetStatus(ctx context.Context) (map[string]any, error) {
	st, err := GetStats(ctx, q.db)
	if err != nil {
		return nil, err
	}
	var queueDepth int
	_ = q.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM upload_queue WHERE status IN ('pending', 'uploading', 'failed', 'auth_paused')`).Scan(&queueDepth)
	return map[string]any{
		"data_dir":           q.cfg.DataDir,
		"retention_days":     q.cfg.RetentionDays,
		"disk_cap_bytes":     q.cfg.MaxDiskBytes,
		"ocr_mode":           string(q.cfg.OCRMode),
		"storage_mode":       string(q.cfg.StorageMode),
		"upload_queue_depth": queueDepth,
		"index":              st,
	}, nil
}
