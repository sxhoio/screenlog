package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"screenlog-server/internal/contracts"
)

// UploadSessionRow represents a persisted resumable segment upload session.
type UploadSessionRow struct {
	UploadID    string
	SegmentID   string
	DeviceID    string
	Manifest    contracts.SegmentManifest
	ChunkSize   int64
	TotalParts  int
	Status      string // open | committed | expired
	ExpiresAtMs int64
	CreatedAtMs int64
	UpdatedAtMs int64
}

// UploadPartRow represents one uploaded ciphertext chunk.
type UploadPartRow struct {
	UploadID     string
	PartIndex    int
	SizeBytes    int64
	SHA256Hex    string
	ETag         string
	ReceivedAtMs int64
}

// SegmentRow represents a committed segment record on the server.
type SegmentRow struct {
	SegmentID      string
	DeviceID       string
	DisplayID      int
	StartTSMs      int64
	EndTSMs        int64
	Codec          string
	FrameCount     int
	Width          int
	Height         int
	PlaintextBytes int64
	CipherBytes    int64
	SHA256Plain    string
	SHA256Cipher   string
	EncryptionMode string
	KeyID          string
	WrappedDEK     string
	StorageState   string // staged | relayed | relay_failed | auth_paused | deleted
	RemoteKey      string
	LocalPath      string
	RelayError     string
	RelayAttempts  int
	NextRelayMs    int64
	RelayedAtMs    int64
	CreatedAtMs    int64
	UpdatedAtMs    int64
}

// OCRJobRow represents one persisted server-side OCR job.
type OCRJobRow struct {
	JobID          string
	FrameID        string
	DeviceID       string
	CapturedAtMs   int64
	AppName        string
	WindowTitle    string
	Languages      []string
	Status         string // queued | done | failed | purged
	Engine         string
	FullText       string
	Blocks         []contracts.OCRBlock
	ImagePath      string
	ImageMIME      string
	RetentionHours int
	SkipIndex      bool
	ExpiresAtMs    int64
	LatencyMS      int64
	Error          string
	CreatedAtMs    int64
	UpdatedAtMs    int64
}

// PauseEventRow represents a synced pause/resume row.
type PauseEventRow struct {
	ID       int64
	DeviceID string
	TSMs     int64
	State    string
	Reason   string
}

// UpsertDevice registers or updates device metadata and refreshes last_seen_ms.
func UpsertDevice(ctx context.Context, db *sql.DB, req contracts.DeviceRegisterRequest, now time.Time) (contracts.DeviceInfo, error) {
	id := strings.TrimSpace(req.DeviceID)
	if id == "" {
		return contracts.DeviceInfo{}, errors.New("device_id is required")
	}
	nowMs := now.UnixMilli()
	_, err := db.ExecContext(ctx, `
		INSERT INTO devices (device_id, display_name, platform, created_at_ms, last_seen_ms)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(device_id) DO UPDATE SET
			display_name = CASE WHEN excluded.display_name <> '' THEN excluded.display_name ELSE devices.display_name END,
			platform     = CASE WHEN excluded.platform <> '' THEN excluded.platform ELSE devices.platform END,
			last_seen_ms = excluded.last_seen_ms
	`, id, strings.TrimSpace(req.DisplayName), strings.TrimSpace(req.Platform), nowMs, nowMs)
	if err != nil {
		return contracts.DeviceInfo{}, fmt.Errorf("upsert device: %w", err)
	}
	return GetDevice(ctx, db, id)
}

// EnsureDevice creates a device row if it does not already exist.
func EnsureDevice(ctx context.Context, db *sql.DB, deviceID string, now time.Time) error {
	id := strings.TrimSpace(deviceID)
	if id == "" {
		return errors.New("device_id is required")
	}
	nowMs := now.UnixMilli()
	_, err := db.ExecContext(ctx, `
		INSERT INTO devices (device_id, display_name, platform, created_at_ms, last_seen_ms)
		VALUES (?, ?, '', ?, ?)
		ON CONFLICT(device_id) DO UPDATE SET last_seen_ms = excluded.last_seen_ms
	`, id, id, nowMs, nowMs)
	return err
}

