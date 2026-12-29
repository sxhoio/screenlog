package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"screenlog-server/internal/contracts"
)

// SearchOptions filters server full-text OCR searches.
type SearchOptions struct {
	DeviceID    string
	Query       string
	StartTimeMs int64
	EndTimeMs   int64
	AppName     string
	Limit       int
}

// SearchHit extends FrameRecord with relevance rank.
type SearchHit struct {
	contracts.FrameRecord
	Rank float64 `json:"rank,omitempty"`
}

// Stats summarizes server database counts.
type Stats struct {
	DeviceCount      int   `json:"device_count"`
	SegmentCount     int   `json:"segment_count"`
	StagedSegments   int   `json:"staged_segments"`
	RelayedSegments  int   `json:"relayed_segments"`
	FailedSegments   int   `json:"failed_segments"`
	AuthPausedSegs   int   `json:"auth_paused_segments"`
	OpenUploads      int   `json:"open_uploads"`
	FrameCount       int   `json:"frame_count"`
	UniqueOCRTexts   int   `json:"unique_ocr_texts"`
	OCRJobQueued     int   `json:"ocr_jobs_queued"`
	OCRJobDone       int   `json:"ocr_jobs_done"`
	OCRJobFailed     int   `json:"ocr_jobs_failed"`
	TotalCipherBytes int64 `json:"total_cipher_bytes"`
}

// DayResponse bundles timeline blocks, frames, and pause intervals for the Web UI.
type DayResponse struct {
	Date     string                    `json:"date"`
	Timezone string                    `json:"timezone"`
	DeviceID string                    `json:"device_id,omitempty"`
	Blocks   []contracts.TimelineBlock `json:"blocks"`
	Frames   []DayFrame                `json:"frames"`
	Pauses   []DayPause                `json:"pauses"`
}

// DayFrame is a compact frame entry for the Web timeline scrubber.
type DayFrame struct {
	FrameID     string `json:"frame_id"`
	SegmentID   string `json:"segment_id"`
	DeviceID    string `json:"device_id"`
	FrameIndex  int    `json:"frame_index"`
	TSMs        int64  `json:"ts_ms"`
	AppName     string `json:"app_name"`
	WindowTitle string `json:"window_title"`
	Snippet     string `json:"snippet"`
	HasOCR      bool   `json:"has_ocr"`
}

// DayPause marks a pause/resume interval on the Web timeline.
type DayPause struct {
	StartMs int64  `json:"start_ms"`
	EndMs   int64  `json:"end_ms"`
	Reason  string `json:"reason"`
	Ongoing bool   `json:"ongoing,omitempty"`
}

// SearchFrames runs mixed CJK/English FTS5 full-text search across synced frames.
func SearchFrames(ctx context.Context, db *sql.DB, opts SearchOptions) ([]SearchHit, error) {
	limit := opts.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	pq := BuildFTSQuery(opts.Query)
	var where []string
	var args []any

	var baseSQL string
	if pq.FTSExpr != "" {
		baseSQL = `
			SELECT f.frame_id, f.segment_id, f.device_id, f.frame_index, f.ts_ms,
			       f.app_name, f.app_bundle_id, f.window_title, f.dhash,
			       f.ocr_engine, f.ocr_lang,
			       COALESCE(NULLIF(f.ocr_text, ''), t.ocr_text, '') AS resolved_text,
			       bm25(frames_fts, 0.0, 2.0, 3.0, 1.0) AS rank
			FROM frames_fts
			JOIN frames f ON f.frame_id = frames_fts.frame_id
			LEFT JOIN ocr_texts t ON t.text_hash = f.text_hash
		`
		where = append(where, "frames_fts MATCH ?")
		args = append(args, pq.FTSExpr)
	} else {
		baseSQL = `
			SELECT f.frame_id, f.segment_id, f.device_id, f.frame_index, f.ts_ms,
			       f.app_name, f.app_bundle_id, f.window_title, f.dhash,
			       f.ocr_engine, f.ocr_lang,
			       COALESCE(NULLIF(f.ocr_text, ''), t.ocr_text, '') AS resolved_text,
			       0.0 AS rank
			FROM frames f
			LEFT JOIN ocr_texts t ON t.text_hash = f.text_hash
		`
	}

	for _, ch := range pq.SubstringLike {
		pat := "%" + ch + "%"
		where = append(where, "(f.app_name LIKE ? OR f.window_title LIKE ? OR COALESCE(NULLIF(f.ocr_text, ''), t.ocr_text, '') LIKE ?)")
		args = append(args, pat, pat, pat)
	}
	if d := strings.TrimSpace(opts.DeviceID); d != "" {
		where = append(where, "f.device_id = ?")
		args = append(args, d)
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
	args = append(args, limit)

	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("search frames: %w", err)
	}
	defer rows.Close()

	results := make([]SearchHit, 0)
	for rows.Next() {
		var h SearchHit
		var tsMs, dhash int64
		if err := rows.Scan(
			&h.FrameID, &h.SegmentID, &h.DeviceID, &h.FrameIndex, &tsMs,
			&h.AppName, &h.AppBundleID, &h.WindowTitle, &dhash,
			&h.OCREngine, &h.OCRLang, &h.OCRText, &h.Rank,
		); err != nil {
			return nil, err
		}
		h.CapturedAt = time.UnixMilli(tsMs)
		h.DHash = uint64(dhash)
		results = append(results, h)
	}
	return results, rows.Err()
}

