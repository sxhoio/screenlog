#!/usr/bin/env bash
# End-to-end auto-update test on macOS or Windows (Git Bash): installs 0.1.0,
# checks that bad releases are rejected, then updates to 0.1.1 from a local feed
# signed with a throwaway key. Uses -tags updatetest builds, a temporary data
# directory and --no-record: nothing is captured.
#
# On macOS SIGN_IDENTITY is honoured (see packaging/macos/build.sh).
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
CLIENT="$ROOT/screenlog-client"
WORK="$(mktemp -d)"
PORT="${E2E_PORT:-47993}"
FEED_PORT="${E2E_FEED_PORT:-47994}"
UI="http://127.0.0.1:$PORT"
case "$(uname -s)" in
  Darwin) OS=macos ;;
  MINGW* | MSYS*) OS=windows ;;
  *) echo "unsupported OS" >&2; exit 1 ;;
esac
FEED_PID=""

native() { if [[ $OS == windows ]]; then cygpath -m "$1"; else printf '%s' "$1"; fi; }

stop_app() {
  curl -fsS -m 3 -X POST "$UI/api/quit" >/dev/null 2>&1 || true
  sleep 2
}

cleanup() {
  status=$?
  stop_app
  [[ -n $FEED_PID ]] && kill "$FEED_PID" 2>/dev/null
  if [[ $status != 0 ]]; then
    echo "--- feed.log ---" >&2
    tail -n 20 "$WORK/feed.log" 2>/dev/null || true
    echo "--- app.log ---" >&2
    tail -n 40 "$WORK/data/logs/app.log" 2>/dev/null || true
  fi
  if [[ $OS == windows && -f "$WORK/install/unins000.exe" ]]; then
    "$WORK/install/unins000.exe" //VERYSILENT //SUPPRESSMSGBOXES //NORESTART || true
    sleep 3
  fi
  rm -rf "$WORK" 2>/dev/null || true
  exit "$status"
}
trap cleanup EXIT

mkdir -p "$WORK/data" "$WORK/install" "$WORK/feed" "$WORK/keys" "$WORK/otherkeys"
(cd "$CLIENT" && go build -o "$WORK/release-tool" ./cmd/screenlog-release)
MSYS2_ARG_CONV_EXCL='*' "$WORK/release-tool" keygen "$(native "$WORK/keys")"
MSYS2_ARG_CONV_EXCL='*' "$WORK/release-tool" keygen "$(native "$WORK/otherkeys")"

build() { # VERSION OUTDIR
  GO_TAGS=updatetest SKIP_DMG=1 bash "$ROOT/packaging/$OS/build.sh" "$1" "$2"
}
build 0.1.0 "$WORK/v1"
build 0.1.1 "$WORK/v2"

if [[ $OS == macos ]]; then
  PACKAGE="ScreenLog-0.1.1-macos.zip" OLD_PACKAGE="ScreenLog-0.1.0-macos.zip" PLATFORM=darwin-universal
  ditto "$WORK/v1/ScreenLog.app" "$WORK/install/ScreenLog.app"
  APP="$WORK/install/ScreenLog.app/Contents/MacOS/ScreenLog"
else
  PACKAGE="ScreenLog-0.1.1-windows.zip" OLD_PACKAGE="ScreenLog-0.1.0-windows.zip" PLATFORM=windows-amd64
  MSYS2_ARG_CONV_EXCL='*' "$WORK/v1/ScreenLog-Setup-0.1.0.exe" \
    /VERYSILENT /SUPPRESSMSGBOXES /NORESTART "/DIR=$(cygpath -w "$WORK/install")"
  APP="$WORK/install/ScreenLog.exe"
fi

