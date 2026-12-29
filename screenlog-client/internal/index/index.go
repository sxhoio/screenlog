package index

import (
	"context"
	"database/sql"
	"fmt"

	_ "modernc.org/sqlite"
)

// SchemaSQL initializes the local SQLite database with WAL mode, metadata
// tables, content-addressed OCR text deduplication, upload queue, and an FTS5
// full-text index supporting mixed CJK bigrams/trigrams and multilingual text.
const SchemaSQL = `
PRAGMA auto_vacuum = INCREMENTAL;
PRAGMA journal_mode = WAL;
PRAGMA synchronous = NORMAL;
PRAGMA foreign_keys = ON;
PRAGMA busy_timeout = 5000;

CREATE TABLE IF NOT EXISTS segments (
    segment_id      TEXT PRIMARY KEY,
    device_id       TEXT NOT NULL,
    display_id      INTEGER NOT NULL DEFAULT 1,
    start_ts_ms     INTEGER NOT NULL,
    end_ts_ms       INTEGER NOT NULL,
    codec           TEXT NOT NULL,
    frame_count     INTEGER NOT NULL DEFAULT 0,
    width           INTEGER NOT NULL DEFAULT 0,
    height          INTEGER NOT NULL DEFAULT 0,
    local_path      TEXT NOT NULL,
    plaintext_bytes INTEGER NOT NULL DEFAULT 0,
    cipher_bytes    INTEGER NOT NULL DEFAULT 0,
    sha256_plain    TEXT NOT NULL DEFAULT '',
    sha256_cipher   TEXT NOT NULL DEFAULT '',
    upload_state    TEXT NOT NULL DEFAULT 'local', -- local|pending|uploading|uploaded|failed
    remote_key      TEXT NOT NULL DEFAULT '',
    deleted_local   INTEGER NOT NULL DEFAULT 0,
    created_at_ms   INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_segments_time ON segments(start_ts_ms, end_ts_ms);
CREATE INDEX IF NOT EXISTS idx_segments_upload ON segments(upload_state);

CREATE TABLE IF NOT EXISTS ocr_texts (
    text_hash  TEXT PRIMARY KEY,
    ocr_text   TEXT NOT NULL,
    ocr_tokens TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS frames (
    frame_id        TEXT PRIMARY KEY,
    segment_id      TEXT NOT NULL REFERENCES segments(segment_id) ON DELETE CASCADE,
    frame_index     INTEGER NOT NULL,
    ts_ms           INTEGER NOT NULL,
    app_name        TEXT NOT NULL DEFAULT '',
    app_bundle_id   TEXT NOT NULL DEFAULT '',
    window_title    TEXT NOT NULL DEFAULT '',
    dhash           INTEGER NOT NULL DEFAULT 0,
    ocr_engine      TEXT NOT NULL DEFAULT '',
    ocr_lang        TEXT NOT NULL DEFAULT '',
    ocr_text        TEXT NOT NULL DEFAULT '',
    ocr_tokens      TEXT NOT NULL DEFAULT '',
    ocr_status      TEXT NOT NULL DEFAULT 'done', -- pending|done|failed|skipped
    text_hash       TEXT NOT NULL DEFAULT '',
    dup_of_frame_id TEXT NOT NULL DEFAULT '',
    repeat_count    INTEGER NOT NULL DEFAULT 1,
    ocr_latency_ms  INTEGER NOT NULL DEFAULT 0,
    ocr_error       TEXT NOT NULL DEFAULT '',
    server_synced   INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_frames_ts ON frames(ts_ms);
CREATE INDEX IF NOT EXISTS idx_frames_seg ON frames(segment_id, frame_index);
CREATE INDEX IF NOT EXISTS idx_frames_app_ts ON frames(app_name, ts_ms);

CREATE VIRTUAL TABLE IF NOT EXISTS frames_fts USING fts5(
    frame_id UNINDEXED,
    app_name,
    window_title,
    ocr_tokens,
    tokenize = 'unicode61 remove_diacritics 2'
);

CREATE TABLE IF NOT EXISTS pause_events (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    ts_ms         INTEGER NOT NULL,
    state         TEXT NOT NULL, -- paused|resumed
    reason        TEXT NOT NULL DEFAULT '',
    server_synced INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_pause_ts ON pause_events(ts_ms);

CREATE TABLE IF NOT EXISTS upload_queue (
    segment_id      TEXT PRIMARY KEY REFERENCES segments(segment_id) ON DELETE CASCADE,
    backend         TEXT NOT NULL, -- local|s3|gdrive|relay
    status          TEXT NOT NULL DEFAULT 'pending', -- pending|uploading|uploaded|failed|auth_paused
    attempts        INTEGER NOT NULL DEFAULT 0,
    next_retry_ms   INTEGER NOT NULL DEFAULT 0,
    session_uri     TEXT NOT NULL DEFAULT '',
    last_error      TEXT NOT NULL DEFAULT '',
    last_http_code  INTEGER NOT NULL DEFAULT 0,
    cipher_path     TEXT NOT NULL DEFAULT '',
    cipher_bytes    INTEGER NOT NULL DEFAULT 0,
    sha256_plain    TEXT NOT NULL DEFAULT '',
    sha256_cipher   TEXT NOT NULL DEFAULT '',
    remote_key      TEXT NOT NULL DEFAULT '',
    updated_at_ms   INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS server_sync_state (
    id              INTEGER PRIMARY KEY CHECK (id = 1),
    status          TEXT NOT NULL DEFAULT 'idle', -- idle|syncing|backoff|auth_paused
    attempts        INTEGER NOT NULL DEFAULT 0,
    next_retry_ms   INTEGER NOT NULL DEFAULT 0,
    last_sync_at_ms INTEGER NOT NULL DEFAULT 0,
    last_error      TEXT NOT NULL DEFAULT '',
    last_http_code  INTEGER NOT NULL DEFAULT 0,
    synced_frames   INTEGER NOT NULL DEFAULT 0,
    synced_pauses   INTEGER NOT NULL DEFAULT 0,
    updated_at_ms   INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS schema_meta (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

INSERT OR IGNORE INTO schema_meta(key, value) VALUES ('schema_version', '4');
`

