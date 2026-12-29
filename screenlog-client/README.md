# screenlog-client

Standalone cross-platform desktop client for **ScreenLog**: captures screen changes, runs local OCR on uncompressed frames, encodes segmented video (`hevc_videotoolbox` / `libsvtav1`), indexes OCR text into local SQLite FTS5, encrypts segments client-side (`SLG1` AES-256-GCM), and exposes a local MCP server (`stdio` and `127.0.0.1` Streamable HTTP).

See `../docs/ARCHITECTURE.md` for full design, benchmark data, API contracts, and encryption model, and `../docs/USAGE.md` for one-click start/stop/verify scripts (`../scripts/start.sh`, `../scripts/stop.sh`, `../scripts/verify.sh`).

## Layout

- `cmd/screenlog-client/` — CLI entrypoint (`run`, `serve`, `version`, `config`, `check-permission`, `record`, `status`, `storage-status`, `upload-now`, `sync-now`, `gdrive-auth`, `verify-segment`, `ocr`, `search`, `timeline`, `prune`, `recover`, `mcp-stdio`, `mcp-http`, `serve-stub`)
- `internal/config/` — runtime configuration loading/validation & defaults (30-day retention, 20 GiB cap, 2 GiB free-space floor, excluded apps/bundle IDs, OCR queue settings, configurable Google Drive client ID)
- `internal/contracts/` — client-server wire contracts (`v1`)
- `internal/capture/` — capture interface, `dHash64` deduplicator, excluded-app filter, multi-reason pause state machine, and macOS Swift helper supervisor
- `internal/ocr/` — pluggable OCR interface (`local_vision` persistent Vision daemon, `cloud_relay` self-hosted server worker, stubs for `local_windows` / `local_onnx`) and non-blocking async worker queue
- `internal/codec/` — fragmented MP4 encoders (native macOS `VideoToolbox` HEVC `hvc1` via helper + cross-platform `ffmpeg` fallback) and pure-Go ISO BMFF validator
- `internal/crypto/` — `SLG1` chunked AES-256-GCM + HKDF-SHA256 DEK derivation
- `internal/index/` — SQLite WAL + FTS5 schema v2 with mixed CJK bigram/trigram tokenization, content-addressed `ocr_texts` deduplication, consecutive duplicate-frame merging, retention-safe canonical promotion, and `SearchFrames` / `GetMoment` / `GetDailyTimeline` queries
- `internal/retention/` — retention-age and disk-cap oldest-first pruner (with orphan cleanup and incremental vacuum)
- `internal/recorder/` — background recorder pipeline with integrated async OCR queue, single-instance lock, crash recovery journal, and status snapshot
- `internal/storage/` — storage backends (`local`, S3-compatible with pure-Go SigV4 + multipart upload, Google Drive v3 with configurable `client_id` + OAuth PKCE + resumable upload), fail-closed pre-upload `SLG1` encryption, durable offline upload queue (`upload_queue`) with jittered exponential backoff, `401/403` auth-pause, crash recovery, and pre/post-upload SHA-256 integrity verification
- `internal/mcp/` — compact, AI-friendly MCP server (`stdio` + loopback-only `127.0.0.1` Streamable HTTP) using official Go SDK with strict `Host`/`Origin` DNS-rebinding guards
- `internal/autostart/` — OS launch-at-login manager (macOS `~/Library/LaunchAgents/com.screenlog.client.plist`; Windows Run registry stub unverified)
- `internal/tray/` — menu bar / system tray controller (macOS `NSStatusItem` via `screenlog-darwin-helper --tray`; Windows `Shell_NotifyIconW` stub unverified)
- `internal/webui/` — minimalist localhost-only (`127.0.0.1`) timeline, keyword search, and settings web UI with hardware/ffmpeg JPEG frame extraction, LRU cache, and CSRF origin guard
- `platform/darwin/helper/` — native Swift helper (`ScreenCaptureKit`, `AVAssetWriter` VideoToolbox HEVC fragmented MP4, `AVAssetImageGenerator` exact frame extraction, persistent `Vision` OCR daemon, `NSStatusItem` tray menu, lock/sleep/display-off observers)
- `platform/windows/` — Windows adapter notes (unverified on macOS)

