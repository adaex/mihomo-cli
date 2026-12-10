#!/bin/bash
# 根据 GitHub Release 产物更新本地 ~/space/homebrew-tap 中的 Formula/mihomo-cli.rb
# 用法：./scripts/update-tap.sh <v26.12.x> [tap_dir]
set -euo pipefail

VERSION=${1:?usage: update-tap.sh <v26.12.x> [tap_dir]}
TAP_DIR=${2:-"$HOME/space/homebrew-tap"}
VER_NO_V=${VERSION#v}
ASSET="mihomo-cli_${VERSION}_darwin_arm64.tar.gz"
URL="https://github.com/adaex/mihomo-cli/releases/download/${VERSION}/${ASSET}"

TMP_SUM=$(mktemp)
trap 'rm -f "$TMP_SUM"' EXIT
gh release download "$VERSION" --repo adaex/mihomo-cli -p checksums.txt -O "$TMP_SUM" --clobber
SHA=$(awk -v a="$ASSET" '$2 == a { print $1 }' "$TMP_SUM")
if [ -z "$SHA" ]; then
    echo "错误：checksums.txt 中未找到 ${ASSET}" >&2
    exit 1
fi

mkdir -p "$TAP_DIR/Formula"
cat > "$TAP_DIR/Formula/mihomo-cli.rb" <<EOF
class MihomoCli < Formula
  desc "Minimalist macOS CLI & LaunchAgent manager for mihomo"
  homepage "https://github.com/adaex/mihomo-cli"
  version "${VER_NO_V}"
  license "MIT"

  depends_on :macos
  depends_on arch: :arm64
  depends_on "mihomo"

  url "${URL}"
  sha256 "${SHA}"

  def install
    bin.install "mihomo-cli"
    bin.install_symlink "mihomo-cli" => "mh"
  end

  test do
    assert_match version.to_s, shell_output("#{bin}/mihomo-cli version")
  end
end
EOF

echo "✓ 已更新 ${TAP_DIR}/Formula/mihomo-cli.rb (${VERSION}, sha256=${SHA})"
