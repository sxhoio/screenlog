package index

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// SegmentRow mirrors a row in the segments table.
type SegmentRow struct {
	SegmentID      string `json:"segment_id"`
	DeviceID       string `json:"device_id"`
	DisplayID      int    `json:"display_id"`
	StartTSMs      int64  `json:"start_ts_ms"`
	EndTSMs        int64  `json:"end_ts_ms"`
	Codec          string `json:"codec"`
	FrameCount     int    `json:"frame_count"`
	Width          int    `json:"width"`
	Height         int    `json:"height"`
	LocalPath      string `json:"local_path"`
	PlaintextBytes int64  `json:"plaintext_bytes"`
	CipherBytes    int64  `json:"cipher_bytes"`
	SHA256Plain    string `json:"sha256_plain"`
	SHA256Cipher   string `json:"sha256_cipher"`
	UploadState    string `json:"upload_state"` // local|pending|uploading|uploaded|failed
	RemoteKey      string `json:"remote_key"`
	DeletedLocal   bool   `json:"deleted_local"`
	CreatedAtMs    int64  `json:"created_at_ms"`
}

// FrameRow mirrors a row in the frames table.
type FrameRow struct {
	FrameID     string `json:"frame_id"`
	SegmentID   string `json:"segment_id"`
	FrameIndex  int    `json:"frame_index"`
	TSMs        int64  `json:"ts_ms"`
	AppName     string `json:"app_name"`
	AppBundleID string `json:"app_bundle_id"`
	WindowTitle string `json:"window_title"`
	DHash       uint64 `json:"dhash"`
	OCREngine   string `json:"ocr_engine"`
	OCRLang     string `json:"ocr_lang"`
	OCRText     string `json:"ocr_text"`
	OCRStatus   string `json:"ocr_status"` // pending|done|failed|skipped
}

// PauseEventRow mirrors a row in the pause_events table.
type PauseEventRow struct {
	ID     int64  `json:"id"`
	TSMs   int64  `json:"ts_ms"`
	State  string `json:"state"` // paused|resumed
	Reason string `json:"reason"`
}