// GetDevice returns summary info for one device.
func GetDevice(ctx context.Context, db *sql.DB, deviceID string) (contracts.DeviceInfo, error) {
	var d contracts.DeviceInfo
	var createdMs, lastSeenMs int64
	err := db.QueryRowContext(ctx, `
		SELECT d.device_id, d.display_name, d.platform, d.created_at_ms, d.last_seen_ms,
		       (SELECT COUNT(*) FROM segments s WHERE s.device_id = d.device_id AND s.storage_state <> 'deleted'),
		       (SELECT COUNT(*) FROM frames f WHERE f.device_id = d.device_id)
		FROM devices d
		WHERE d.device_id = ?
	`, deviceID).Scan(&d.DeviceID, &d.DisplayName, &d.Platform, &createdMs, &lastSeenMs, &d.SegmentCount, &d.FrameCount)
	if err != nil {
		return d, err
	}
	d.CreatedAt = time.UnixMilli(createdMs).UTC().Format(time.RFC3339)
	d.LastSeenAt = time.UnixMilli(lastSeenMs).UTC().Format(time.RFC3339)
	return d, nil
}

// ListDevices returns all registered devices ordered by most recently seen.
func ListDevices(ctx context.Context, db *sql.DB) ([]contracts.DeviceInfo, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT d.device_id, d.display_name, d.platform, d.created_at_ms, d.last_seen_ms,
		       (SELECT COUNT(*) FROM segments s WHERE s.device_id = d.device_id AND s.storage_state <> 'deleted'),
		       (SELECT COUNT(*) FROM frames f WHERE f.device_id = d.device_id)
		FROM devices d
		ORDER BY d.last_seen_ms DESC, d.device_id ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]contracts.DeviceInfo, 0)
	for rows.Next() {
		var d contracts.DeviceInfo
		var createdMs, lastSeenMs int64
		if err := rows.Scan(&d.DeviceID, &d.DisplayName, &d.Platform, &createdMs, &lastSeenMs, &d.SegmentCount, &d.FrameCount); err != nil {
			return nil, err
		}
		d.CreatedAt = time.UnixMilli(createdMs).UTC().Format(time.RFC3339)
		d.LastSeenAt = time.UnixMilli(lastSeenMs).UTC().Format(time.RFC3339)
		out = append(out, d)
	}
	return out, rows.Err()
}

