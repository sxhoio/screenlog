#!/usr/bin/env bash
# Runs a command with the release signing identity available in a temporary
# keychain, which is deleted (and the keychain search list restored) on exit.
# No trust settings are changed.
#
#   MACOS_SIGNING_P12_BASE64=... MACOS_SIGNING_P12_PASSWORD=... \
#     packaging/macos/with-signing-keychain.sh COMMAND...
#
# COMMAND sees SIGN_IDENTITY set to the certificate fingerprint.
set -euo pipefail

: "${MACOS_SIGNING_P12_BASE64:?missing signing secret MACOS_SIGNING_P12_BASE64}"
: "${MACOS_SIGNING_P12_PASSWORD:?missing signing secret MACOS_SIGNING_P12_PASSWORD}"
HERE="$(cd "$(dirname "$0")" && pwd)"
IDENTITY="$(tr -d '[:space:]' < "$HERE/signing-cert.sha1")"

WORK="$(mktemp -d)"
KEYCHAIN="$WORK/signing.keychain-db"
ORIGINAL=()
while IFS= read -r line; do
  line="${line#*\"}"
  ORIGINAL+=("${line%\"*}")
done < <(security list-keychains -d user)

cleanup() {
  security list-keychains -d user -s "${ORIGINAL[@]}"
  security delete-keychain "$KEYCHAIN" 2>/dev/null || true
  rm -rf "$WORK"
}
trap cleanup EXIT

KC_PASS="$(openssl rand -hex 24)"
(umask 077 && printf '%s' "$MACOS_SIGNING_P12_BASE64" | base64 --decode > "$WORK/cert.p12")
security create-keychain -p "$KC_PASS" "$KEYCHAIN"
security set-keychain-settings "$KEYCHAIN"
security unlock-keychain -p "$KC_PASS" "$KEYCHAIN"
security import "$WORK/cert.p12" -k "$KEYCHAIN" -f pkcs12 \
  -P "$MACOS_SIGNING_P12_PASSWORD" -T /usr/bin/codesign >/dev/null
rm -f "$WORK/cert.p12"
security set-key-partition-list -S apple-tool:,apple: -s -k "$KC_PASS" "$KEYCHAIN" >/dev/null
security list-keychains -d user -s "$KEYCHAIN" "${ORIGINAL[@]}"

security find-identity -p codesigning "$KEYCHAIN" | grep -qi "$IDENTITY" || {
  echo "signing certificate does not match packaging/macos/signing-cert.sha1" >&2
  exit 1
}
SIGN_IDENTITY="$IDENTITY" "$@"