## Build & Test

```sh
swiftc -O -o bin/screenlog-darwin-helper platform/darwin/helper/main.swift \
  -framework Accelerate -framework AppKit -framework AVFoundation \
  -framework CoreGraphics -framework CoreMedia -framework CoreVideo \
  -framework Foundation -framework ImageIO -framework ScreenCaptureKit \
  -framework UniformTypeIdentifiers -framework VideoToolbox -framework Vision
go test -race ./...
go build -ldflags="-s -w" -o bin/screenlog-client ./cmd/screenlog-client
```

## MCP Server Integration

`screenlog-client` exposes a local MCP server over both **stdio** and **loopback-only Streamable HTTP** (`127.0.0.1` / `[::1]` / `localhost`). Standalone `mcp-stdio` and `mcp-http` open `index.db` in read-only mode (`PRAGMA query_only = ON`) so they never contend with or mutate the active recorder.

### Tools (Compact, AI-Friendly Output)

All tools are marked `readOnlyHint: true`, deduplicate repeated OCR lines/frames, cap text sizes to stay token-efficient, and return both concise human-readable text (`content`) and a compact JSON object (`structuredContent`).

| Tool | Purpose | Key Parameters |
| --- | --- | --- |
| `screenlog_get_moment` | Ask what was on screen at a specific timestamp | `timestamp` (RFC3339, required), `window_sec` (default `60`, max `3600`), `max_chars` (default `1200`, max `4000`) |
| `screenlog_search` | Full-text keyword search (CJK + English + multilingual) with duplicate merging and centered snippets | `query` (required), `start_time`, `end_time`, `app_name`, `limit` (default `20`, max `100`), `snippet_chars` (default `200`, max `600`) |
| `screenlog_daily_timeline` | Merged, deduplicated daily activity timeline with per-app duration totals and pause intervals | `date` (`YYYY-MM-DD`, required), `timezone` (IANA, default local), `min_block_sec` (default `30`), `max_blocks` (default `80`), `max_summary_chars` (default `160`) |
| `screenlog_status` | Index counts, OCR dedup metrics, retention/disk cap, and upload queue depth | none |

### Starting the Server

```sh
# 1) stdio transport (recommended for desktop AI clients; stdout is strictly JSON-RPC)
screenlog-client mcp-stdio
# optional flags: --config /path/to/config.json --data-dir ~/.screenlog

# 2) Standalone loopback Streamable HTTP server (default: http://127.0.0.1:47890/mcp)
screenlog-client mcp-http
# optional flags: --addr 127.0.0.1:47890 --data-dir ~/.screenlog --stateless --json-response
# health check: GET http://127.0.0.1:47890/healthz
```

> Non-loopback bind addresses (such as `0.0.0.0:47890`, `:47890`, or LAN IPs) are refused. HTTP requests with non-loopback `Host` or `Origin` headers receive `403 Forbidden` to prevent browser DNS-rebinding attacks.
> When `screenlog-client run` or `screenlog-client serve` is already running, `/mcp` is also mounted on the Web UI loopback address (default `http://127.0.0.1:47891/mcp`).

### Client Setup Examples

#### Desktop MCP Client (`stdio`)

```json
{
  "mcpServers": {
    "screenlog": {
      "command": "/path/to/screenlog-client",
      "args": ["mcp-stdio"]
    }
  }
}
```

#### Cursor (`.cursor/mcp.json`, stdio or HTTP)

```json
{
  "mcpServers": {
    "screenlog": {
      "command": "/path/to/screenlog-client",
      "args": ["mcp-stdio"]
    }
  }
}
```

Or connect to the running HTTP endpoint:

```json
{
  "mcpServers": {
    "screenlog": {
      "url": "http://127.0.0.1:47890/mcp"
    }
  }
}
```

#### CLI MCP Client (stdio or HTTP)

Connect your MCP-compatible CLI client either via `stdio`:

```sh
/path/to/screenlog-client mcp-stdio
```

Or via Streamable HTTP (with `screenlog-client mcp-http` running):

```sh
http://127.0.0.1:47890/mcp
```

