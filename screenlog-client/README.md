# screenlog-client

Standalone cross-platform desktop client for **ScreenLog**: captures screen changes, runs local OCR on uncompressed frames, encodes segmented video (`hevc_videotoolbox` / `libsvtav1`), indexes OCR text into local SQLite FTS5, encrypts segments client-side (`SLG1` AES-256-GCM), and exposes a local MCP server (`stdio` and `127.0.0.1` Streamable HTTP).

See `../docs/ARCHITECTURE.md` for full design, benchmark data, API contracts, and encryption model.

## Layout

- `cmd/screenlog-client/` — CLI entrypoint (`version`, `config`, `check-permission`, `record`, `status`, `ocr`, `search`, `timeline`, `prune`, `recover`, `mcp-stdio`, `serve-stub`)
- `internal/config/` — runtime configuration loading/validation & defaults (30-day retention, 20 GiB cap, 2 GiB free-space floor, excluded apps/bundle IDs, OCR queue settings, configurable Google Drive client ID)
- `internal/contracts/` — client-server wire contracts (`v1`)
- `internal/capture/` — capture interface, `dHash64` deduplicator, excluded-app filter, multi-reason pause state machine, and macOS Swift helper supervisor
- `internal/ocr/` — pluggable OCR interface (`local_vision` persistent Vision daemon, `cloud_relay` self-hosted server worker, stubs for `local_windows` / `local_onnx`) and non-blocking async worker queue
- `internal/codec/` — fragmented MP4 encoders (native macOS `VideoToolbox` HEVC `hvc1` via helper + cross-platform `ffmpeg` fallback) and pure-Go ISO BMFF validator
- `internal/crypto/` — `SLG1` chunked AES-256-GCM + HKDF-SHA256 DEK derivation
- `internal/index/` — SQLite WAL + FTS5 schema v2 with mixed CJK bigram/trigram tokenization, content-addressed `ocr_texts` deduplication, consecutive duplicate-frame merging, retention-safe canonical promotion, and `SearchFrames` / `GetMoment` / `GetDailyTimeline` queries
- `internal/retention/` — retention-age and disk-cap oldest-first pruner (with orphan cleanup and incremental vacuum)
- `internal/recorder/` — background recorder pipeline with integrated async OCR queue, single-instance lock, crash recovery journal, and status snapshot
- `internal/storage/` — storage backend interface (`local`, `s3`, `gdrive`, `relay`)
- `internal/mcp/` — MCP server (`stdio` + `127.0.0.1` Streamable HTTP) using official Go SDK
- `internal/tray/` — menu bar / system tray controller interface
- `internal/webui/` — lightweight `127.0.0.1` web UI & HTTP stub
- `platform/darwin/helper/` — native Swift helper (`ScreenCaptureKit`, `AVAssetWriter` VideoToolbox HEVC fragmented MP4, persistent `Vision` OCR daemon, lock/sleep/display-off observers)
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
