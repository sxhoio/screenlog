# screenlog-server

Optional self-hosted companion server for **ScreenLog**: receives chunked encrypted video segments, optionally runs server-side cloud OCR (`PP-OCRv5` ONNX worker), relays opaque ciphertext to S3/R2/MinIO or Google Drive, and exposes a Bearer-token-protected MCP Streamable HTTP endpoint.

**Note:** `screenlog-client` works completely standalone; this server is strictly optional.

See `../docs/ARCHITECTURE.md` for full design, API contracts, and trust/encryption model.

## Layout

- `cmd/screenlog-server/` — CLI entrypoint (`version`, `serve`)
- `internal/config/` — server config (defaults to `127.0.0.1:48080`, token from `SCREENLOG_SERVER_TOKEN`)
- `internal/contracts/` — wire contracts matching `screenlog-client` (`v1`)
- `internal/api/` — HTTP API router (`/healthz`, `/v1/*`, `/mcp`) with mandatory Bearer auth
- `internal/ocr/` — pluggable server-side OCR worker interface
- `internal/relay/` — optional ciphertext relay forwarder interface
- `internal/store/` — SQLite metadata schema
- `internal/mcp/` — MCP Streamable HTTP handler using official Go SDK
- `deploy/` — self-hosting documentation (no live deployment)

## Build & Test

```sh
go test ./...
go build -ldflags="-s -w" -o bin/screenlog-server ./cmd/screenlog-server
```