// GetMoment returns the indexed frame closest to target within ±windowSec.
func GetMoment(ctx context.Context, db *sql.DB, deviceID string, target time.Time, windowSec int) (*contracts.FrameRecord, error) {
	if windowSec <= 0 {
		windowSec = 60
	}
	targetMs := target.UnixMilli()
	winMs := int64(windowSec) * 1000
	var where []string
	var args []any
	where = append(where, "f.ts_ms BETWEEN ? AND ?")
	args = append(args, targetMs-winMs, targetMs+winMs)
	if d := strings.TrimSpace(deviceID); d != "" {
		where = append(where, "f.device_id = ?")
		args = append(args, d)
	}
	args = append(args, targetMs)

	var rec contracts.FrameRecord
	var tsMs, dhash int64
	q := `
		SELECT f.frame_id, f.segment_id, f.device_id, f.frame_index, f.ts_ms,
		       f.app_name, f.app_bundle_id, f.window_title, f.dhash,
		       f.ocr_engine, f.ocr_lang,
		       COALESCE(NULLIF(f.ocr_text, ''), t.ocr_text, '')
		FROM frames f
		LEFT JOIN ocr_texts t ON t.text_hash = f.text_hash
		WHERE ` + strings.Join(where, " AND ") + `
		ORDER BY ABS(f.ts_ms - ?) ASC
		LIMIT 1
	`
	err := db.QueryRowContext(ctx, q, args...).Scan(
		&rec.FrameID, &rec.SegmentID, &rec.DeviceID, &rec.FrameIndex, &tsMs,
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

// GetFrame loads one synced frame by frameID.
func GetFrame(ctx context.Context, db *sql.DB, frameID string) (*contracts.FrameRecord, error) {
	var rec contracts.FrameRecord
	var tsMs, dhash int64
	err := db.QueryRowContext(ctx, `
		SELECT f.frame_id, f.segment_id, f.device_id, f.frame_index, f.ts_ms,
		       f.app_name, f.app_bundle_id, f.window_title, f.dhash,
		       f.ocr_engine, f.ocr_lang,
		       COALESCE(NULLIF(f.ocr_text, ''), t.ocr_text, '')
		FROM frames f
		LEFT JOIN ocr_texts t ON t.text_hash = f.text_hash
		WHERE f.frame_id = ?
	`, frameID).Scan(
		&rec.FrameID, &rec.SegmentID, &rec.DeviceID, &rec.FrameIndex, &tsMs,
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

// GetDailyTimeline aggregates synced frames into merged activity blocks.
func GetDailyTimeline(ctx context.Context, db *sql.DB, deviceID, date, tzName string, minBlockSec int) ([]contracts.TimelineBlock, error) {
	if minBlockSec <= 0 {
		minBlockSec = 30
	}
	loc, err := ResolveLocation(tzName)
	if err != nil {
		return nil, err
	}
	dayStart, err := time.ParseInLocation("2006-01-02", date, loc)
	if err != nil {
		return nil, fmt.Errorf("invalid date %q (expected YYYY-MM-DD): %w", date, err)
	}
	startMs := dayStart.UnixMilli()
	endMs := dayStart.Add(24*time.Hour).UnixMilli() - 1

	var where []string
	var args []any
	where = append(where, "f.ts_ms BETWEEN ? AND ?")
	args = append(args, startMs, endMs)
	if d := strings.TrimSpace(deviceID); d != "" {
		where = append(where, "f.device_id = ?")
		args = append(args, d)
	}

	rows, err := db.QueryContext(ctx, `
		SELECT f.ts_ms, f.app_name, f.window_title, f.segment_id,
		       COALESCE(NULLIF(f.ocr_text, ''), t.ocr_text, '')
		FROM frames f
		LEFT JOIN ocr_texts t ON t.text_hash = f.text_hash
		WHERE `+strings.Join(where, " AND ")+`
		ORDER BY f.ts_ms ASC, f.frame_index ASC
	`, args...)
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

	pauses, err := GetPauseEvents(ctx, db, deviceID, date, tzName)
	if err != nil {
		return nil, err
	}
	var pauseTimes []int64
	for _, p := range pauses {
		if p.State == "paused" {
			pauseTimes = append(pauseTimes, p.TSMs)
		}
	}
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
				if it.segID != "" && !last.segSet[it.segID] {
					last.segSet[it.segID] = true
					last.segIDs = append(last.segIDs, it.segID)
				}
				continue
			}
		}
		segSet := map[string]bool{}
		var segIDs []string
		if it.segID != "" {
			segSet[it.segID] = true
			segIDs = []string{it.segID}
		}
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
			segIDs: segIDs,
		})
	}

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
		out = append(out, contracts.TimelineBlock{
			StartTime:   b.start,
			EndTime:     b.end,
			DurationSec: dur,
			AppName:     b.app,
			WindowTitle: b.title,
			FrameCount:  b.frames,
			SummaryText: truncateRunes(MergeDuplicateLines(b.texts...), 320),
			SegmentIDs:  b.segIDs,
		})
	}
	return out, nil
}

