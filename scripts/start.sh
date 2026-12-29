#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CLIENT_DIR="$ROOT_DIR/screenlog-client"
SERVER_DIR="$ROOT_DIR/screenlog-server"
CLIENT_BIN="$CLIENT_DIR/bin/screenlog-client"
HELPER_BIN="$CLIENT_DIR/bin/screenlog-darwin-helper"
SERVER_BIN="$SERVER_DIR/bin/screenlog-server"

MODE="standalone"
DATA_DIR=""
RUN_DIR="$ROOT_DIR/.run"
EXTRA_CLIENT_ARGS=()
NO_RECORD=0
HEADLESS=0
WITH_UI_ADDR="127.0.0.1:47891"
SERVER_ADDR="127.0.0.1:48080"
MAX_DISK_MB=""
SYNC_INDEX=0
ENCRYPT=0

usage() {
  cat <<'EOF'
Usage: scripts/start.sh [options]

Options:
  --mode standalone|server   Run client standalone (default) or client + local server
  --data-dir <path>          Override client data directory (default: ~/.screenlog)
  --max-disk-mb <MB>         Override local disk cap in MiB when initializing config
  --no-record                Start UI + MCP without capturing the screen
  --headless                 Run without macOS menu bar tray icon
  --sync-index               (server mode) Opt in to plaintext OCR index sync to local server
  --encrypt                  Enable local SLG1 encryption (auto-creates local 0600 key file)
  --ui-addr <loopback:port>  Client Web UI & MCP addr (default: 127.0.0.1:47891)
  --server-addr <addr>       Server listen addr (default: 127.0.0.1:48080)
  -h, --help                 Show help
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --mode) MODE="$2"; shift 2 ;;
    --data-dir) DATA_DIR="$2"; shift 2 ;;
    --max-disk-mb) MAX_DISK_MB="$2"; shift 2 ;;
    --no-record) NO_RECORD=1; shift ;;
    --headless) HEADLESS=1; shift ;;
    --sync-index) SYNC_INDEX=1; shift ;;
    --encrypt) ENCRYPT=1; shift ;;
    --ui-addr) WITH_UI_ADDR="$2"; shift 2 ;;
    --server-addr) SERVER_ADDR="$2"; shift 2 ;;
    -h|--help) usage; exit 0 ;;
    *) echo "Unknown option: $1" >&2; usage; exit 2 ;;
  esac
done

if [[ "$MODE" != "standalone" && "$MODE" != "server" ]]; then
  echo "ERROR: --mode must be 'standalone' or 'server'" >&2
  exit 2
fi

if [[ -z "$DATA_DIR" ]]; then
  DATA_DIR="$HOME/.screenlog"
fi

# Check free disk floor (2 GiB hard stop line).
AVAIL_KB=$(df -k "$ROOT_DIR" | awk 'NR==2 {print $4}')
AVAIL_GB=$(awk "BEGIN {printf \"%.1f\", $AVAIL_KB/1024/1024}")
echo "[start] Free disk: ${AVAIL_GB} GiB"
if (( AVAIL_KB < 2097152 )); then
  echo "ERROR: Free disk below 2 GiB safety limit (${AVAIL_GB} GiB). Aborting." >&2
  exit 1
fi

mkdir -p "$RUN_DIR" "$DATA_DIR"
chmod 700 "$RUN_DIR" "$DATA_DIR"

# Build missing binaries with stripped symbols.
if [[ "$(uname -s)" == "Darwin" && ! -x "$HELPER_BIN" ]]; then
  echo "[start] Building screenlog-darwin-helper..."
  (cd "$CLIENT_DIR" && swiftc -O -o bin/screenlog-darwin-helper platform/darwin/helper/main.swift \
    -framework Accelerate -framework AppKit -framework AVFoundation \
    -framework CoreGraphics -framework CoreMedia -framework CoreVideo \
    -framework Foundation -framework ImageIO -framework ScreenCaptureKit \
    -framework UniformTypeIdentifiers -framework VideoToolbox -framework Vision)
