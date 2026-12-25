#!/usr/bin/env bash
set -euo pipefail

RAW_VERSION="${VERSION:-0.1.0}"
VERSION="${RAW_VERSION#v}"
ARCH="${ARCH:-amd64}"
OUT_DIR="${OUT_DIR:-dist}"
STAGE="${OUT_DIR}/zond-${VERSION}-linux-${ARCH}"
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

rm -rf "${STAGE}"
mkdir -p "${STAGE}"

CGO_ENABLED=1 go build -trimpath -ldflags="${LDFLAGS}" -o "${STAGE}/zond" ./cmd/zond
cp packaging/linux/zond.desktop "${STAGE}/zond.desktop"
cp internal/desktop/appicon.png "${STAGE}/zond.png"
cp packaging/zond.svg "${STAGE}/zond.svg"
cp LICENSE README.md "${STAGE}/"

tar -C "${OUT_DIR}" -czf "${OUT_DIR}/zond-${VERSION}-linux-${ARCH}.tar.gz" "zond-${VERSION}-linux-${ARCH}"
rm -rf "${STAGE}"
echo "Built ${OUT_DIR}/zond-${VERSION}-linux-${ARCH}.tar.gz"
