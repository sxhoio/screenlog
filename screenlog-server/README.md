# screenlog-server

Optional self-hosted companion server for **ScreenLog**:
- Mandatory Bearer token authentication (`SCREENLOG_SERVER_TOKEN`, constant-time compare; returns `503` when unset, `401` when missing/invalid).
- Idempotent resumable chunked ciphertext upload receiver (`/v1/segments/init`, `PUT /parts/{part}`, `/commit`) with per-part & full-segment SHA-256 verification.
- Optional cloud OCR job API (`/v1/ocr/jobs`, `GET /v1/ocr/jobs/{jobID}`) with pluggable workers (`external` HTTP microservice, `command` CLI wrapper, `disabled`, and `onnx_ppocrv5` stub explaining runtime/model requirements) and immediate temporary image deletion (`retention_hours=0`).
- Synced multi-device SQLite WAL + FTS5 full-text index (mixed CJK bigram/trigram + English prefix search) and activity timeline API (`/v1/index/frames`, `/v1/search`, `/v1/timeline`, `/v1/dates`, `/v1/day`).
- Optional ciphertext relay forwarder to **local directory**, **S3/R2/MinIO** (SigV4 + multipart), or **Google Drive v3** (OAuth PKCE + resumable) with background exponential-backoff retries (`2s → 5m`) and `auth_paused` handling.
- Automatic retention cleanup (expired upload sessions, expired OCR temp images, age cutoff, and disk-cap eviction of oldest segments).
- Minimalist embedded Web timeline & search UI at `/` (token gate stored in `sessionStorage`; all data endpoints require Bearer token).
- Token-authenticated **MCP Streamable HTTP** server at `/mcp` (`screenlog_get_moment`, `screenlog_search`, `screenlog_daily_timeline`, `screenlog_devices`, `screenlog_status`).
- `Dockerfile`, `docker-compose.yml`, and `.env.example` (default binding `127.0.0.1:48080`).

**Note:** `screenlog-client` works completely standalone; this server is strictly optional.

## Quick Start (Loopback Only)

```sh
export SCREENLOG_SERVER_TOKEN=$(openssl rand -hex 32)
go build -ldflags="-s -w" -o bin/screenlog-server ./cmd/screenlog-server
./bin/screenlog-server serve --addr 127.0.0.1:48080 --data-dir ~/.screenlog-server
```

## Subcommands

- `version` — print version
- `config` — print default JSON configuration
- `serve [--config file] [--addr 127.0.0.1:48080] [--data-dir dir]` — start HTTP API, Web UI, MCP, retention & relay loops
- `status [--config file] [--data-dir dir]` — inspect index and storage counts
- `prune [--config file] [--data-dir dir]` — run retention cleanup immediately
- `gdrive-auth [--config file] [--data-dir dir]` — run OAuth 2.0 + PKCE flow for optional Google Drive relay

## Tests

```sh
go test ./...
```

## Verification Status

- Tested locally on macOS arm64: config, SQLite FTS5/CJK search & timeline, retention cleanup, resumable chunked upload + resume + SHA-256 verification + idempotency, external HTTP OCR worker + immediate temp image cleanup, local & mock-S3 relay, Bearer auth (`503`/`401`/`200`), real MCP Streamable HTTP client SDK calls, embedded Web UI shell, and live `127.0.0.1` server smoke test.
- **Not verified**: Docker image build (`docker-compose.yml` syntax validated via `docker-compose config`, image build skipped to avoid pulling base images onto disk), real `PP-OCRv5` ONNX model inference (no model weights downloaded), real S3/R2/MinIO bucket credentials, real Google Drive OAuth authorization.