// GetPauseEvents returns pause/resume rows for the given day and optional device.
func GetPauseEvents(ctx context.Context, db *sql.DB, deviceID, date, tzName string) ([]PauseEventRow, error) {
	loc, err := ResolveLocation(tzName)
	if err != nil {
		return nil, err
	}
	dayStart, err := time.ParseInLocation("2006-01-02", date, loc)
	if err != nil {
		return nil, fmt.Errorf("invalid date %q: %w", date, err)
	}
	startMs := dayStart.UnixMilli()
	endMs := dayStart.Add(24*time.Hour).UnixMilli() - 1
	q := `SELECT id, device_id, ts_ms, state, reason FROM pause_events WHERE ts_ms BETWEEN ? AND ?`
	args := []any{startMs, endMs}
	if d := strings.TrimSpace(deviceID); d != "" {
		q += ` AND device_id = ?`
		args = append(args, d)
	}
	q += ` ORDER BY ts_ms ASC, id ASC`
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PauseEventRow
	for rows.Next() {
		var p PauseEventRow
		if err := rows.Scan(&p.ID, &p.DeviceID, &p.TSMs, &p.State, &p.Reason); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ListDates returns distinct YYYY-MM-DD dates with synced frames (newest first).
func ListDates(ctx context.Context, db *sql.DB, deviceID, tzName string) ([]string, error) {
	loc, err := ResolveLocation(tzName)
	if err != nil {
		return nil, err
	}
	q := `SELECT ts_ms FROM frames`
	var args []any
	if d := strings.TrimSpace(deviceID); d != "" {
		q += ` WHERE device_id = ?`
		args = append(args, d)
	}
	q += ` ORDER BY ts_ms DESC`
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := make(map[string]bool)
	dates := make([]string, 0)
	for rows.Next() {
		var tsMs int64
		if err := rows.Scan(&tsMs); err != nil {
			return nil, err
		}
		day := time.UnixMilli(tsMs).In(loc).Format("2006-01-02")
		if !seen[day] {
			seen[day] = true
			dates = append(dates, day)
		}
	}
	return dates, rows.Err()
}

// GetDayData returns blocks, compact frames, and pause spans for the Web UI.
func GetDayData(ctx context.Context, db *sql.DB, deviceID, date, tzName string) (DayResponse, error) {
	loc, err := ResolveLocation(tzName)
	if err != nil {
		return DayResponse{}, err
	}
	if strings.TrimSpace(date) == "" {
		date = time.Now().In(loc).Format("2006-01-02")
	}
	dayStart, err := time.ParseInLocation("2006-01-02", date, loc)
	if err != nil {
		return DayResponse{}, fmt.Errorf("invalid date %q: %w", date, err)
	}
	startMs := dayStart.UnixMilli()
	endMs := dayStart.Add(24*time.Hour).UnixMilli() - 1

	blocks, err := GetDailyTimeline(ctx, db, deviceID, date, tzName, 30)
	if err != nil {
		return DayResponse{}, err
	}

	where := []string{"f.ts_ms BETWEEN ? AND ?"}
	args := []any{startMs, endMs}
	if d := strings.TrimSpace(deviceID); d != "" {
		where = append(where, "f.device_id = ?")
		args = append(args, d)
	}
	rows, err := db.QueryContext(ctx, `
		SELECT f.frame_id, f.segment_id, f.device_id, f.frame_index, f.ts_ms,
		       f.app_name, f.window_title,
		       COALESCE(NULLIF(f.ocr_text, ''), t.ocr_text, '')
		FROM frames f
		LEFT JOIN ocr_texts t ON t.text_hash = f.text_hash
		WHERE `+strings.Join(where, " AND ")+`
		ORDER BY f.ts_ms ASC, f.frame_index ASC
		LIMIT 1000
	`, args...)
	if err != nil {
		return DayResponse{}, err
	}
	defer rows.Close()

	frames := make([]DayFrame, 0)
	for rows.Next() {
		var fr DayFrame
		var txt string
		if err := rows.Scan(&fr.FrameID, &fr.SegmentID, &fr.DeviceID, &fr.FrameIndex, &fr.TSMs, &fr.AppName, &fr.WindowTitle, &txt); err != nil {
			return DayResponse{}, err
		}
		fr.HasOCR = strings.TrimSpace(txt) != ""
		fr.Snippet = truncateRunes(strings.Join(strings.Fields(MergeDuplicateLines(txt)), " "), 120)
		frames = append(frames, fr)
	}
	if err := rows.Err(); err != nil {
		return DayResponse{}, err
	}

	pauseRows, err := GetPauseEvents(ctx, db, deviceID, date, tzName)
	if err != nil {
		return DayResponse{}, err
	}
	pauses := make([]DayPause, 0)
	var open *PauseEventRow
	for i := range pauseRows {
		ev := pauseRows[i]
		if ev.State == "paused" {
			if open == nil {
				cp := ev
				open = &cp
			}
		} else if ev.State == "resumed" && open != nil {
			pauses = append(pauses, DayPause{StartMs: open.TSMs, EndMs: ev.TSMs, Reason: open.Reason})
			open = nil
		}
	}
	if open != nil {
		pauses = append(pauses, DayPause{StartMs: open.TSMs, EndMs: endMs, Reason: open.Reason, Ongoing: true})
	}

	return DayResponse{
		Date:     date,
		Timezone: loc.String(),
		DeviceID: deviceID,
		Blocks:   blocks,
		Frames:   frames,
		Pauses:   pauses,
	}, nil
}

// GetStats returns aggregate server counts for status endpoints and MCP.
func GetStats(ctx context.Context, db *sql.DB) (Stats, error) {
	var st Stats
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM devices`).Scan(&st.DeviceCount)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM segments WHERE storage_state <> 'deleted'`).Scan(&st.SegmentCount)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM segments WHERE storage_state = 'staged'`).Scan(&st.StagedSegments)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM segments WHERE storage_state = 'relayed'`).Scan(&st.RelayedSegments)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM segments WHERE storage_state = 'relay_failed'`).Scan(&st.FailedSegments)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM segments WHERE storage_state = 'auth_paused'`).Scan(&st.AuthPausedSegs)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM upload_sessions WHERE status = 'open'`).Scan(&st.OpenUploads)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM frames`).Scan(&st.FrameCount)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ocr_texts`).Scan(&st.UniqueOCRTexts)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ocr_jobs WHERE status = 'queued'`).Scan(&st.OCRJobQueued)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ocr_jobs WHERE status = 'done'`).Scan(&st.OCRJobDone)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ocr_jobs WHERE status = 'failed'`).Scan(&st.OCRJobFailed)
	_ = db.QueryRowContext(ctx, `SELECT COALESCE(SUM(cipher_bytes), 0) FROM segments WHERE storage_state <> 'deleted'`).Scan(&st.TotalCipherBytes)
	return st, nil
}