// Open opens (or creates) the SQLite index database, applies SchemaSQL, and
// migrates any pre-existing v1 database safely to v2.
func Open(ctx context.Context, path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// Limit connection pool to 1 writer connection for predictable WAL locking.
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, SchemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}
	if err := migrateSchema(ctx, db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}
	return db, nil
}

// OpenReadOnly opens an existing SQLite index database strictly for read queries
// (PRAGMA query_only = ON, busy_timeout = 5000) without running schema DDL or
// write migrations, avoiding lock contention with a live recorder process.
func OpenReadOnly(ctx context.Context, path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite read-only: %w", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, `
		PRAGMA busy_timeout = 5000;
		PRAGMA query_only = ON;
	`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("configure read-only sqlite: %w", err)
	}
	// Verify the core table exists so uninitialized files fail cleanly.
	var name string
	if err := db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'frames'`).Scan(&name); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("index database not initialized: %w", err)
	}
	return db, nil
}

func migrateSchema(ctx context.Context, db *sql.DB) error {
	existing, err := tableColumns(ctx, db, "frames")
	if err != nil {
		return err
	}
	additions := []struct {
		name string
		ddl  string
	}{
		{"text_hash", `ALTER TABLE frames ADD COLUMN text_hash TEXT NOT NULL DEFAULT ''`},
		{"dup_of_frame_id", `ALTER TABLE frames ADD COLUMN dup_of_frame_id TEXT NOT NULL DEFAULT ''`},
		{"repeat_count", `ALTER TABLE frames ADD COLUMN repeat_count INTEGER NOT NULL DEFAULT 1`},
		{"ocr_latency_ms", `ALTER TABLE frames ADD COLUMN ocr_latency_ms INTEGER NOT NULL DEFAULT 0`},
		{"ocr_error", `ALTER TABLE frames ADD COLUMN ocr_error TEXT NOT NULL DEFAULT ''`},
		{"server_synced", `ALTER TABLE frames ADD COLUMN server_synced INTEGER NOT NULL DEFAULT 0`},
	}
	for _, col := range additions {
		if !existing[col.name] {
			if _, err := db.ExecContext(ctx, col.ddl); err != nil {
				return fmt.Errorf("add column frames.%s: %w", col.name, err)
			}
		}
	}
	uqExisting, err := tableColumns(ctx, db, "upload_queue")
	if err != nil {
		return err
	}
	uqAdditions := []struct {
		name string
		ddl  string
	}{
		{"last_http_code", `ALTER TABLE upload_queue ADD COLUMN last_http_code INTEGER NOT NULL DEFAULT 0`},
		{"cipher_path", `ALTER TABLE upload_queue ADD COLUMN cipher_path TEXT NOT NULL DEFAULT ''`},
		{"cipher_bytes", `ALTER TABLE upload_queue ADD COLUMN cipher_bytes INTEGER NOT NULL DEFAULT 0`},
		{"sha256_plain", `ALTER TABLE upload_queue ADD COLUMN sha256_plain TEXT NOT NULL DEFAULT ''`},
		{"sha256_cipher", `ALTER TABLE upload_queue ADD COLUMN sha256_cipher TEXT NOT NULL DEFAULT ''`},
		{"remote_key", `ALTER TABLE upload_queue ADD COLUMN remote_key TEXT NOT NULL DEFAULT ''`},
	}
	for _, col := range uqAdditions {
		if !uqExisting[col.name] {
			if _, err := db.ExecContext(ctx, col.ddl); err != nil {
				return fmt.Errorf("add column upload_queue.%s: %w", col.name, err)
			}
		}
	}
	peExisting, err := tableColumns(ctx, db, "pause_events")
	if err != nil {
		return err
	}
	if !peExisting["server_synced"] {
		if _, err := db.ExecContext(ctx, `ALTER TABLE pause_events ADD COLUMN server_synced INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("add column pause_events.server_synced: %w", err)
		}
	}
	postIndexes := []string{
		`CREATE INDEX IF NOT EXISTS idx_frames_text_hash ON frames(text_hash)`,
		`CREATE INDEX IF NOT EXISTS idx_frames_dup_of ON frames(dup_of_frame_id)`,
		`CREATE INDEX IF NOT EXISTS idx_frames_ocr_status ON frames(ocr_status)`,
		`CREATE INDEX IF NOT EXISTS idx_frames_server_synced ON frames(server_synced, ocr_status, ts_ms)`,
		`CREATE INDEX IF NOT EXISTS idx_pause_server_synced ON pause_events(server_synced, id)`,
		`CREATE INDEX IF NOT EXISTS idx_upload_queue_status_retry ON upload_queue(status, next_retry_ms)`,
	}
	for _, ddl := range postIndexes {
		if _, err := db.ExecContext(ctx, ddl); err != nil {
			return fmt.Errorf("create index: %w", err)
		}
	}
	_, err = db.ExecContext(ctx, `INSERT OR REPLACE INTO schema_meta(key, value) VALUES ('schema_version', '4')`)
	return err
}

func tableColumns(ctx context.Context, db *sql.DB, table string) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols := make(map[string]bool)
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols[name] = true
	}
	return cols, rows.Err()
}
