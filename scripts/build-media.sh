#!/usr/bin/env bash
# 收集 zmedia-fusion 产物到指定目录（默认 dist/<ver>/media）。
# zmedia-fusion 源码/二进制都不进 zcloud 仓库，本脚本只做外部收集：
#   - MF_DIST：预编译产物目录（其下含 bin/ 或直接是 bin 目录内容）
#   - MF_DIR ：zmedia-fusion 仓库路径（默认 ../zmedia-fusion），
#              取 build/linux-x64/bin（cmake --build --preset linux-x64 产物）
# 输出布局（zmedia-fusion 按 <exe>/modules 加载模块，LD_LIBRARY_PATH 指向同目录）：
#   <dest>/bin/zmedia-fusion
#   <dest>/bin/libzms.so libznet.so libzbase.so
#   <dest>/bin/modules/libzms_{webrtc,storage,webapi,http_play}.so
# 不收集 libzms_signaling.so（信令统一由 Go 服务承担）。
set -euo pipefail

DEST="${1:?usage: build-media.sh <dest-media-dir>}"
MF_DIR="${MF_DIR:-../zmedia-fusion}"
MODULES=(libzms_webrtc.so libzms_storage.so libzms_webapi.so libzms_http_play.so)
LIBS=(libzms.so libznet.so libzbase.so)

resolve_src_bin() {
  if [ -n "${MF_DIST:-}" ]; then
    if [ -d "$MF_DIST/bin" ]; then echo "$MF_DIST/bin"; else echo "$MF_DIST"; fi
    return
  fi
  echo "$MF_DIR/build/linux-x64/bin"
}

SRC="$(resolve_src_bin)"
if [ ! -x "$SRC/zmedia-fusion" ]; then
  echo "[build-media] 未找到 $SRC/zmedia-fusion" >&2
  echo "[build-media] 请先构建 zmedia-fusion（cd ../zmedia-fusion && cmake --build --preset linux-x64），或设置 MF_DIR / MF_DIST" >&2
  exit 1
fi

missing=0
for f in "${LIBS[@]}" "${MODULES[@]}"; do
  if [ ! -f "$SRC/$f" ] && [ ! -f "$SRC/modules/$f" ]; then
    echo "[build-media] 缺少产物: $f（在 $SRC 或 $SRC/modules）" >&2
    missing=1
  fi
done
[ "$missing" = "0" ] || exit 1

rm -rf "$DEST"
mkdir -p "$DEST/bin/modules"
install -m 755 "$SRC/zmedia-fusion" "$DEST/bin/zmedia-fusion"
for f in "${LIBS[@]}"; do
  install -m 755 "$SRC/$f" "$DEST/bin/$f"
done
for f in "${MODULES[@]}"; do
  src="$SRC/$f"
  [ -f "$src" ] || src="$SRC/modules/$f"
  install -m 755 "$src" "$DEST/bin/modules/$f"
done

echo "[build-media] 已收集媒体引擎产物 -> $DEST"
( cd "$DEST" && find . -type f | sort )
