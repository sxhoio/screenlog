package store

import (
	"context"
	"database/sql"
	"fmt"

	_ "modernc.org/sqlite"
)

// SchemaSQL initializes the server metadata database. In E2EE mode the server
// stores only segment manifests and opaque ciphertext object pointers.
const SchemaSQL = `
PRAGMA journal_mode = WAL;
PRAGMA synchronous = NORMAL;
PRAGMA foreign_keys = ON;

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
    start_ts_ms     INTEGER NOT NULL,
    end_ts_ms       INTEGER NOT NULL,
    codec           TEXT NOT NULL,
    frame_count     INTEGER NOT NULL DEFAULT 0,
    cipher_bytes    INTEGER NOT NULL DEFAULT 0,
    sha256_cipher   TEXT NOT NULL,
    encryption_mode TEXT NOT NULL,
    key_id          TEXT NOT NULL DEFAULT '',
    storage_state   TEXT NOT NULL DEFAULT 'staged', -- staged|relayed|deleted
    remote_key      TEXT NOT NULL DEFAULT '',
    created_at_ms   INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_srv_segments_dev_time ON segments(device_id, start_ts_ms);

CREATE TABLE IF NOT EXISTS ocr_jobs (
    job_id        TEXT PRIMARY KEY,
    frame_id      TEXT NOT NULL,
    device_id     TEXT NOT NULL,
    status        TEXT NOT NULL DEFAULT 'queued', -- queued|done|failed|purged
    engine        TEXT NOT NULL DEFAULT '',
    latency_ms    INTEGER NOT NULL DEFAULT 0,
    error         TEXT NOT NULL DEFAULT '',
    created_at_ms INTEGER NOT NULL,
    updated_at_ms INTEGER NOT NULL
);
`

// Open creates or opens the server SQLite database.
func Open(ctx context.Context, path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open server sqlite: %w", err)
	}
	if _, err := db.ExecContext(ctx, SchemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init server schema: %w", err)
	}
	return db, nil
}
