#!/usr/bin/env bash
set -euo pipefail

RAW_VERSION="${VERSION:-0.1.0}"
VERSION="${RAW_VERSION#v}"
ARCH="${ARCH:-amd64}"
OUT_DIR="${OUT_DIR:-dist}"
PKG_DIR="${OUT_DIR}/deb-root"
BUILDINFO_PKG="github.com/zond-app/zond/internal/buildinfo"
UPDATER_PKG="github.com/zond-app/zond/internal/updater"
COMMIT="${COMMIT:-$(git rev-parse --short HEAD 2>/dev/null || true)}"
BUILD_DATE="${BUILD_DATE:-$(TZ=UTC git show -s --format=%cd --date=format-local:%Y-%m-%dT%H:%M:%SZ HEAD 2>/dev/null || date -u +%Y-%m-%dT%H:%M:%SZ)}"
LDFLAGS="-s -w -X '${BUILDINFO_PKG}.version=${VERSION}' -X '${BUILDINFO_PKG}.commit=${COMMIT}' -X '${BUILDINFO_PKG}.date=${BUILD_DATE}'"
if [[ -n "${UPDATE_SIGNING_PUBLIC_KEY:-}" ]]; then
  LDFLAGS="${LDFLAGS} -X '${UPDATER_PKG}.signingPublicKey=${UPDATE_SIGNING_PUBLIC_KEY}'"
fi
if [[ -n "${UPDATE_REPO:-}" ]]; then
  LDFLAGS="${LDFLAGS} -X '${UPDATER_PKG}.releaseRepo=${UPDATE_REPO}'"
fi

rm -rf "${PKG_DIR}"
mkdir -p "${PKG_DIR}/DEBIAN" "${PKG_DIR}/usr/bin" "${PKG_DIR}/usr/share/applications" \
  "${PKG_DIR}/usr/share/icons/hicolor/512x512/apps" \
  "${PKG_DIR}/usr/share/icons/hicolor/scalable/apps"

CGO_ENABLED=1 go build -trimpath -ldflags="${LDFLAGS}" -o "${PKG_DIR}/usr/bin/zond" ./cmd/zond
cp packaging/linux/zond.desktop "${PKG_DIR}/usr/share/applications/zond.desktop"
cp internal/desktop/appicon.png "${PKG_DIR}/usr/share/icons/hicolor/512x512/apps/zond.png"
cp packaging/zond.svg "${PKG_DIR}/usr/share/icons/hicolor/scalable/apps/zond.svg"

cat > "${PKG_DIR}/DEBIAN/control" <<EOF
Package: zond
Version: ${VERSION}
Section: devel
Priority: optional
Architecture: ${ARCH}
Depends: libgtk-4-1, libwebkitgtk-6.0-4
Maintainer: Zond Contributors
Description: Local desktop REST and unary gRPC client
 Zond is a compact local desktop client for REST and unary gRPC APIs
 with JSON collections, environments, OS keyring secrets, and zero telemetry.
EOF

dpkg-deb --build --root-owner-group "${PKG_DIR}" "${OUT_DIR}/zond_${VERSION}_${ARCH}.deb"
rm -rf "${PKG_DIR}"
echo "Built ${OUT_DIR}/zond_${VERSION}_${ARCH}.deb"
