#!/usr/bin/env bash
set -euo pipefail

RAW_VERSION="${VERSION:-0.1.0}"
VERSION="${RAW_VERSION#v}"
ARCH="${ARCH:-amd64}"
OUT_DIR="${OUT_DIR:-dist}"
STAGE="${OUT_DIR}/zond-${VERSION}-windows-${ARCH}"
ZIP_PATH="${OUT_DIR}/zond-${VERSION}-windows-${ARCH}.zip"
BUILDINFO_PKG="github.com/zond-app/zond/internal/buildinfo"
UPDATER_PKG="github.com/zond-app/zond/internal/updater"
COMMIT="${COMMIT:-$(git rev-parse --short HEAD 2>/dev/null || true)}"
BUILD_DATE="${BUILD_DATE:-$(TZ=UTC git show -s --format=%cd --date=format-local:%Y-%m-%dT%H:%M:%SZ HEAD 2>/dev/null || date -u +%Y-%m-%dT%H:%M:%SZ)}"
LDFLAGS="-s -w -H=windowsgui -X '${BUILDINFO_PKG}.version=${VERSION}' -X '${BUILDINFO_PKG}.commit=${COMMIT}' -X '${BUILDINFO_PKG}.date=${BUILD_DATE}'"
if [[ -n "${UPDATE_SIGNING_PUBLIC_KEY:-}" ]]; then
  LDFLAGS="${LDFLAGS} -X '${UPDATER_PKG}.signingPublicKey=${UPDATE_SIGNING_PUBLIC_KEY}'"
fi
if [[ -n "${UPDATE_REPO:-}" ]]; then
  LDFLAGS="${LDFLAGS} -X '${UPDATER_PKG}.releaseRepo=${UPDATE_REPO}'"
fi

SYSO_FILES=()
cleanup() {
  for f in "${SYSO_FILES[@]}"; do
    rm -f "${f}"
  done
}
trap cleanup EXIT

if command -v go-winres >/dev/null 2>&1; then
  # Extract numeric SemVer core (X.Y.Z) for Windows 4-part PE version fields.
  SEMVER_CORE="$(printf '%s' "${VERSION}" | sed -E 's/^([0-9]+\.[0-9]+\.[0-9]+).*/\1/')"
  if [[ ! "${SEMVER_CORE}" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    SEMVER_CORE="0.0.0"
  fi
  go-winres make \
    --in packaging/windows/winres.json \
    --out cmd/zond/rsrc \
    --arch "${ARCH}" \
    --product-version "${VERSION}" \
    --file-version "${SEMVER_CORE}.0"
  SYSO_FILES+=("cmd/zond/rsrc_windows_${ARCH}.syso")
else
  echo "note: go-winres not found; building zond.exe without embedded .ico/version resource" >&2
fi

rm -rf "${STAGE}" "${ZIP_PATH}"
mkdir -p "${STAGE}"

CGO_ENABLED=0 GOOS=windows GOARCH="${ARCH}" \
  go build -trimpath -ldflags="${LDFLAGS}" -o "${STAGE}/zond.exe" ./cmd/zond
cp LICENSE README.md "${STAGE}/"

if command -v zip >/dev/null 2>&1; then
  (cd "${OUT_DIR}" && zip -qr "$(basename "${ZIP_PATH}")" "$(basename "${STAGE}")")
elif command -v python3 >/dev/null 2>&1; then
  python3 -c '
import os, sys, zipfile
root, out_zip = sys.argv[1], sys.argv[2]
base = os.path.dirname(root)
with zipfile.ZipFile(out_zip, "w", compression=zipfile.ZIP_DEFLATED) as zf:
    for dirpath, _, filenames in os.walk(root):
        for fn in sorted(filenames):
            full = os.path.join(dirpath, fn)
            zf.write(full, os.path.relpath(full, base))
' "${STAGE}" "${ZIP_PATH}"
else
  echo "error: neither zip nor python3 is installed" >&2
  exit 1
fi

rm -rf "${STAGE}"
echo "Built ${ZIP_PATH}"