// CreateUploadSession inserts a new resumable upload session.
func CreateUploadSession(ctx context.Context, db *sql.DB, row UploadSessionRow) error {
	raw, err := json.Marshal(row.Manifest)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `
		INSERT INTO upload_sessions (
			upload_id, segment_id, device_id, manifest_json,
			chunk_size, total_parts, status, expires_at_ms, created_at_ms, updated_at_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, row.UploadID, row.SegmentID, row.DeviceID, string(raw),
		row.ChunkSize, row.TotalParts, row.Status, row.ExpiresAtMs, row.CreatedAtMs, row.UpdatedAtMs)
	return err
}

// FindOpenUploadSession returns the latest open, non-expired session for segmentID.
func FindOpenUploadSession(ctx context.Context, db *sql.DB, segmentID string, nowMs int64) (*UploadSessionRow, error) {
	return scanUploadSession(db.QueryRowContext(ctx, `
		SELECT upload_id, segment_id, device_id, manifest_json,
		       chunk_size, total_parts, status, expires_at_ms, created_at_ms, updated_at_ms
		FROM upload_sessions
		WHERE segment_id = ? AND status = 'open' AND expires_at_ms > ?
		ORDER BY created_at_ms DESC
		LIMIT 1
	`, segmentID, nowMs))
}

// GetUploadSession fetches one upload session by uploadID.
func GetUploadSession(ctx context.Context, db *sql.DB, uploadID string) (*UploadSessionRow, error) {
	return scanUploadSession(db.QueryRowContext(ctx, `
		SELECT upload_id, segment_id, device_id, manifest_json,
		       chunk_size, total_parts, status, expires_at_ms, created_at_ms, updated_at_ms
		FROM upload_sessions
		WHERE upload_id = ?
	`, uploadID))
}

func scanUploadSession(row *sql.Row) (*UploadSessionRow, error) {
	var s UploadSessionRow
	var manifestJSON string
	err := row.Scan(&s.UploadID, &s.SegmentID, &s.DeviceID, &manifestJSON,
		&s.ChunkSize, &s.TotalParts, &s.Status, &s.ExpiresAtMs, &s.CreatedAtMs, &s.UpdatedAtMs)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(manifestJSON), &s.Manifest); err != nil {
		return nil, fmt.Errorf("decode upload manifest: %w", err)
	}
	return &s, nil
}

// RecordUploadPart inserts or replaces one received part row.
func RecordUploadPart(ctx context.Context, db *sql.DB, p UploadPartRow) error {
	_, err := db.ExecContext(ctx, `
		INSERT INTO upload_parts (upload_id, part_index, size_bytes, sha256_hex, etag, received_at_ms)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(upload_id, part_index) DO UPDATE SET
			size_bytes     = excluded.size_bytes,
			sha256_hex     = excluded.sha256_hex,
			etag           = excluded.etag,
			received_at_ms = excluded.received_at_ms
	`, p.UploadID, p.PartIndex, p.SizeBytes, p.SHA256Hex, p.ETag, p.ReceivedAtMs)
	if err != nil {
		return err
	}
	_, _ = db.ExecContext(ctx, `UPDATE upload_sessions SET updated_at_ms = ? WHERE upload_id = ?`, p.ReceivedAtMs, p.UploadID)
	return nil
}

// ListUploadParts returns all received parts for uploadID ordered by part_index.
func ListUploadParts(ctx context.Context, db *sql.DB, uploadID string) ([]UploadPartRow, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT upload_id, part_index, size_bytes, sha256_hex, etag, received_at_ms
		FROM upload_parts
		WHERE upload_id = ?
		ORDER BY part_index ASC
	`, uploadID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UploadPartRow
	for rows.Next() {
		var p UploadPartRow
		if err := rows.Scan(&p.UploadID, &p.PartIndex, &p.SizeBytes, &p.SHA256Hex, &p.ETag, &p.ReceivedAtMs); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// MarkUploadCommitted marks an upload session committed and upserts the segment row.
func MarkUploadCommitted(ctx context.Context, db *sql.DB, uploadID string, seg SegmentRow) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO devices (device_id, display_name, platform, created_at_ms, last_seen_ms)
		VALUES (?, ?, '', ?, ?)
		ON CONFLICT(device_id) DO UPDATE SET last_seen_ms = excluded.last_seen_ms
	`, seg.DeviceID, seg.DeviceID, seg.UpdatedAtMs, seg.UpdatedAtMs); err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO segments (
			segment_id, device_id, display_id, start_ts_ms, end_ts_ms, codec,
			frame_count, width, height, plaintext_bytes, cipher_bytes,
			sha256_plain, sha256_cipher, encryption_mode, key_id, wrapped_dek,
			storage_state, remote_key, local_path, relay_error, relay_attempts,
			next_relay_ms, relayed_at_ms, created_at_ms, updated_at_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(segment_id) DO UPDATE SET
			device_id       = excluded.device_id,
			start_ts_ms     = excluded.start_ts_ms,
			end_ts_ms       = excluded.end_ts_ms,
			codec           = excluded.codec,
			frame_count     = excluded.frame_count,
			width           = excluded.width,
			height          = excluded.height,
			plaintext_bytes = excluded.plaintext_bytes,
			cipher_bytes    = excluded.cipher_bytes,
			sha256_plain    = excluded.sha256_plain,
			sha256_cipher   = excluded.sha256_cipher,
			encryption_mode = excluded.encryption_mode,
			key_id          = excluded.key_id,
			wrapped_dek     = excluded.wrapped_dek,
			storage_state   = excluded.storage_state,
			remote_key      = excluded.remote_key,
			local_path      = excluded.local_path,
			relay_error     = excluded.relay_error,
			updated_at_ms   = excluded.updated_at_ms
	`, seg.SegmentID, seg.DeviceID, seg.DisplayID, seg.StartTSMs, seg.EndTSMs, seg.Codec,
		seg.FrameCount, seg.Width, seg.Height, seg.PlaintextBytes, seg.CipherBytes,
		seg.SHA256Plain, seg.SHA256Cipher, seg.EncryptionMode, seg.KeyID, seg.WrappedDEK,
		seg.StorageState, seg.RemoteKey, seg.LocalPath, seg.RelayError, seg.RelayAttempts,
		seg.NextRelayMs, seg.RelayedAtMs, seg.CreatedAtMs, seg.UpdatedAtMs); err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE upload_sessions SET status = 'committed', updated_at_ms = ? WHERE upload_id = ?
	`, seg.UpdatedAtMs, uploadID); err != nil {
		return err
	}

	return tx.Commit()
}

// GetSegment loads one segment record by ID.
func GetSegment(ctx context.Context, db *sql.DB, segmentID string) (*SegmentRow, error) {
	return scanSegment(db.QueryRowContext(ctx, `
		SELECT segment_id, device_id, display_id, start_ts_ms, end_ts_ms, codec,
		       frame_count, width, height, plaintext_bytes, cipher_bytes,
		       sha256_plain, sha256_cipher, encryption_mode, key_id, wrapped_dek,
		       storage_state, remote_key, local_path, relay_error, relay_attempts,
		       next_relay_ms, relayed_at_ms, created_at_ms, updated_at_ms
		FROM segments
		WHERE segment_id = ?
	`, segmentID))
}

func scanSegment(row *sql.Row) (*SegmentRow, error) {
	var s SegmentRow
	err := row.Scan(
		&s.SegmentID, &s.DeviceID, &s.DisplayID, &s.StartTSMs, &s.EndTSMs, &s.Codec,
		&s.FrameCount, &s.Width, &s.Height, &s.PlaintextBytes, &s.CipherBytes,
		&s.SHA256Plain, &s.SHA256Cipher, &s.EncryptionMode, &s.KeyID, &s.WrappedDEK,
		&s.StorageState, &s.RemoteKey, &s.LocalPath, &s.RelayError, &s.RelayAttempts,
		&s.NextRelayMs, &s.RelayedAtMs, &s.CreatedAtMs, &s.UpdatedAtMs,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// ToManifest converts a SegmentRow back into wire SegmentManifest format.
func (s SegmentRow) ToManifest() contracts.SegmentManifest {
	return contracts.SegmentManifest{
		SchemaVersion:  1,
		SegmentID:      s.SegmentID,
		DeviceID:       s.DeviceID,
		DisplayID:      s.DisplayID,
		StartTime:      time.UnixMilli(s.StartTSMs).UTC(),
		EndTime:        time.UnixMilli(s.EndTSMs).UTC(),
		Codec:          s.Codec,
		FrameCount:     s.FrameCount,
		Width:          s.Width,
		Height:         s.Height,
		PlaintextBytes: s.PlaintextBytes,
		CipherBytes:    s.CipherBytes,
		SHA256Plain:    s.SHA256Plain,
		SHA256Cipher:   s.SHA256Cipher,
		EncryptionMode: s.EncryptionMode,
		KeyID:          s.KeyID,
		WrappedDEK:     s.WrappedDEK,
		StorageKey:     s.RemoteKey,
	}
}

// ToSummary converts a SegmentRow to API summary format.
func (s SegmentRow) ToSummary() contracts.SegmentSummary {
	out := contracts.SegmentSummary{
		SegmentID:      s.SegmentID,
		DeviceID:       s.DeviceID,
		DisplayID:      s.DisplayID,
		StartTime:      time.UnixMilli(s.StartTSMs).UTC().Format(time.RFC3339),
		EndTime:        time.UnixMilli(s.EndTSMs).UTC().Format(time.RFC3339),
		Codec:          s.Codec,
		FrameCount:     s.FrameCount,
		Width:          s.Width,
		Height:         s.Height,
		PlaintextBytes: s.PlaintextBytes,
		CipherBytes:    s.CipherBytes,
		SHA256Cipher:   s.SHA256Cipher,
		EncryptionMode: s.EncryptionMode,
		KeyID:          s.KeyID,
		StorageState:   s.StorageState,
		RemoteKey:      s.RemoteKey,
		RelayError:     s.RelayError,
		RelayAttempts:  s.RelayAttempts,
	}
	if s.RelayedAtMs > 0 {
		out.RelayedAt = time.UnixMilli(s.RelayedAtMs).UTC().Format(time.RFC3339)
	}
	if s.CreatedAtMs > 0 {
		out.CreatedAt = time.UnixMilli(s.CreatedAtMs).UTC().Format(time.RFC3339)
	}
	return out
}

// ListSegments returns non-deleted segments filtered optionally by deviceID and state.
func ListSegments(ctx context.Context, db *sql.DB, deviceID, state string, limit int) ([]SegmentRow, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var where []string
	var args []any
	if d := strings.TrimSpace(deviceID); d != "" {
		where = append(where, "device_id = ?")
		args = append(args, d)
	}
	if st := strings.TrimSpace(state); st != "" {
		where = append(where, "storage_state = ?")
		args = append(args, st)
	} else {
		where = append(where, "storage_state <> 'deleted'")
	}
	q := `SELECT segment_id, device_id, display_id, start_ts_ms, end_ts_ms, codec,
	             frame_count, width, height, plaintext_bytes, cipher_bytes,
	             sha256_plain, sha256_cipher, encryption_mode, key_id, wrapped_dek,
	             storage_state, remote_key, local_path, relay_error, relay_attempts,
	             next_relay_ms, relayed_at_ms, created_at_ms, updated_at_ms
	      FROM segments WHERE ` + strings.Join(where, " AND ") + ` ORDER BY start_ts_ms DESC LIMIT ?`
	args = append(args, limit)
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SegmentRow
	for rows.Next() {
		var s SegmentRow
		if err := rows.Scan(
			&s.SegmentID, &s.DeviceID, &s.DisplayID, &s.StartTSMs, &s.EndTSMs, &s.Codec,
			&s.FrameCount, &s.Width, &s.Height, &s.PlaintextBytes, &s.CipherBytes,
			&s.SHA256Plain, &s.SHA256Cipher, &s.EncryptionMode, &s.KeyID, &s.WrappedDEK,
			&s.StorageState, &s.RemoteKey, &s.LocalPath, &s.RelayError, &s.RelayAttempts,
			&s.NextRelayMs, &s.RelayedAtMs, &s.CreatedAtMs, &s.UpdatedAtMs,
		); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// ListSegmentsDueForRelay returns staged or failed segments ready for relay retry.
func ListSegmentsDueForRelay(ctx context.Context, db *sql.DB, nowMs int64, limit int) ([]SegmentRow, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := db.QueryContext(ctx, `
		SELECT segment_id, device_id, display_id, start_ts_ms, end_ts_ms, codec,
		       frame_count, width, height, plaintext_bytes, cipher_bytes,
		       sha256_plain, sha256_cipher, encryption_mode, key_id, wrapped_dek,
		       storage_state, remote_key, local_path, relay_error, relay_attempts,
		       next_relay_ms, relayed_at_ms, created_at_ms, updated_at_ms
		FROM segments
		WHERE storage_state IN ('staged', 'relay_failed')
		  AND local_path <> ''
		  AND next_relay_ms <= ?
		ORDER BY start_ts_ms ASC
		LIMIT ?
	`, nowMs, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SegmentRow
	for rows.Next() {
		var s SegmentRow
		if err := rows.Scan(
			&s.SegmentID, &s.DeviceID, &s.DisplayID, &s.StartTSMs, &s.EndTSMs, &s.Codec,
			&s.FrameCount, &s.Width, &s.Height, &s.PlaintextBytes, &s.CipherBytes,
			&s.SHA256Plain, &s.SHA256Cipher, &s.EncryptionMode, &s.KeyID, &s.WrappedDEK,
			&s.StorageState, &s.RemoteKey, &s.LocalPath, &s.RelayError, &s.RelayAttempts,
			&s.NextRelayMs, &s.RelayedAtMs, &s.CreatedAtMs, &s.UpdatedAtMs,
		); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// UpdateSegmentRelayState persists relay outcome or retry schedule.
func UpdateSegmentRelayState(ctx context.Context, db *sql.DB, segmentID, state, remoteKey, relayErr string, attempts int, nextRelayMs, relayedAtMs, nowMs int64) error {
	_, err := db.ExecContext(ctx, `
		UPDATE segments
		SET storage_state = ?, remote_key = ?, relay_error = ?,
		    relay_attempts = ?, next_relay_ms = ?, relayed_at_ms = ?, updated_at_ms = ?
		WHERE segment_id = ?
	`, state, remoteKey, relayErr, attempts, nextRelayMs, relayedAtMs, nowMs, segmentID)
	return err
}

// ResetAuthPausedRelay resets auth_paused segments back to staged for retry.
func ResetAuthPausedRelay(ctx context.Context, db *sql.DB, nowMs int64) (int64, error) {
	res, err := db.ExecContext(ctx, `
		UPDATE segments
		SET storage_state = 'staged', next_relay_ms = ?, relay_error = '', updated_at_ms = ?
		WHERE storage_state = 'auth_paused'
	`, nowMs, nowMs)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// UpsertFrames inserts or updates synced OCR frame metadata and refreshes frames_fts.
func UpsertFrames(ctx context.Context, db *sql.DB, defaultDeviceID string, frames []contracts.FrameRecord, now time.Time) (int, error) {
	if len(frames) == 0 {
		return 0, nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	nowMs := now.UnixMilli()
	count := 0

	for _, f := range frames {
		fid := strings.TrimSpace(f.FrameID)
		if fid == "" {
			continue
		}
		dev := strings.TrimSpace(f.DeviceID)
		if dev == "" {
			dev = strings.TrimSpace(defaultDeviceID)
		}
		if dev == "" {
			dev = "unknown-device"
		}
		tsMs := f.CapturedAt.UnixMilli()
		if f.CapturedAt.IsZero() {
			tsMs = nowMs
		}
		textHash := TextHash(f.OCRText)
		if textHash != "" {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO ocr_texts (text_hash, ocr_text) VALUES (?, ?)
				ON CONFLICT(text_hash) DO NOTHING
			`, textHash, f.OCRText); err != nil {
				return 0, err
			}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO devices (device_id, display_name, platform, created_at_ms, last_seen_ms)
			VALUES (?, ?, '', ?, ?)
			ON CONFLICT(device_id) DO UPDATE SET last_seen_ms = excluded.last_seen_ms
		`, dev, dev, nowMs, nowMs); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO frames (
				frame_id, segment_id, device_id, frame_index, ts_ms,
				app_name, app_bundle_id, window_title, dhash,
				ocr_engine, ocr_lang, ocr_text, text_hash, created_at_ms
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?)
			ON CONFLICT(frame_id) DO UPDATE SET
				segment_id    = excluded.segment_id,
				device_id     = excluded.device_id,
				frame_index   = excluded.frame_index,
				ts_ms         = excluded.ts_ms,
				app_name      = excluded.app_name,
				app_bundle_id = excluded.app_bundle_id,
				window_title  = excluded.window_title,
				dhash         = excluded.dhash,
				ocr_engine    = excluded.ocr_engine,
				ocr_lang      = excluded.ocr_lang,
				ocr_text      = '',
				text_hash     = excluded.text_hash
		`, fid, f.SegmentID, dev, f.FrameIndex, tsMs,
			f.AppName, f.AppBundleID, f.WindowTitle, int64(f.DHash),
			f.OCREngine, f.OCRLang, textHash, nowMs); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM frames_fts WHERE frame_id = ?`, fid); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO frames_fts (frame_id, app_name, window_title, ocr_tokens)
			VALUES (?, ?, ?, ?)
		`, fid, TokenizeForFTS(f.AppName), TokenizeForFTS(f.WindowTitle), TokenizeForFTS(f.OCRText)); err != nil {
			return 0, err
		}
		count++
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return count, nil
}

