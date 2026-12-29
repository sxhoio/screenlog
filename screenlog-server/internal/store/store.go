package store

import (
	"context"
	"database/sql"
	"fmt"

	_ "modernc.org/sqlite"
)

// SchemaSQL initializes the server SQLite WAL database including:
//   - devices, segments (opaque ciphertext metadata & relay state)
//   - upload_sessions & upload_parts (resumable chunked uploads)
//   - ocr_jobs (optional server-side OCR queue & short-lived temp image tracking)
//   - ocr_texts, frames, frames_fts (optional synced multi-device FTS5 index)
//   - pause_events (optional synced pause/resume intervals for timeline)
const SchemaSQL = `
PRAGMA journal_mode = WAL;
PRAGMA synchronous = NORMAL;
PRAGMA foreign_keys = ON;
PRAGMA busy_timeout = 5000;
PRAGMA auto_vacuum = INCREMENTAL;

CREATE TABLE IF NOT EXISTS devices (
    device_id      TEXT PRIMARY KEY,
    display_name   TEXT NOT NULL DEFAULT '',
    platform       TEXT NOT NULL DEFAULT '',
    created_at_ms  INTEGER NOT NULL,
    last_seen_ms   INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS segments (
    segment_id      TEXT PRIMARY KEY,
    device_id       TEXT NOT NULL REFERENCES devices(device_id),
    display_id      INTEGER NOT NULL DEFAULT 1,
    start_ts_ms     INTEGER NOT NULL,
    end_ts_ms       INTEGER NOT NULL,
    codec           TEXT NOT NULL DEFAULT '',
    frame_count     INTEGER NOT NULL DEFAULT 0,
    width           INTEGER NOT NULL DEFAULT 0,
    height          INTEGER NOT NULL DEFAULT 0,
    plaintext_bytes INTEGER NOT NULL DEFAULT 0,
    cipher_bytes    INTEGER NOT NULL DEFAULT 0,
    sha256_plain    TEXT NOT NULL DEFAULT '',
    sha256_cipher   TEXT NOT NULL,
    encryption_mode TEXT NOT NULL DEFAULT 'e2ee',
    key_id          TEXT NOT NULL DEFAULT '',
    wrapped_dek     TEXT NOT NULL DEFAULT '',
    storage_state   TEXT NOT NULL DEFAULT 'staged', -- staged|relayed|relay_failed|auth_paused|deleted
    remote_key      TEXT NOT NULL DEFAULT '',
    local_path      TEXT NOT NULL DEFAULT '',
    relay_error     TEXT NOT NULL DEFAULT '',
    relay_attempts  INTEGER NOT NULL DEFAULT 0,
    next_relay_ms   INTEGER NOT NULL DEFAULT 0,
    relayed_at_ms   INTEGER NOT NULL DEFAULT 0,
    created_at_ms   INTEGER NOT NULL,
    updated_at_ms   INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_srv_segments_dev_time ON segments(device_id, start_ts_ms);
CREATE INDEX IF NOT EXISTS idx_srv_segments_end_time ON segments(end_ts_ms);
CREATE INDEX IF NOT EXISTS idx_srv_segments_relay ON segments(storage_state, next_relay_ms);

CREATE TABLE IF NOT EXISTS upload_sessions (
    upload_id      TEXT PRIMARY KEY,
    segment_id     TEXT NOT NULL,
    device_id      TEXT NOT NULL,
    manifest_json  TEXT NOT NULL,
    chunk_size     INTEGER NOT NULL,
    total_parts    INTEGER NOT NULL,
    status         TEXT NOT NULL DEFAULT 'open', -- open|committed|expired
    expires_at_ms  INTEGER NOT NULL,
    created_at_ms  INTEGER NOT NULL,
    updated_at_ms  INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_srv_uploads_seg ON upload_sessions(segment_id, status);
CREATE INDEX IF NOT EXISTS idx_srv_uploads_exp ON upload_sessions(status, expires_at_ms);

CREATE TABLE IF NOT EXISTS upload_parts (
    upload_id      TEXT NOT NULL REFERENCES upload_sessions(upload_id) ON DELETE CASCADE,
    part_index     INTEGER NOT NULL,
    size_bytes     INTEGER NOT NULL,
    sha256_hex     TEXT NOT NULL,
    etag           TEXT NOT NULL,
    received_at_ms INTEGER NOT NULL,
    PRIMARY KEY (upload_id, part_index)
);

CREATE TABLE IF NOT EXISTS ocr_jobs (
    job_id          TEXT PRIMARY KEY,
    frame_id        TEXT NOT NULL,
    device_id       TEXT NOT NULL,
    captured_at_ms  INTEGER NOT NULL DEFAULT 0,
    app_name        TEXT NOT NULL DEFAULT '',
    window_title    TEXT NOT NULL DEFAULT '',
    languages_json  TEXT NOT NULL DEFAULT '[]',
    status          TEXT NOT NULL DEFAULT 'queued', -- queued|done|failed|purged
    engine          TEXT NOT NULL DEFAULT '',
    full_text       TEXT NOT NULL DEFAULT '',
    blocks_json     TEXT NOT NULL DEFAULT '[]',
    image_path      TEXT NOT NULL DEFAULT '',
    image_mime      TEXT NOT NULL DEFAULT '',
    retention_hours INTEGER NOT NULL DEFAULT 0,
    skip_index      INTEGER NOT NULL DEFAULT 0,
    expires_at_ms   INTEGER NOT NULL DEFAULT 0,
    latency_ms      INTEGER NOT NULL DEFAULT 0,
    error           TEXT NOT NULL DEFAULT '',
    created_at_ms   INTEGER NOT NULL,
    updated_at_ms   INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_srv_ocr_exp ON ocr_jobs(expires_at_ms);

CREATE TABLE IF NOT EXISTS ocr_texts (
    text_hash  TEXT PRIMARY KEY,
    ocr_text   TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS frames (
    frame_id      TEXT PRIMARY KEY,
    segment_id    TEXT NOT NULL DEFAULT '',
    device_id     TEXT NOT NULL,
    frame_index   INTEGER NOT NULL DEFAULT 0,
    ts_ms         INTEGER NOT NULL,
    app_name      TEXT NOT NULL DEFAULT '',
    app_bundle_id TEXT NOT NULL DEFAULT '',
    window_title  TEXT NOT NULL DEFAULT '',
    dhash         INTEGER NOT NULL DEFAULT 0,
    ocr_engine    TEXT NOT NULL DEFAULT '',
    ocr_lang      TEXT NOT NULL DEFAULT '',
    ocr_text      TEXT NOT NULL DEFAULT '',
    text_hash     TEXT NOT NULL DEFAULT '',
    created_at_ms INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_srv_frames_dev_ts ON frames(device_id, ts_ms);
CREATE INDEX IF NOT EXISTS idx_srv_frames_ts ON frames(ts_ms);
CREATE INDEX IF NOT EXISTS idx_srv_frames_seg ON frames(segment_id);
CREATE INDEX IF NOT EXISTS idx_srv_frames_text_hash ON frames(text_hash);

CREATE VIRTUAL TABLE IF NOT EXISTS frames_fts USING fts5(
    frame_id UNINDEXED,
    app_name,
    window_title,
    ocr_tokens,
    tokenize = 'unicode61 remove_diacritics 2'
);

CREATE TABLE IF NOT EXISTS pause_events (
    id        INTEGER PRIMARY KEY AUTOINCREMENT,
    device_id TEXT NOT NULL,
    ts_ms     INTEGER NOT NULL,
    state     TEXT NOT NULL, -- paused|resumed
    reason    TEXT NOT NULL DEFAULT '',
    UNIQUE(device_id, ts_ms, state, reason)
);

CREATE INDEX IF NOT EXISTS idx_srv_pause_dev_ts ON pause_events(device_id, ts_ms);
`

// Open creates or opens the server SQLite database and initializes the schema.
func Open(ctx context.Context, path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open server sqlite: %w", err)
	}
	db.SetMaxOpenConns(1) // SQLite single-writer safety
	if _, err := db.ExecContext(ctx, SchemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init server schema: %w", err)
	}
	return db, nil
}