publish() { # VERSION PACKAGE_PATH KEYDIR
  rm -rf "$WORK/feed"/*
  cp "$2" "$WORK/feed/"
  MSYS2_ARG_CONV_EXCL='*' SCREENLOG_UPDATE_PRIVATE_KEY="$(cat "$3/update.key")" "$WORK/release-tool" manifest \
    -version "$1" -public-key "$(cat "$3/update.pub")" -out "$(native "$WORK/feed")" \
    "$PLATFORM=$(native "$WORK/feed/$(basename "$2")")"
}

publish 0.1.1 "$WORK/v2/$PACKAGE" "$WORK/keys"

cat >"$WORK/feed_server.go" <<'EOF'
package main

import (
	"log"
	"net/http"
	"os"
)

func main() {
	log.Fatal(http.ListenAndServe(os.Args[1], http.FileServer(http.Dir(os.Args[2]))))
}
EOF
FEED_BIN="$WORK/feed-server"
[[ $OS == windows ]] && FEED_BIN+=".exe"
(cd "$CLIENT" && go build -o "$FEED_BIN" "$(native "$WORK/feed_server.go")")
MSYS2_ARG_CONV_EXCL='*' "$FEED_BIN" "127.0.0.1:$FEED_PORT" "$(native "$WORK/feed")" >"$WORK/feed.log" 2>&1 &
FEED_PID=$!
for _ in $(seq 20); do
  if curl -fsS -m 2 "http://127.0.0.1:$FEED_PORT/update.json" >/dev/null 2>&1; then
    break
  fi
  sleep 0.5
done
curl -fsS -m 5 "http://127.0.0.1:$FEED_PORT/update.json" >/dev/null || {
  echo "feed server not reachable at http://127.0.0.1:$FEED_PORT/update.json" >&2
  exit 1
}
export SCREENLOG_UPDATE_FEED="http://127.0.0.1:$FEED_PORT/update.json"
SCREENLOG_UPDATE_PUBKEY="$(cat "$WORK/keys/update.pub")"
export SCREENLOG_UPDATE_PUBKEY
# The first automatic check is far away until the rejection cases are done.
export SCREENLOG_UPDATE_DELAY=1h

start_app() {
  "$APP" run --data-dir "$(native "$WORK/data")" --addr "127.0.0.1:$PORT" --headless --no-record \
    >"$WORK/app.out" 2>&1 &
}

state() { curl -fsS -m 3 "$UI/api/update" 2>/dev/null || true; }

wait_for() { # PATTERN SECONDS
  for _ in $(seq "$2"); do
    if state | grep -q "$1"; then return 0; fi
    sleep 1
  done
  echo "timed out waiting for $1; last state: $(state)" >&2
  return 1
}

expect_rejected() { # LABEL STATUS_PATTERN
  curl -fsS -m 3 -X POST "$UI/api/update/check" >/dev/null
  wait_for "$2" 60
  state | grep -q '"version":"0.1.0"' || { echo "$1: version changed" >&2; exit 1; }
  echo "PASS rejected: $1 -> $(state)"
}

start_app
wait_for '"version":"0.1.0"' 30

# Each case must end in a different status than the one before it.
rm "$WORK/feed/update.json.sig"
expect_rejected "unsigned manifest" '签名无效'

publish 0.1.1 "$WORK/v2/$PACKAGE" "$WORK/keys"
# Same size, different bytes: only the SHA-256 can catch it.
printf 'tampered' | dd of="$WORK/feed/$PACKAGE" bs=1 seek=4096 conv=notrunc 2>/dev/null
expect_rejected "tampered package" '失败'

publish 0.1.1 "$WORK/v2/$PACKAGE" "$WORK/otherkeys"
expect_rejected "manifest signed by another key" '签名无效'

publish 0.0.9 "$WORK/v1/$OLD_PACKAGE" "$WORK/keys"
expect_rejected "downgrade" '已是最新版本'

# Restart so that the automatic startup check performs the real update.
publish 0.1.1 "$WORK/v2/$PACKAGE" "$WORK/keys"
stop_app
SCREENLOG_UPDATE_DELAY=3s start_app
wait_for '"version":"0.1.1"' 120
[[ "$("$APP" version | tr -d '\r' | awk '{print $NF}')" == 0.1.1 ]]
# Give the watchdog time to confirm health and drop the old copy.
sleep 10
state | grep -q '"version":"0.1.1"'
echo "PASS updated 0.1.0 -> 0.1.1: $(state)"
grep -h 'update' "$WORK/data/logs/app.log" | tail -n 8 || true
