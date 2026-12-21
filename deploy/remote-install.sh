#!/usr/bin/env bash
# 远端安装/升级 zcloud（在目标主机以 root 执行；由 scripts/deploy.sh 上传调用）。
# 用法: remote-install.sh <zcloud-<ver>.tar.gz>
#
# 布局：/opt/zcloud/{bin,media,web,conf,data,logs,deploy}
#   - conf/data/logs 升级时保留（conf 优先用现有，缺失才从模板生成）
#   - 切换失败（/api/health 不通过）自动回滚到 /opt/zcloud.prev
set -euo pipefail

PKG="${1:?usage: remote-install.sh <package.tar.gz>}"
ROOT=/opt/zcloud
PREV=/opt/zcloud.prev
FAILED=/opt/zcloud.failed
STAGING=/opt/zcloud.staging
SERVICE=zcloud
HEALTH_URL="${HEALTH_URL:-http://127.0.0.1:8089/api/health}"

if [ "$(id -u)" != "0" ]; then
  echo "[install] 需要 root 权限执行" >&2
  exit 1
fi
[ -f "$PKG" ] || { echo "[install] 找不到发布包: $PKG" >&2; exit 1; }

NAME=$(basename "$PKG" .tar.gz) # zcloud-<ver>
rm -rf "$STAGING"
mkdir -p "$STAGING"
tar -xzf "$PKG" -C "$STAGING"
SRC="$STAGING/$NAME"
if [ ! -x "$SRC/bin/zcloud" ]; then
  echo "[install] 发布包结构异常：缺少 $NAME/bin/zcloud" >&2
  exit 1
fi

# ── 保留已有配置/数据/日志 ──
mkdir -p "$SRC/conf" "$SRC/data" "$SRC/logs"
if [ -d "$ROOT/conf" ]; then
  cp -a "$ROOT/conf/." "$SRC/conf/"
fi
if [ ! -f "$SRC/conf/zcloud.toml" ]; then
  cp "$SRC/conf/zcloud.toml.example" "$SRC/conf/zcloud.toml"
  chmod 600 "$SRC/conf/zcloud.toml"
  echo "[install] 已从模板生成 conf/zcloud.toml —— 首次部署请编辑 auth.secret / media.public_ip 后 systemctl restart $SERVICE"
fi
if [ -d "$ROOT/data" ]; then
  cp -a "$ROOT/data/." "$SRC/data/"
fi
if [ -d "$ROOT/logs" ]; then
  cp -a "$ROOT/logs/." "$SRC/logs/"
fi

# ── 安装 systemd unit ──
install -m 644 "$SRC/deploy/zcloud.service" "/etc/systemd/system/$SERVICE.service"
systemctl daemon-reload

# ── 停旧服务并切换目录 ──
systemctl stop "$SERVICE" 2>/dev/null || true
rm -rf "$PREV"
if [ -d "$ROOT" ]; then
  mv "$ROOT" "$PREV"
fi
mv "$SRC" "$ROOT"
rm -rf "$STAGING"
systemctl enable "$SERVICE" >/dev/null 2>&1 || true
systemctl start "$SERVICE"

# ── 健康检查（最多 20s，要求 Go 与媒体引擎都就绪）──
ok=0
body=""
for _ in $(seq 1 20); do
  body=$(curl -fsS --max-time 2 "$HEALTH_URL" 2>/dev/null || true)
  if echo "$body" | grep -q '"ok":true'; then
    ok=1
    break
  fi
  sleep 1
done

if [ "$ok" != "1" ]; then
  echo "[install] 健康检查失败，回滚上一版本" >&2
  echo "[install] 最近健康响应: ${body:-（无）}" >&2
  systemctl stop "$SERVICE" 2>/dev/null || true
  journalctl -u "$SERVICE" -n 30 --no-pager >&2 || true
  rm -rf "$FAILED"
  mv "$ROOT" "$FAILED"
  if [ -d "$PREV" ]; then
    mv "$PREV" "$ROOT"
    systemctl start "$SERVICE" 2>/dev/null || true
  fi
  exit 1
fi

echo "[install] 部署成功: $NAME"
echo "[install] 健康响应: $body"
systemctl is-active "$SERVICE"
