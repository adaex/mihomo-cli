#!/bin/bash
# 根据 GitHub Release 产物更新本地 homebrew-tap 中的 Formula/mihomo-cli.rb
# 用法：./scripts/update-tap.sh <v26.12.x> [tap_dir]
set -euo pipefail

VERSION=${1:?usage: update-tap.sh <v26.12.x> [tap_dir]}
if [[ ! "$VERSION" =~ ^v[0-9]+\.[0-9]+\.[0-9]+([.-][0-9A-Za-z.-]+)?$ ]]; then
    echo "错误：非法版本号格式：${VERSION}（期望 vX.Y.Z）" >&2
    exit 2
fi

SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
DEFAULT_TAP_DIR="$(cd "$SCRIPT_DIR/../.." && pwd)/homebrew-tap"
TAP_DIR=${2:-${HOMEBREW_TAP_DIR:-"$DEFAULT_TAP_DIR"}}
if [ ! -d "$TAP_DIR/.git" ] && [ ! -d "$TAP_DIR/Formula" ]; then
    echo "错误：目标 homebrew-tap 目录不存在或不是有效的 tap 仓库：${TAP_DIR}（请传入 tap_dir 或设置 HOMEBREW_TAP_DIR）" >&2
    exit 1
fi
VER_NO_V=${VERSION#v}
ASSET="mihomo-cli_${VERSION}_darwin_arm64.tar.gz"
URL="https://github.com/adaex/mihomo-cli/releases/download/${VERSION}/${ASSET}"

TMP_SUM=$(mktemp)
TMP_RB=""
cleanup() {
    rm -f "$TMP_SUM"
    if [ -n "$TMP_RB" ]; then
        rm -f "$TMP_RB"
    fi
}
trap cleanup EXIT

gh release download "$VERSION" --repo adaex/mihomo-cli -p checksums.txt -O "$TMP_SUM" --clobber
SHA=$(awk -v a="$ASSET" '$2 == a { print $1 }' "$TMP_SUM")
if [[ ! "$SHA" =~ ^[0-9a-f]{64}$ ]]; then
    echo "错误：checksums.txt 中 ${ASSET} 对应 sha256 非法：${SHA:-<空>}" >&2
    exit 1
fi

mkdir -p "$TAP_DIR/Formula"
TMP_RB=$(mktemp "$TAP_DIR/Formula/.mihomo-cli.rb.tmp.XXXXXX")
cat > "$TMP_RB" <<EOF
class MihomoCli < Formula
  desc "Minimalist macOS CLI & LaunchAgent manager for mihomo"
  homepage "https://github.com/adaex/mihomo-cli"
  url "${URL}"
  version "${VER_NO_V}"
  sha256 "${SHA}"
  license "MIT"

  depends_on arch: :arm64
  depends_on :macos
  depends_on "mihomo"

  def install
    bin.install "mihomo-cli"
    bin.install_symlink "mihomo-cli" => "mh"
  end

  test do
    assert_match version.to_s, shell_output("#{bin}/mihomo-cli version")
    assert_match version.to_s, shell_output("#{bin}/mh version")
  end
end
EOF
mv -f "$TMP_RB" "$TAP_DIR/Formula/mihomo-cli.rb"
TMP_RB=""

echo "✓ 已更新 ${TAP_DIR}/Formula/mihomo-cli.rb (${VERSION}, sha256=${SHA})"
