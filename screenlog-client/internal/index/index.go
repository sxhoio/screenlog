package index

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"unicode"

	_ "modernc.org/sqlite"
)

// SchemaSQL initializes the local SQLite database with WAL mode, metadata
// tables, upload queue, and an FTS5 full-text index supporting CJK bigrams.
const SchemaSQL = `
PRAGMA auto_vacuum = INCREMENTAL;
PRAGMA journal_mode = WAL;
PRAGMA synchronous = NORMAL;
PRAGMA foreign_keys = ON;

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

CREATE TABLE IF NOT EXISTS frames (
    frame_id      TEXT PRIMARY KEY,
    segment_id    TEXT NOT NULL REFERENCES segments(segment_id) ON DELETE CASCADE,
    frame_index   INTEGER NOT NULL,
    ts_ms         INTEGER NOT NULL,
    app_name      TEXT NOT NULL DEFAULT '',
    app_bundle_id TEXT NOT NULL DEFAULT '',
    window_title  TEXT NOT NULL DEFAULT '',
    dhash         INTEGER NOT NULL DEFAULT 0,
    ocr_engine    TEXT NOT NULL DEFAULT '',
    ocr_lang      TEXT NOT NULL DEFAULT '',
    ocr_text      TEXT NOT NULL DEFAULT '',
    ocr_tokens    TEXT NOT NULL DEFAULT '',
    ocr_status    TEXT NOT NULL DEFAULT 'done' -- pending|done|failed|skipped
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
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    ts_ms       INTEGER NOT NULL,
    state       TEXT NOT NULL, -- paused|resumed
    reason      TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_pause_ts ON pause_events(ts_ms);

CREATE TABLE IF NOT EXISTS upload_queue (
    segment_id      TEXT PRIMARY KEY REFERENCES segments(segment_id) ON DELETE CASCADE,
    backend         TEXT NOT NULL, -- s3|gdrive|relay
    status          TEXT NOT NULL DEFAULT 'pending',
    attempts        INTEGER NOT NULL DEFAULT 0,
    next_retry_ms   INTEGER NOT NULL DEFAULT 0,
    session_uri     TEXT NOT NULL DEFAULT '',
    last_error      TEXT NOT NULL DEFAULT '',
    updated_at_ms   INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS schema_meta (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

INSERT OR IGNORE INTO schema_meta(key, value) VALUES ('schema_version', '1');
`

// Open opens (or creates) the SQLite index database and applies SchemaSQL.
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
	return db, nil
}

// TokenizeForFTS emits whitespace-separated tokens preserving Latin words and
// adding overlapping CJK bigrams so FTS5 unicode61 finds Chinese/Japanese/Korean
// substrings accurately without needing a heavy external tokenizer.
func TokenizeForFTS(s string) string {
	var out strings.Builder
	var cjk []rune
	flushCJK := func() {
		if len(cjk) == 0 {
			return
		}
		if out.Len() > 0 {
			out.WriteByte(' ')
		}
		if len(cjk) == 1 {
			out.WriteRune(cjk[0])
		} else {
			for i := 0; i < len(cjk)-1; i++ {
				if i > 0 {
					out.WriteByte(' ')
				}
				out.WriteRune(cjk[i])
				out.WriteRune(cjk[i+1])
			}
		}
		cjk = cjk[:0]
	}

	var word []rune
	flushWord := func() {
		if len(word) == 0 {
			return
		}
		if out.Len() > 0 {
			out.WriteByte(' ')
		}
		out.WriteString(strings.ToLower(string(word)))
		word = word[:0]
	}

	for _, r := range s {
		if isCJK(r) {
			flushWord()
			cjk = append(cjk, r)
		} else if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			flushCJK()
			word = append(word, r)
		} else {
			flushCJK()
			flushWord()
		}
	}
	flushCJK()
	flushWord()
	return out.String()
}

func isCJK(r rune) bool {
	return (r >= 0x4E00 && r <= 0x9FFF) || // CJK Unified Ideographs
		(r >= 0x3400 && r <= 0x4DBF) || // Extension A
		(r >= 0x3040 && r <= 0x30FF) || // Hiragana & Katakana
		(r >= 0xAC00 && r <= 0xD7AF) // Hangul Syllables
}