// SaveSegmentWithFrames atomically stores a finalized (or recovered) segment
// and all its frame metadata rows. Frames are inserted into frames_fts when
// window title / app name / OCR text is present.
func SaveSegmentWithFrames(ctx context.Context, db *sql.DB, seg SegmentRow, frames []FrameRow) error {
	if seg.CreatedAtMs == 0 {
		seg.CreatedAtMs = time.Now().UnixMilli()
	}
	if seg.UploadState == "" {
		seg.UploadState = "local"
	}
	if seg.DisplayID == 0 {
		seg.DisplayID = 1
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	deletedLocal := 0
	if seg.DeletedLocal {
		deletedLocal = 1
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO segments(
			segment_id, device_id, display_id, start_ts_ms, end_ts_ms, codec,
			frame_count, width, height, local_path, plaintext_bytes, cipher_bytes,
			sha256_plain, sha256_cipher, upload_state, remote_key, deleted_local, created_at_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(segment_id) DO UPDATE SET
			end_ts_ms = excluded.end_ts_ms,
			frame_count = excluded.frame_count,
			width = excluded.width,
			height = excluded.height,
			local_path = excluded.local_path,
			plaintext_bytes = excluded.plaintext_bytes,
			cipher_bytes = excluded.cipher_bytes,
			sha256_plain = excluded.sha256_plain,
			sha256_cipher = excluded.sha256_cipher,
			deleted_local = excluded.deleted_local
	`,
		seg.SegmentID, seg.DeviceID, seg.DisplayID, seg.StartTSMs, seg.EndTSMs, seg.Codec,
		seg.FrameCount, seg.Width, seg.Height, seg.LocalPath, seg.PlaintextBytes, seg.CipherBytes,
		seg.SHA256Plain, seg.SHA256Cipher, seg.UploadState, seg.RemoteKey, deletedLocal, seg.CreatedAtMs,
	)
	if err != nil {
		return fmt.Errorf("upsert segment %s: %w", seg.SegmentID, err)
	}

	for _, f := range frames {
		status := f.OCRStatus
		if status == "" {
			if f.OCRText != "" {
				status = "done"
			} else {
				status = "pending"
			}
		}
		tokens := TokenizeForFTS(f.OCRText)
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO frames(
				frame_id, segment_id, frame_index, ts_ms, app_name, app_bundle_id,
				window_title, dhash, ocr_engine, ocr_lang, ocr_text, ocr_tokens, ocr_status
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(frame_id) DO NOTHING
		`,
			f.FrameID, seg.SegmentID, f.FrameIndex, f.TSMs, f.AppName, f.AppBundleID,
			f.WindowTitle, int64(f.DHash), f.OCREngine, f.OCRLang, f.OCRText, tokens, status,
		); err != nil {
			return fmt.Errorf("insert frame %s: %w", f.FrameID, err)
		}

		// Delete any stale FTS entry for idempotency, then insert tokenized text.
		_, _ = tx.ExecContext(ctx, `DELETE FROM frames_fts WHERE frame_id = ?`, f.FrameID)
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO frames_fts(frame_id, app_name, window_title, ocr_tokens)
			VALUES (?, ?, ?, ?)
		`, f.FrameID, TokenizeForFTS(f.AppName), TokenizeForFTS(f.WindowTitle), tokens); err != nil {
			return fmt.Errorf("insert frames_fts %s: %w", f.FrameID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit segment %s: %w", seg.SegmentID, err)
	}
	return nil
}

// GetSegment loads a single segment by ID.
func GetSegment(ctx context.Context, db *sql.DB, segmentID string) (*SegmentRow, error) {
	row := db.QueryRowContext(ctx, `
		SELECT segment_id, device_id, display_id, start_ts_ms, end_ts_ms, codec,
		       frame_count, width, height, local_path, plaintext_bytes, cipher_bytes,
		       sha256_plain, sha256_cipher, upload_state, remote_key, deleted_local, created_at_ms
		FROM segments WHERE segment_id = ?
	`, segmentID)
	s, err := scanSegment(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// ListExpiredLocalSegments returns non-deleted local segments ending before cutoffMs.
func ListExpiredLocalSegments(ctx context.Context, db *sql.DB, cutoffMs int64) ([]SegmentRow, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT segment_id, device_id, display_id, start_ts_ms, end_ts_ms, codec,
		       frame_count, width, height, local_path, plaintext_bytes, cipher_bytes,
		       sha256_plain, sha256_cipher, upload_state, remote_key, deleted_local, created_at_ms
		FROM segments
		WHERE deleted_local = 0 AND end_ts_ms < ?
		ORDER BY start_ts_ms ASC, created_at_ms ASC
	`, cutoffMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanSegments(rows)
}

// ListOldestLocalSegments returns up to limit oldest non-deleted local segments.
func ListOldestLocalSegments(ctx context.Context, db *sql.DB, limit int) ([]SegmentRow, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := db.QueryContext(ctx, `
		SELECT segment_id, device_id, display_id, start_ts_ms, end_ts_ms, codec,
		       frame_count, width, height, local_path, plaintext_bytes, cipher_bytes,
		       sha256_plain, sha256_cipher, upload_state, remote_key, deleted_local, created_at_ms
		FROM segments
		WHERE deleted_local = 0
		ORDER BY start_ts_ms ASC, created_at_ms ASC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanSegments(rows)
}

// ListActiveLocalPaths returns a set of all local_path values for non-deleted segments.
func ListActiveLocalPaths(ctx context.Context, db *sql.DB) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT local_path FROM segments WHERE deleted_local = 0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]bool)
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out[p] = true
	}
	return out, rows.Err()
}

// DeleteSegmentCascade removes a segment, its frames, FTS entries, and upload queue row.
func DeleteSegmentCascade(ctx context.Context, db *sql.DB, segmentID string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		DELETE FROM frames_fts WHERE frame_id IN (SELECT frame_id FROM frames WHERE segment_id = ?)
	`, segmentID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM segments WHERE segment_id = ?`, segmentID); err != nil {
		return err
	}
	return tx.Commit()
}

// RecordPauseEvent inserts a paused or resumed event into pause_events.
func RecordPauseEvent(ctx context.Context, db *sql.DB, tsMs int64, state, reason string) error {
	_, err := db.ExecContext(ctx, `
		INSERT INTO pause_events(ts_ms, state, reason) VALUES (?, ?, ?)
	`, tsMs, state, reason)
	return err
}

// LatestPauseEvent returns the most recent pause_events entry, or nil if empty.
func LatestPauseEvent(ctx context.Context, db *sql.DB) (*PauseEventRow, error) {
	var e PauseEventRow
	err := db.QueryRowContext(ctx, `
		SELECT id, ts_ms, state, reason FROM pause_events ORDER BY ts_ms DESC, id DESC LIMIT 1
	`).Scan(&e.ID, &e.TSMs, &e.State, &e.Reason)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &e, nil
}

// Stats returns quick aggregate counts from the SQLite index.
type Stats struct {
	SegmentCount int   `json:"segment_count"`
	FrameCount   int   `json:"frame_count"`
	PayloadBytes int64 `json:"payload_bytes"`
}

// GetStats returns counts of active local segments and indexed frames.
func GetStats(ctx context.Context, db *sql.DB) (Stats, error) {
	var st Stats
	if err := db.QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(SUM(CASE WHEN cipher_bytes > 0 THEN cipher_bytes ELSE plaintext_bytes END), 0)
		FROM segments WHERE deleted_local = 0
	`).Scan(&st.SegmentCount, &st.PayloadBytes); err != nil {
		return st, err
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM frames`).Scan(&st.FrameCount); err != nil {
		return st, err
	}
	return st, nil
}

// IncrementalVacuum attempts to reclaim free SQLite pages without blocking.
func IncrementalVacuum(ctx context.Context, db *sql.DB, pages int) error {
	if pages <= 0 {
		pages = 256
	}
	_, err := db.ExecContext(ctx, fmt.Sprintf("PRAGMA incremental_vacuum(%d)", pages))
	return err
}

type scannable interface {
	Scan(dest ...any) error
}

func scanSegment(r scannable) (SegmentRow, error) {
	var s SegmentRow
	var deleted int
	err := r.Scan(
		&s.SegmentID, &s.DeviceID, &s.DisplayID, &s.StartTSMs, &s.EndTSMs, &s.Codec,
		&s.FrameCount, &s.Width, &s.Height, &s.LocalPath, &s.PlaintextBytes, &s.CipherBytes,
		&s.SHA256Plain, &s.SHA256Cipher, &s.UploadState, &s.RemoteKey, &deleted, &s.CreatedAtMs,
	)
	s.DeletedLocal = deleted != 0
	return s, err
}

func scanSegments(rows *sql.Rows) ([]SegmentRow, error) {
	var out []SegmentRow
	for rows.Next() {
		s, err := scanSegment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