// ResolveLocation parses an optional IANA timezone name (default Local).
func ResolveLocation(tzName string) (*time.Location, error) {
	tz := strings.TrimSpace(tzName)
	if tz == "" {
		return time.Local, nil
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("invalid timezone %q: %w", tzName, err)
	}
	return loc, nil
}

func truncateRunes(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	r := []rune(s)
	return strings.TrimSpace(string(r[:maxRunes])) + "…"
}

// QueryService implements mcp.QueryService backed by the server SQLite database.
type QueryService struct {
	db            *sql.DB
	retentionDays int
	maxDiskBytes  int64
	ocrEngine     string
	relayMode     string
	dataDir       string
}

// NewQueryService creates a server MCP/API query backend.
func NewQueryService(db *sql.DB, dataDir string, retentionDays int, maxDiskBytes int64, ocrEngine, relayMode string) *QueryService {
	return &QueryService{
		db:            db,
		dataDir:       dataDir,
		retentionDays: retentionDays,
		maxDiskBytes:  maxDiskBytes,
		ocrEngine:     ocrEngine,
		relayMode:     relayMode,
	}
}

func (q *QueryService) GetMoment(ctx context.Context, deviceID, timestamp string, windowSec int) (*contracts.FrameRecord, error) {
	ts, err := time.Parse(time.RFC3339, strings.TrimSpace(timestamp))
	if err != nil {
		return nil, fmt.Errorf("invalid RFC3339 timestamp %q: %w", timestamp, err)
	}
	return GetMoment(ctx, q.db, deviceID, ts, windowSec)
}