fi

if [[ ! -x "$CLIENT_BIN" ]]; then
  echo "[start] Building screenlog-client..."
  (cd "$CLIENT_DIR" && go build -ldflags="-s -w" -o bin/screenlog-client ./cmd/screenlog-client)
fi

if [[ "$MODE" == "server" && ! -x "$SERVER_BIN" ]]; then
  echo "[start] Building screenlog-server..."
  (cd "$SERVER_DIR" && go build -ldflags="-s -w" -o bin/screenlog-server ./cmd/screenlog-server)
fi

# Check Screen Recording permission on macOS (non-intrusive).
if [[ "$(uname -s)" == "Darwin" && "$NO_RECORD" -eq 0 ]]; then
  if "$CLIENT_BIN" check-permission | grep -q '"screen_recording_granted": false'; then
    echo "WARNING: macOS Screen Recording permission is NOT granted yet."
    echo "         Grant it in: System Settings -> Privacy & Security -> Screen Recording"
    echo "         (Restart ScreenLog after granting permission.)"
  fi
fi

# Manage local ephemeral master key when encrypting or relaying.
if [[ "$ENCRYPT" -eq 1 || "$MODE" == "server" ]]; then
  KEY_FILE="$RUN_DIR/master.key"
  if [[ -n "${SCREENLOG_MASTER_KEY:-}" ]]; then
    echo "[start] Using SCREENLOG_MASTER_KEY from environment"
  elif [[ -f "$KEY_FILE" ]]; then
    export SCREENLOG_MASTER_KEY="$(cat "$KEY_FILE")"
  else
    export SCREENLOG_MASTER_KEY="$(openssl rand -hex 32)"
    printf '%s' "$SCREENLOG_MASTER_KEY" > "$KEY_FILE"
    chmod 600 "$KEY_FILE"
    echo "[start] Generated local master key at $KEY_FILE (mode 0600)"
  fi
fi

# Optionally start local companion server.
if [[ "$MODE" == "server" ]]; then
  TOK_FILE="$RUN_DIR/server.token"
  if [[ -n "${SCREENLOG_SERVER_TOKEN:-}" ]]; then
    echo "[start] Using SCREENLOG_SERVER_TOKEN from environment"
  elif [[ -f "$TOK_FILE" ]]; then
    export SCREENLOG_SERVER_TOKEN="$(cat "$TOK_FILE")"
  else
    export SCREENLOG_SERVER_TOKEN="$(openssl rand -hex 32)"
    printf '%s' "$SCREENLOG_SERVER_TOKEN" > "$TOK_FILE"
    chmod 600 "$TOK_FILE"
    echo "[start] Generated local server token at $TOK_FILE (mode 0600)"
  fi

  SRV_DATA="$RUN_DIR/server-data"
  SRV_RELAY="$RUN_DIR/server-relay"
  mkdir -p "$SRV_DATA" "$SRV_RELAY"
  chmod 700 "$SRV_DATA" "$SRV_RELAY"

  echo "[start] Starting screenlog-server on http://$SERVER_ADDR ..."
  SCREENLOG_RELAY_MODE=local \
  SCREENLOG_LOCAL_RELAY_DIR="$SRV_RELAY" \
  "$SERVER_BIN" serve --addr "$SERVER_ADDR" --data-dir "$SRV_DATA" \
    > "$RUN_DIR/server.log" 2>&1 &
  SRV_PID=$!
  echo "$SRV_PID" > "$RUN_DIR/server.pid"

  for _ in $(seq 1 40); do
    if curl -fsS "http://$SERVER_ADDR/healthz" >/dev/null 2>&1; then
      echo "[start] screenlog-server healthy (PID $SRV_PID)"
      break
    fi
    sleep 0.1
  done

  # Initialize/update client config for relay mode without touching unrelated keys.
  CFG_PATH="$DATA_DIR/config.json"
  if [[ ! -f "$CFG_PATH" ]]; then
    "$CLIENT_BIN" config > "$CFG_PATH"
  fi
  python3 - "$CFG_PATH" "$DATA_DIR" "http://$SERVER_ADDR" "$SYNC_INDEX" "$ENCRYPT" "${MAX_DISK_MB:-0}" <<'PY'