// InsertPauseEvents stores synced pause/resume events (idempotent on composite key).
func InsertPauseEvents(ctx context.Context, db *sql.DB, defaultDeviceID string, events []contracts.PauseEventRecord) (int, error) {
	if len(events) == 0 {
		return 0, nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	accepted := 0
	for _, e := range events {
		dev := strings.TrimSpace(e.DeviceID)
		if dev == "" {
			dev = strings.TrimSpace(defaultDeviceID)
		}
		if dev == "" || e.OccurredAt.IsZero() {
			continue
		}
		state := strings.TrimSpace(e.State)
		if state != "paused" && state != "resumed" {
			continue
		}
		res, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO pause_events (device_id, ts_ms, state, reason)
			VALUES (?, ?, ?, ?)
		`, dev, e.OccurredAt.UnixMilli(), state, strings.TrimSpace(e.Reason))
		if err != nil {
			return 0, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			accepted++
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return accepted, nil
}

// InsertOCRJob creates a persisted OCR job record.
func InsertOCRJob(ctx context.Context, db *sql.DB, j OCRJobRow) error {
	langsJSON, _ := json.Marshal(j.Languages)
	blocksJSON, _ := json.Marshal(j.Blocks)
	_, err := db.ExecContext(ctx, `
		INSERT INTO ocr_jobs (
			job_id, frame_id, device_id, captured_at_ms, app_name, window_title,
			languages_json, status, engine, full_text, blocks_json,
			image_path, image_mime, retention_hours, skip_index, expires_at_ms,
			latency_ms, error, created_at_ms, updated_at_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, j.JobID, j.FrameID, j.DeviceID, j.CapturedAtMs, j.AppName, j.WindowTitle,
		string(langsJSON), j.Status, j.Engine, j.FullText, string(blocksJSON),
		j.ImagePath, j.ImageMIME, j.RetentionHours, boolToInt(j.SkipIndex), j.ExpiresAtMs,
		j.LatencyMS, j.Error, j.CreatedAtMs, j.UpdatedAtMs)
	return err
}

// UpdateOCRJob updates status, recognized text/blocks, latency, error, and image path.
func UpdateOCRJob(ctx context.Context, db *sql.DB, j OCRJobRow) error {
	blocksJSON, _ := json.Marshal(j.Blocks)
	_, err := db.ExecContext(ctx, `
		UPDATE ocr_jobs
		SET status = ?, engine = ?, full_text = ?, blocks_json = ?,
		    image_path = ?, expires_at_ms = ?, latency_ms = ?, error = ?, updated_at_ms = ?
		WHERE job_id = ?
	`, j.Status, j.Engine, j.FullText, string(blocksJSON),
		j.ImagePath, j.ExpiresAtMs, j.LatencyMS, j.Error, j.UpdatedAtMs, j.JobID)
	return err
}

// GetOCRJob loads one OCR job by ID.
func GetOCRJob(ctx context.Context, db *sql.DB, jobID string) (*OCRJobRow, error) {
	var j OCRJobRow
	var langsJSON, blocksJSON string
	var skipIdx int
	err := db.QueryRowContext(ctx, `
		SELECT job_id, frame_id, device_id, captured_at_ms, app_name, window_title,
		       languages_json, status, engine, full_text, blocks_json,
		       image_path, image_mime, retention_hours, skip_index, expires_at_ms,
		       latency_ms, error, created_at_ms, updated_at_ms
		FROM ocr_jobs
		WHERE job_id = ?
	`, jobID).Scan(
		&j.JobID, &j.FrameID, &j.DeviceID, &j.CapturedAtMs, &j.AppName, &j.WindowTitle,
		&langsJSON, &j.Status, &j.Engine, &j.FullText, &blocksJSON,
		&j.ImagePath, &j.ImageMIME, &j.RetentionHours, &skipIdx, &j.ExpiresAtMs,
		&j.LatencyMS, &j.Error, &j.CreatedAtMs, &j.UpdatedAtMs,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	j.SkipIndex = skipIdx != 0
	_ = json.Unmarshal([]byte(langsJSON), &j.Languages)
	_ = json.Unmarshal([]byte(blocksJSON), &j.Blocks)
	return &j, nil
}

// ListUploadSessions returns recent upload sessions with received part counts.
func ListUploadSessions(ctx context.Context, db *sql.DB, deviceID, status string, limit int) ([]contracts.UploadSessionSummary, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var where []string
	var args []any
	if d := strings.TrimSpace(deviceID); d != "" {
		where = append(where, "u.device_id = ?")
		args = append(args, d)
	}
	if st := strings.TrimSpace(status); st != "" {
		where = append(where, "u.status = ?")
		args = append(args, st)
	}
	q := `
		SELECT u.upload_id, u.segment_id, u.device_id, u.chunk_size, u.total_parts,
		       (SELECT COUNT(*) FROM upload_parts p WHERE p.upload_id = u.upload_id),
		       u.status, u.expires_at_ms, u.created_at_ms, u.updated_at_ms
		FROM upload_sessions u
	`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY u.updated_at_ms DESC LIMIT ?"
	args = append(args, limit)
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]contracts.UploadSessionSummary, 0)
	for rows.Next() {
		var u contracts.UploadSessionSummary
		var expMs, crMs, upMs int64
		if err := rows.Scan(
			&u.UploadID, &u.SegmentID, &u.DeviceID, &u.ChunkSize, &u.TotalParts,
			&u.ReceivedParts, &u.Status, &expMs, &crMs, &upMs,
		); err != nil {
			return nil, err
		}
		u.ExpiresAt = time.UnixMilli(expMs).UTC().Format(time.RFC3339)
		u.CreatedAt = time.UnixMilli(crMs).UTC().Format(time.RFC3339)
		u.UpdatedAt = time.UnixMilli(upMs).UTC().Format(time.RFC3339)
		out = append(out, u)
	}
	return out, rows.Err()
}

// ListOCRJobs returns recent server-side OCR jobs ordered newest first.
func ListOCRJobs(ctx context.Context, db *sql.DB, deviceID, status string, limit int) ([]contracts.OCRJobSummary, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var where []string
	var args []any
	if d := strings.TrimSpace(deviceID); d != "" {
		where = append(where, "device_id = ?")
		args = append(args, d)
	}
	if st := strings.TrimSpace(status); st != "" {
		where = append(where, "status = ?")
		args = append(args, st)
	}
	q := `
		SELECT job_id, frame_id, device_id, captured_at_ms, app_name, window_title,
		       status, engine, full_text, blocks_json, latency_ms, error,
		       skip_index, retention_hours, created_at_ms, updated_at_ms
		FROM ocr_jobs
	`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY created_at_ms DESC LIMIT ?"
	args = append(args, limit)
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]contracts.OCRJobSummary, 0)
	for rows.Next() {
		var j contracts.OCRJobSummary
		var capMs, crMs, upMs int64
		var blocksJSON string
		var skipIdx int
		if err := rows.Scan(
			&j.JobID, &j.FrameID, &j.DeviceID, &capMs, &j.AppName, &j.WindowTitle,
			&j.Status, &j.Engine, &j.FullText, &blocksJSON, &j.LatencyMS, &j.Error,
			&skipIdx, &j.RetentionHours, &crMs, &upMs,
		); err != nil {
			return nil, err
		}
		j.SkipIndex = skipIdx != 0
		if capMs > 0 {
			j.CapturedAt = time.UnixMilli(capMs).UTC().Format(time.RFC3339)
		}
		j.CreatedAt = time.UnixMilli(crMs).UTC().Format(time.RFC3339)
		j.UpdatedAt = time.UnixMilli(upMs).UTC().Format(time.RFC3339)
		_ = json.Unmarshal([]byte(blocksJSON), &j.Blocks)
		out = append(out, j)
	}
	return out, rows.Err()
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
