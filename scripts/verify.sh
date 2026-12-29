#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CLIENT_DIR="$ROOT_DIR/screenlog-client"
SERVER_DIR="$ROOT_DIR/screenlog-server"
SOAK_SEC=0
FRAMES_DIR=""

while [[ $# -gt 0 ]]; do
  case "$1" in
    --soak-sec) SOAK_SEC="$2"; shift 2 ;;
    --frames-dir) FRAMES_DIR="$2"; shift 2 ;;
    -h|--help)
      echo "Usage: scripts/verify.sh [--soak-sec N] [--frames-dir /path/to/pngs]"
      exit 0
      ;;
    *) echo "Unknown option: $1" >&2; exit 2 ;;
  esac
done

echo "=== 1. Environment & Disk Check ==="
df -h "$ROOT_DIR"
go version
if [[ "$(uname -s)" == "Darwin" ]]; then
  swiftc --version | head -n 1
fi

echo ""
echo "=== 2. Build Stripped Binaries ==="
if [[ "$(uname -s)" == "Darwin" ]]; then
  (cd "$CLIENT_DIR" && swiftc -O -o bin/screenlog-darwin-helper platform/darwin/helper/main.swift \
    -framework Accelerate -framework AppKit -framework AVFoundation \
    -framework CoreGraphics -framework CoreMedia -framework CoreVideo \
    -framework Foundation -framework ImageIO -framework ScreenCaptureKit \
    -framework UniformTypeIdentifiers -framework VideoToolbox -framework Vision)
fi
(cd "$CLIENT_DIR" && go build -ldflags="-s -w" -o bin/screenlog-client ./cmd/screenlog-client)
(cd "$SERVER_DIR" && go build -ldflags="-s -w" -o bin/screenlog-server ./cmd/screenlog-server)
ls -lh "$CLIENT_DIR/bin/" "$SERVER_DIR/bin/"

echo ""
echo "=== 3. Screen Recording Permission Status ==="
if [[ "$(uname -s)" == "Darwin" ]]; then
  "$CLIENT_DIR/bin/screenlog-client" check-permission || true
else
  echo "Non-macOS host; Darwin permission check skipped."
fi

echo ""
echo "=== 4. Unit & Race Tests ==="
(cd "$SERVER_DIR" && go test -race -count=1 ./...)
(cd "$CLIENT_DIR" && go test -race -count=1 ./...)

echo ""
echo "=== 5. End-to-End Integration Tests ==="
E2E_ENV=()
if [[ -n "$FRAMES_DIR" ]]; then
  E2E_ENV+=("SCREENLOG_E2E_FRAMES_DIR=$FRAMES_DIR")
fi
if [[ "$SOAK_SEC" -gt 0 ]]; then
  E2E_ENV+=("SCREENLOG_SOAK_SEC=$SOAK_SEC")
  (cd "$CLIENT_DIR" && env "${E2E_ENV[@]}" go test -tags=e2e -v -timeout=10m ./internal/e2e)
else
  (cd "$CLIENT_DIR" && env "${E2E_ENV[@]}" go test -tags=e2e -v -timeout=5m \
    -run 'TestStandaloneFullPipeline|TestEncryptedLocalPlayback|TestServerModeCloudOCRPrivacyAndOutage|TestDiskCapAndShortJsonPrune' ./internal/e2e)
fi

echo ""
echo "=== 6. Post-Verify Disk Check ==="
df -h "$ROOT_DIR"
echo "All checks completed."
