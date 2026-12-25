#!/usr/bin/env bash
set -euo pipefail

RAW_VERSION="${VERSION:-0.1.0}"
VERSION="${RAW_VERSION#v}"
OUT_DIR="${OUT_DIR:-dist}"
MACOS_MIN_VERSION="${MACOS_MIN_VERSION:-13.0}"
BUILD_DMG="${BUILD_DMG:-1}"
APP_BUNDLE="${OUT_DIR}/Zond.app"
ZIP_PATH="${OUT_DIR}/Zond-${VERSION}-darwin.zip"
DMG_PATH="${OUT_DIR}/Zond-${VERSION}-darwin.dmg"
BUILDINFO_PKG="github.com/zond-app/zond/internal/buildinfo"
UPDATER_PKG="github.com/zond-app/zond/internal/updater"
COMMIT="${COMMIT:-$(git rev-parse --short HEAD 2>/dev/null || true)}"
BUILD_DATE="${BUILD_DATE:-$(TZ=UTC git show -s --format=%cd --date=format-local:%Y-%m-%dT%H:%M:%SZ HEAD 2>/dev/null || date -u +%Y-%m-%dT%H:%M:%SZ)}"
LDFLAGS="-s -w -X '${BUILDINFO_PKG}.version=${VERSION}' -X '${BUILDINFO_PKG}.commit=${COMMIT}' -X '${BUILDINFO_PKG}.date=${BUILD_DATE}' -extldflags=-mmacosx-version-min=${MACOS_MIN_VERSION}"
if [[ -n "${UPDATE_SIGNING_PUBLIC_KEY:-}" ]]; then
  LDFLAGS="${LDFLAGS} -X '${UPDATER_PKG}.signingPublicKey=${UPDATE_SIGNING_PUBLIC_KEY}'"
fi
if [[ -n "${UPDATE_REPO:-}" ]]; then
  LDFLAGS="${LDFLAGS} -X '${UPDATER_PKG}.releaseRepo=${UPDATE_REPO}'"
fi

notarize_enabled() {
  [[ -n "${CODESIGN_IDENTITY:-}" \
    && -n "${APPLE_API_KEY_PATH:-}" \
    && -n "${APPLE_API_KEY_ID:-}" \
    && -n "${APPLE_API_ISSUER_ID:-}" ]]
}

notarize_artifact() {
  local artifact="$1"
  xcrun notarytool submit "${artifact}" \
    --key "${APPLE_API_KEY_PATH}" \
    --key-id "${APPLE_API_KEY_ID}" \
    --issuer "${APPLE_API_ISSUER_ID}" \
    --wait
}

rm -rf "${APP_BUNDLE}" "${ZIP_PATH}" "${DMG_PATH}"
mkdir -p "${APP_BUNDLE}/Contents/MacOS" "${APP_BUNDLE}/Contents/Resources"

if [[ "${UNIVERSAL:-0}" == "1" ]]; then
  CGO_ENABLED=1 CGO_CFLAGS="-mmacosx-version-min=${MACOS_MIN_VERSION}" GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags="${LDFLAGS}" -o "${OUT_DIR}/zond-arm64" ./cmd/zond
  CGO_ENABLED=1 CGO_CFLAGS="-mmacosx-version-min=${MACOS_MIN_VERSION}" GOOS=darwin GOARCH=amd64 go build -trimpath -ldflags="${LDFLAGS}" -o "${OUT_DIR}/zond-amd64" ./cmd/zond
  lipo -create -output "${APP_BUNDLE}/Contents/MacOS/zond" "${OUT_DIR}/zond-arm64" "${OUT_DIR}/zond-amd64"
  rm -f "${OUT_DIR}/zond-arm64" "${OUT_DIR}/zond-amd64"
else
  CGO_ENABLED=1 CGO_CFLAGS="-mmacosx-version-min=${MACOS_MIN_VERSION}" go build -trimpath -ldflags="${LDFLAGS}" -o "${APP_BUNDLE}/Contents/MacOS/zond" ./cmd/zond
fi

sed "s/0.1.0/${VERSION}/g" packaging/macos/Info.plist > "${APP_BUNDLE}/Contents/Info.plist"
cp packaging/macos/icon.icns "${APP_BUNDLE}/Contents/Resources/icon.icns"

if [[ -n "${CODESIGN_IDENTITY:-}" ]]; then
  codesign --force --options runtime --timestamp --sign "${CODESIGN_IDENTITY}" "${APP_BUNDLE}"
  codesign --verify --deep --strict --verbose=2 "${APP_BUNDLE}"
else
  # Ad-hoc signature when Developer ID certificate is not provided.
  codesign --force --deep --sign - "${APP_BUNDLE}"
fi

ditto -c -k --sequesterRsrc --keepParent "${APP_BUNDLE}" "${ZIP_PATH}"

if notarize_enabled; then
  notarize_artifact "${ZIP_PATH}"
  xcrun stapler staple "${APP_BUNDLE}"
  xcrun stapler validate "${APP_BUNDLE}"
  rm -f "${ZIP_PATH}"
  ditto -c -k --sequesterRsrc --keepParent "${APP_BUNDLE}" "${ZIP_PATH}"
fi

if [[ "${BUILD_DMG}" == "1" ]]; then
  DMG_STAGE="${OUT_DIR}/dmg-root"
  rm -rf "${DMG_STAGE}"
  mkdir -p "${DMG_STAGE}"
  ditto "${APP_BUNDLE}" "${DMG_STAGE}/Zond.app"
  ln -s /Applications "${DMG_STAGE}/Applications"

  hdiutil create \
    -volname "Zond ${VERSION}" \
    -srcfolder "${DMG_STAGE}" \
    -ov \
    -format UDZO \
    "${DMG_PATH}"
  rm -rf "${DMG_STAGE}"

  if [[ -n "${CODESIGN_IDENTITY:-}" ]]; then
    codesign --force --timestamp --sign "${CODESIGN_IDENTITY}" "${DMG_PATH}"
    codesign --verify --verbose=2 "${DMG_PATH}"
  fi

  if notarize_enabled; then
    notarize_artifact "${DMG_PATH}"
    xcrun stapler staple "${DMG_PATH}"
    xcrun stapler validate "${DMG_PATH}"
  fi

  echo "Built ${APP_BUNDLE}, ${ZIP_PATH}, and ${DMG_PATH}"
else
  echo "Built ${APP_BUNDLE} and ${ZIP_PATH}"
fi
