#!/usr/bin/env bash
# Builds the universal ScreenLog.app, its update zip and (optionally) a dmg.
#
#   packaging/macos/build.sh VERSION OUTDIR
#
# SIGN_IDENTITY  certificate SHA-1 (see keychain.sh); "-" signs ad hoc
# GO_TAGS        extra Go build tags (tests only)
# SKIP_DMG=1     only build the app and the update zip
set -euo pipefail

VERSION="${1:?usage: build.sh VERSION OUTDIR}"
mkdir -p "${2:?usage: build.sh VERSION OUTDIR}"
OUT="$(cd "$2" && pwd)"
HERE="$(cd "$(dirname "$0")" && pwd)"
CLIENT="$HERE/../../screenlog-client"
SIGN_IDENTITY="${SIGN_IDENTITY:--}"
BUNDLE_ID="io.github.sxhoio.screenlog"
MIN_MACOS="14.0"

[[ "$VERSION" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "VERSION must be MAJOR.MINOR.PATCH" >&2; exit 1; }

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

for arch in arm64:arm64 x86_64:amd64; do
  apple="${arch%:*}" goarch="${arch#*:}"
  (cd "$CLIENT" && CGO_ENABLED=0 GOOS=darwin GOARCH="$goarch" go build -trimpath \
    -tags "${GO_TAGS:-}" \
    -ldflags "-s -w -X screenlog-client/internal/update.Version=$VERSION" \
    -o "$WORK/client-$apple" ./cmd/screenlog-client)
  swiftc -O -target "$apple-apple-macos$MIN_MACOS" \
    -o "$WORK/helper-$apple" "$CLIENT/platform/darwin/helper/main.swift"
done

APP="$OUT/ScreenLog.app"
rm -rf "$APP"
mkdir -p "$APP/Contents/MacOS"
lipo -create "$WORK/client-arm64" "$WORK/client-x86_64" -output "$APP/Contents/MacOS/ScreenLog"
lipo -create "$WORK/helper-arm64" "$WORK/helper-x86_64" -output "$APP/Contents/MacOS/screenlog-darwin-helper"
sed "s/__VERSION__/$VERSION/g" "$HERE/Info.plist" > "$APP/Contents/Info.plist"
plutil -lint -s "$APP/Contents/Info.plist"

sign() {
  codesign --force --timestamp=none --sign "$SIGN_IDENTITY" "$@"
}
sign --identifier "$BUNDLE_ID.helper" "$APP/Contents/MacOS/screenlog-darwin-helper"
sign --identifier "$BUNDLE_ID" "$APP"
codesign --verify --deep --strict "$APP"

ZIP="$OUT/ScreenLog-$VERSION-macos.zip"
rm -f "$ZIP"
ditto -c -k --norsrc --noextattr --keepParent "$APP" "$ZIP"

if [[ "${SKIP_DMG:-}" != 1 ]]; then
  mkdir "$WORK/dmg"
  ditto "$APP" "$WORK/dmg/ScreenLog.app"
  ln -s /Applications "$WORK/dmg/Applications"
  DMG="$OUT/ScreenLog-$VERSION.dmg"
  rm -f "$DMG"
  hdiutil create -quiet -volname ScreenLog -srcfolder "$WORK/dmg" -format UDZO "$DMG"
fi
echo "built $APP ($VERSION)"
