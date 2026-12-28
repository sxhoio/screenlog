# screenlog-client

Standalone cross-platform desktop client for **ScreenLog**: captures screen changes, runs local OCR on uncompressed frames, encodes segmented video (`hevc_videotoolbox` / `libsvtav1`), indexes OCR text into local SQLite FTS5, encrypts segments client-side (`SLG1` AES-256-GCM), and exposes a local MCP server (`stdio` and `127.0.0.1` Streamable HTTP).

See `../docs/ARCHITECTURE.md` for full design, benchmark data, API contracts, and encryption model.

## Layout

- `cmd/screenlog-client/` — CLI entrypoint (`version`, `config`, `mcp-stdio`, `serve-stub`)
- `internal/config/` — runtime configuration & defaults (30-day retention, 20 GiB cap, excluded apps, configurable Google Drive client ID)
- `internal/contracts/` — client-server wire contracts (`v1`)
- `internal/capture/` — capture interface & perceptual `dHash` static-frame deduplication
- `internal/ocr/` — pluggable OCR interface (`local_vision`, `local_windows`, `local_onnx`, `cloud_relay`)
- `internal/codec/` — segmented video encoder interface
- `internal/crypto/` — `SLG1` chunked AES-256-GCM + HKDF-SHA256 DEK derivation
- `internal/index/` — SQLite WAL + FTS5 schema with CJK bigram tokenization
- `internal/storage/` — storage backend interface (`local`, `s3`, `gdrive`, `relay`)
- `internal/mcp/` — MCP server (`stdio` + `127.0.0.1` Streamable HTTP) using official Go SDK
- `internal/tray/` — menu bar / system tray controller interface
- `internal/webui/` — lightweight `127.0.0.1` web UI & HTTP stub
- `platform/darwin/`, `platform/windows/` — OS adapter notes

## Build & Test

```sh
go test ./...
go build -ldflags="-s -w" -o bin/screenlog-client ./cmd/screenlog-client
```
