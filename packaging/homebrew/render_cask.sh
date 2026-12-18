#!/usr/bin/env bash
set -euo pipefail

RAW_VERSION="${VERSION:?VERSION is required (e.g. 0.1.0 or v0.1.0)}"
VERSION="${RAW_VERSION#v}"
SHA256="${SHA256:?SHA256 of Zond-${VERSION}-darwin.dmg is required}"
REPO="${REPO:-pparshin/zond}"
OUT_FILE="${OUT_FILE:-dist/Casks/zond.rb}"
SIGNED="${SIGNED:-0}"

if [[ ! "${SHA256}" =~ ^[0-9a-fA-F]{64}$ ]]; then
  echo "error: SHA256 must be a 64-character hex digest, got '${SHA256}'" >&2
  exit 1
fi

mkdir -p "$(dirname "${OUT_FILE}")"

{
  cat <<EOF
cask "zond" do
  version "${VERSION}"
  sha256 "${SHA256}"

  url "https://github.com/${REPO}/releases/download/v#{version}/Zond-#{version}-darwin.dmg"
  name "Zond"
  desc "Local-first desktop client for REST and unary gRPC APIs"
  homepage "https://github.com/${REPO}"

  livecheck do
    url :url
    strategy :github_latest
  end

  depends_on macos: ">= :ventura"

  app "Zond.app"
EOF

  if [[ "${SIGNED}" != "1" ]]; then
    cat <<'EOF'

  caveats <<~EOS
    This release is ad-hoc signed without an Apple Developer ID certificate.
    If macOS Gatekeeper blocks the first launch, allow Zond in System Settings
    (Privacy & Security) or run:
      xattr -dr com.apple.quarantine /Applications/Zond.app
  EOS
EOF
  fi

  cat <<'EOF'

  zap trash: [
    "~/Library/Application Support/zond",
    "~/Library/Caches/zond",
    "~/Library/Logs/Zond",
  ]
end
EOF
} > "${OUT_FILE}"

echo "Generated ${OUT_FILE} (version ${VERSION}, repo ${REPO})"