import json, sys
cfg_path, data_dir, server_url, sync_idx, encrypt, max_mb = sys.argv[1:]
with open(cfg_path, "r", encoding="utf-8") as f:
    cfg = json.load(f)
cfg["data_dir"] = data_dir
cfg["storage_mode"] = "relay"
cfg["server_url"] = server_url
cfg["server_sync_index"] = (sync_idx == "1")
cfg["encrypt_local"] = (encrypt == "1")
if int(max_mb) > 0:
    cfg["max_disk_bytes"] = int(max_mb) * 1024 * 1024
with open(cfg_path, "w", encoding="utf-8") as f:
    json.dump(cfg, f, indent=2)
PY
else
  CFG_PATH="$DATA_DIR/config.json"
  if [[ ! -f "$CFG_PATH" ]]; then
    "$CLIENT_BIN" config > "$CFG_PATH"
    python3 - "$CFG_PATH" "$DATA_DIR" "$ENCRYPT" "${MAX_DISK_MB:-0}" <<'PY'
import json, sys
cfg_path, data_dir, encrypt, max_mb = sys.argv[1:]
with open(cfg_path, "r", encoding="utf-8") as f:
    cfg = json.load(f)
cfg["data_dir"] = data_dir
cfg["storage_mode"] = "local"
cfg["encrypt_local"] = (encrypt == "1")
if int(max_mb) > 0:
    cfg["max_disk_bytes"] = int(max_mb) * 1024 * 1024
with open(cfg_path, "w", encoding="utf-8") as f:
    json.dump(cfg, f, indent=2)
PY
  fi
fi

if [[ "$NO_RECORD" -eq 1 ]]; then
  EXTRA_CLIENT_ARGS+=("--no-record")
fi
if [[ "$HEADLESS" -eq 1 ]]; then
  EXTRA_CLIENT_ARGS+=("--headless")
fi

echo "[start] Starting screenlog-client (mode=$MODE, data_dir=$DATA_DIR)..."
"$CLIENT_BIN" run --data-dir "$DATA_DIR" --addr "$WITH_UI_ADDR" "${EXTRA_CLIENT_ARGS[@]}" \
  > "$RUN_DIR/client.log" 2>&1 &
CLI_PID=$!
echo "$CLI_PID" > "$RUN_DIR/client.pid"

for _ in $(seq 1 40); do
  if curl -fsS "http://$WITH_UI_ADDR/healthz" >/dev/null 2>&1; then
    echo "[start] screenlog-client healthy (PID $CLI_PID)"
    break
  fi
  sleep 0.1
done

echo ""
echo "=== ScreenLog Started ($MODE) ==="
echo "  Client Web UI : http://$WITH_UI_ADDR/"
echo "  Client MCP    : http://$WITH_UI_ADDR/mcp (or stdio: $CLIENT_BIN mcp-stdio --data-dir $DATA_DIR)"
echo "  Client Data   : $DATA_DIR"
echo "  Client Log    : $RUN_DIR/client.log"
if [[ "$MODE" == "server" ]]; then
  echo "  Server Web UI : http://$SERVER_ADDR/"
  echo "  Server MCP    : http://$SERVER_ADDR/mcp (Authorization: Bearer <token>)"
  echo "  Server Token  : $RUN_DIR/server.token"
  echo "  Server Log    : $RUN_DIR/server.log"
  echo "  Index Sync    : $([[ "$SYNC_INDEX" -eq 1 ]] && echo 'ENABLED (plaintext OCR)' || echo 'DISABLED (privacy default)')"
fi
echo ""
echo "Stop with: $ROOT_DIR/scripts/stop.sh"
