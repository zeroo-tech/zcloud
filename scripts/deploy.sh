#!/usr/bin/env bash
# 本机一键部署：上传发布包 + remote-install.sh 到目标主机并执行。
# 用法: HOST=root@1.2.3.4 [SSH_PORT=22] scripts/deploy.sh
# 前置：已执行 make package；已配置 ssh 免密（或交互输入密码）。
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
HOST="${HOST:?usage: HOST=root@<已有服务器IP或域名> scripts/deploy.sh}"
SSH_PORT="${SSH_PORT:-22}"
VERSION="${VERSION:-$(cat "$ROOT/dist/VERSION" 2>/dev/null || git -C "$ROOT" describe --tags --always --dirty 2>/dev/null || echo dev)}"
PKG="$ROOT/dist/zcloud-$VERSION.tar.gz"

if [ ! -f "$PKG" ]; then
  echo "[deploy] 缺少发布包 $PKG，请先执行 make package" >&2
  exit 1
fi

REMOTE_DIR=/tmp/zcloud-deploy
SSH_CMD=(ssh -p "$SSH_PORT" -o ServerAliveInterval=15)
SCP_CMD=(scp -P "$SSH_PORT")

echo "[deploy] 上传 $PKG -> $HOST:$REMOTE_DIR/"
"${SSH_CMD[@]}" "$HOST" "mkdir -p $REMOTE_DIR"
"${SCP_CMD[@]}" "$PKG" "$ROOT/deploy/remote-install.sh" "$HOST:$REMOTE_DIR/"

echo "[deploy] 远端安装/切换"
"${SSH_CMD[@]}" "$HOST" "bash $REMOTE_DIR/remote-install.sh $REMOTE_DIR/$(basename "$PKG")"
