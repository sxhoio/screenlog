#!/usr/bin/env bash
# Builds ScreenLog.exe, its update zip and the Inno Setup installer (Git Bash).
#
#   packaging/windows/build.sh VERSION OUTDIR
#
# GO_TAGS  extra Go build tags (tests only)
set -euo pipefail

VERSION="${1:?usage: build.sh VERSION OUTDIR}"
mkdir -p "${2:?usage: build.sh VERSION OUTDIR}"
OUT="$(cd "$2" && pwd)"
HERE="$(cd "$(dirname "$0")" && pwd)"
CLIENT="$HERE/../../screenlog-client"
ISCC="${ISCC:-/c/Program Files (x86)/Inno Setup 6/ISCC.exe}"

[[ "$VERSION" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "VERSION must be MAJOR.MINOR.PATCH" >&2; exit 1; }

(cd "$CLIENT" && CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath \
  -tags "${GO_TAGS:-}" \
  -ldflags "-s -w -H=windowsgui -X screenlog-client/internal/update.Version=$VERSION" \
  -o "$OUT/ScreenLog.exe" ./cmd/screenlog-client)

ZIP="$OUT/ScreenLog-$VERSION-windows.zip"
rm -f "$ZIP"
(cd "$OUT" && 7z a -tzip -bd -bso0 "ScreenLog-$VERSION-windows.zip" ScreenLog.exe)

# Keep MSYS from rewriting ISCC's /D switches as paths.
MSYS2_ARG_CONV_EXCL='*' "$ISCC" /Qp "/DVersion=$VERSION" \
  "/DSourceExe=$(cygpath -w "$OUT/ScreenLog.exe")" \
  "/DOutputDir=$(cygpath -w "$OUT")" \
  "$(cygpath -w "$HERE/screenlog.iss")"
echo "built $OUT/ScreenLog-Setup-$VERSION.exe"