#### Quick `curl` Check (stateless JSON mode)

Start `screenlog-client mcp-http --stateless --json-response`, then:

```sh
curl -s http://127.0.0.1:47890/healthz

curl -s -X POST http://127.0.0.1:47890/mcp \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}'
```

*(If your recordings are stored in a custom folder, append `"--data-dir", "/your/path"` to the stdio `args` or pass `--data-dir /your/path` when launching `mcp-http`.)*

## Storage Backends, Client Encryption & Offline Upload Queue

- **Local (`local`)**: default standalone mode stores segments in `~/.screenlog/segments`. Setting `local_backup_dir` enables encrypted backup sync + manifest writes + SHA-256 verification into a second local directory/NAS mount.
- **S3-compatible (`s3`)**: supports Amazon S3, Cloudflare R2, MinIO, and any S3-compatible endpoint via pure-Go AWS SigV4 (`AWS4-HMAC-SHA256`), path-style or virtual-hosted addressing, Multipart Upload with `ListParts` resume, `HeadObject` size/metadata verification, and companion `.manifest.json` (no OCR plaintext). Credentials are read solely from environment variables (`AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, optional `AWS_SESSION_TOKEN`, customizable via `s3.access_key_env` / `s3.secret_key_env` / `s3.session_token_env`).
- **Google Drive v3 (`gdrive`)**: uses OAuth 2.0 Desktop App + PKCE (`S256`) loopback callback and `uploadType=resumable` (`308 Resume Incomplete` + `Content-Range` offset resume). Set your own `gdrive.client_id` in `config.json` (no credentials are bundled). Run `screenlog-client gdrive-auth` to authorize and persist the token (`0600`). *Note: live Google Drive OAuth and real cloud upload remain unverified without a real user account.*
- **Client-side encryption (`SLG1`)**: any plaintext segment is encrypted with per-segment HKDF-SHA256 DEK + chunked AES-256-GCM before upload (`SCREENLOG_MASTER_KEY`, 64 hex chars). Remote uploads fail closed if no master key is set — plaintext MP4 never leaves the machine.
- **Offline queue & integrity**: durable SQLite `upload_queue` (`pending` → `uploading` → `uploaded` / `failed` / `auth_paused`), crash recovery preserving `session_uri`, exponential backoff `2s → 5m` with ±20% jitter, automatic pause on `401/403`, wakeup on network recovery, and pre/post-upload byte size + SHA-256 checks.

```sh
screenlog-client storage-status --check
screenlog-client upload-now [--retry-failed] [--retry-auth]
screenlog-client sync-now [--retry-auth]
screenlog-client gdrive-auth
screenlog-client verify-segment --id <segment_id> [--remote]
```

## Optional Server Connection & Index Sync

- **`storage_mode = "relay"`**: uploads client-side `SLG1`-encrypted video segments via resumable chunked upload to `screenlog-server` (`/v1/segments/*`). Token is read solely from the env var named by `server_token_env` (default `SCREENLOG_SERVER_TOKEN`) and never stored in `config.json`.
- **`server_sync_index` (default `false`)**: **opt-in plaintext OCR index sync** (`POST /v1/index/frames`). When enabled, finalized OCR text, app names, window titles, and pause events are pushed in durable batches with exponential backoff (`2s → 5m`), restart resume, `auth_paused` handling on `401/403`, and idempotent server upserts (video segments remain E2EE encrypted). Because OCR text is sent in **plaintext** to your server, leave this `false` unless you want server Web timeline, multi-device search, and server MCP.
- **`cloud_relay` OCR privacy boundary**: when `server_sync_index = false`, `cloud_relay` sends `skip_index: true` so the server returns OCR JSON and immediately deletes the temporary image (`retention_hours = 0`) without storing OCR text in `frames` / `frames_fts`. When `server_sync_index = true`, `skip_index` is `false` so OCR results can be indexed immediately alongside batched frame/pause sync.
- **Retention**: deleting or expiring data on the client only removes **local** copies to protect client disk. Server-side segments, frames, and pause events are retained and pruned independently by `screenlog-server`'s own `retention_days` / `max_disk_bytes` policy.
