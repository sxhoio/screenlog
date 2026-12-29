#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
RUN_DIR="$ROOT_DIR/.run"
CLEAN_RUN=0

if [[ "${1:-}" == "--clean-run" ]]; then
  CLEAN_RUN=1
fi

stop_pid_file() {
  local name="$1"
  local file="$RUN_DIR/$name.pid"
  if [[ -f "$file" ]]; then
    local pid
    pid="$(cat "$file")"
    if [[ -n "$pid" ]] && kill -0 "$pid" 2>/dev/null; then
      echo "[stop] Stopping $name (PID $pid)..."
      kill -TERM "$pid" 2>/dev/null || true
      for _ in $(seq 1 40); do
        if ! kill -0 "$pid" 2>/dev/null; then
          break
        fi
        sleep 0.1
      done
      if kill -0 "$pid" 2>/dev/null; then
        echo "[stop] Force killing $name (PID $pid)..."
        kill -KILL "$pid" 2>/dev/null || true
      fi
    fi
    rm -f "$file"
  else
    echo "[stop] No PID file for $name"
  fi
}

stop_pid_file client
stop_pid_file server

if [[ "$CLEAN_RUN" -eq 1 && -d "$RUN_DIR" ]]; then
  echo "[stop] Cleaning ephemeral runtime directory $RUN_DIR"
  rm -rf "$RUN_DIR"
fi

echo "[stop] Done. (User recordings in ~/.screenlog were NOT touched.)"