func (q *QueryService) SearchFrames(ctx context.Context, deviceID, query, startTime, endTime, appName string, limit int) ([]contracts.FrameRecord, error) {
	var startMs, endMs int64
	if s := strings.TrimSpace(startTime); s != "" {
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			return nil, fmt.Errorf("invalid start_time: %w", err)
		}
		startMs = t.UnixMilli()
	}
	if s := strings.TrimSpace(endTime); s != "" {
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			return nil, fmt.Errorf("invalid end_time: %w", err)
		}
		endMs = t.UnixMilli()
	}
	hits, err := SearchFrames(ctx, q.db, SearchOptions{
		DeviceID:    deviceID,
		Query:       query,
		StartTimeMs: startMs,
		EndTimeMs:   endMs,
		AppName:     appName,
		Limit:       limit,
	})
	if err != nil {
		return nil, err
	}
	out := make([]contracts.FrameRecord, len(hits))
	for i, h := range hits {
		out[i] = h.FrameRecord
	}
	return out, nil
}

func (q *QueryService) GetDailyTimeline(ctx context.Context, deviceID, date, timezone string, minBlockSec int) ([]contracts.TimelineBlock, error) {
	return GetDailyTimeline(ctx, q.db, deviceID, date, timezone, minBlockSec)
}

func (q *QueryService) GetPauseEvents(ctx context.Context, deviceID, date, timezone string) ([]PauseEventRow, error) {
	return GetPauseEvents(ctx, q.db, deviceID, date, timezone)
}

func (q *QueryService) ListDevices(ctx context.Context) ([]contracts.DeviceInfo, error) {
	return ListDevices(ctx, q.db)
}

func (q *QueryService) GetServerStatus(ctx context.Context) (map[string]any, error) {
	st, err := GetStats(ctx, q.db)
	if err != nil {
		return nil, err
	}
	used, _ := DirSize(q.dataDir)
	return map[string]any{
		"data_dir":        q.dataDir,
		"disk_used_bytes": used,
		"disk_cap_bytes":  q.maxDiskBytes,
		"retention_days":  q.retentionDays,
		"ocr_engine":      q.ocrEngine,
		"relay_mode":      q.relayMode,
		"stats":           st,
	}, nil
}
