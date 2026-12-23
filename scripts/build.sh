#!/usr/bin/env bash
# 组装发布目录 dist/zcloud-<version>/：Go 二进制 + 页面 + 配置模板 + 部署文件（+ 媒体产物）。
# 环境变量：
#   VERSION  版本号（默认 git describe / dev）
#   GOOS/GOARCH  交叉编译目标（留空=当前平台），如 GOOS=linux GOARCH=arm64
#   WITH_MEDIA=0  跳过媒体产物收集（默认自动：找到 zeroo-media-fusion 构建产物就收集）
#   MF_DIR / MF_DIST  见 scripts/build-media.sh
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
cd "$ROOT"

VERSION="${VERSION:-$(git describe --tags --always --dirty 2>/dev/null || echo dev)}"
DIST="$ROOT/dist/zcloud-$VERSION"

rm -rf "$DIST"
mkdir -p "$DIST"/{bin,web,conf,deploy}

# 1) Go 二进制（静态链接，无 CGO 依赖；GOOS/GOARCH 透传用于交叉编译）
BIN_EXT=""
[ "${GOOS:-}" = "windows" ] && BIN_EXT=".exe"
CGO_ENABLED=0 go build -trimpath \
  -ldflags "-s -w -X main.version=$VERSION" \
  -o "$DIST/bin/zcloud$BIN_EXT" ./cmd/zcloud

# 2) 页面静态资源
cp -a web/. "$DIST/web/"

# 3) 配置模板（真实配置不入包）
cp conf/zcloud.toml.example conf/zms.ini.example "$DIST/conf/"

# 4) 部署文件
cp deploy/zcloud.service deploy/remote-install.sh "$DIST/deploy/"
chmod +x "$DIST/deploy/remote-install.sh"

# 5) 媒体引擎产物（外部收集，不入库）
if [ "${WITH_MEDIA:-auto}" != "0" ]; then
  if "$ROOT/scripts/build-media.sh" "$DIST/media"; then
    :
  else
    echo "[build] 未收集到媒体引擎产物（设置 MF_DIR/MF_DIST 后可单独执行 make build-media）" >&2
    rm -rf "$DIST/media"
  fi
fi

echo "$VERSION" > "$DIST/VERSION"
echo "[build] 发布目录就绪: $DIST"
