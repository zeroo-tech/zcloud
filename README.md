# zcloud

zeroo 云端一体服务：**Go 信令（zsignal v1）** + **内嵌媒体引擎（zeroo-media-fusion，替代 coturn）** + **Web 页面（预览 / 回放 / 控制）**。

完整设计见 zdesign 文档仓库：[`zcloud/01-平台设计.md`](../zdesign/zcloud/01-平台设计.md)（信令协议、ABI、安全基线等同仓 `contracts/`、`security/`）。

## 编译（Windows / Linux / ARM）

zcloud 由 Go 二进制（无 CGO）+ 静态页面 + 同平台的 zmedia-fusion 媒体产物组成。媒体引擎与宿主机同 OS/架构，先编媒体引擎再编 zcloud。

### Linux x64（生产/开发）

```bash
# 1) 构建媒体引擎（产物在 ../zmedia-fusion/build/linux-cloud/bin）
cd ../zmedia-fusion
cmake -S . -B build/linux-cloud -DCMAKE_BUILD_TYPE=Release -DZN_ENABLE_TLS=ON -DZMS_ENABLE_WEBRTC=ON
cmake --build build/linux-cloud -j"$(nproc)"
cd ../zcloud

# 2) 组装发布目录 dist/zcloud-<ver>/（自动收集媒体产物、页面、配置模板）
make build
```

### Linux arm64（云主机/边缘服务器）

```bash
cd ../zmedia-fusion && cmake --preset linux-arm64 && cmake --build --preset linux-arm64
cd ../zcloud
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "-s -w" -o dist/zcloud-linux-arm64/bin/zcloud ./cmd/zcloud
# 页面/配置按 scripts/build.sh 同样拷贝；媒体产物用 MF_DIST 指向 arm64 构建目录
```

### Windows（开发调试）

```powershell
# 1) 用 VS 构建 zmedia-fusion（见 ../zmedia-fusion/README.md），得到 build\windows-x64\bin\Release\zmedia-fusion.exe
# 2) 构建 zcloud
$env:CGO_ENABLED="0"
go build -trimpath -ldflags "-s -w" -o dist\zcloud-win\bin\zcloud.exe ./cmd/zcloud
# 3) 手动拷贝 web/、conf/，conf/zcloud.toml 中 media.bin 指向 zmedia-fusion.exe，media.http_addr 默认 0.0.0.0:8080
```

Windows 下也可在 WSL2 中直接使用 Linux 命令；生产部署（systemd、`make deploy`）按 Linux 走。

## 快速开始

```bash
# 1) 构建发布目录 dist/zcloud-<ver>/（先按上节准备媒体引擎）
make build

# 2) 本地试跑
cp conf/zcloud.toml.example conf/zcloud.toml   # 修改 auth.secret、server.public_url、media.public_ip
./dist/zcloud-<ver>/bin/zcloud check -c conf/zcloud.toml
./dist/zcloud-<ver>/bin/zcloud serve -c conf/zcloud.toml

# 3) 签发 token（角色：device / viewer / admin）
./bin/zcloud token -c conf/zcloud.toml --role viewer --sub alice --ttl 24h
./bin/zcloud token -c conf/zcloud.toml --role device --sub door-1 --ttl never
```

浏览器打开 `http://<host>/`（直连默认监听 `0.0.0.0:80`；上 Nginx 后走 HTTPS 443），粘贴 token 即可看到设备流列表、实时预览、录像回放与设备控制面板。

## 部署

```bash
make package                                   # 打 dist/zcloud-<ver>.tar.gz（不含真实配置）
HOST=root@<server> make deploy                 # 上传 → /opt/zcloud 切换 → 健康检查 → 失败回滚
```

远端目录 `/opt/zcloud/`，systemd unit 见 `deploy/zcloud.service`。端口规划以 `zdesign/03-端口与配置规范.md` 为准：默认 HTTP 80（或 Nginx 443）、媒体引擎内部 8080、UDP 3478 + 50000–50999 + 51000–51999。

## 目录

- `cmd/zcloud` 入口（serve / token / check / version）
- `internal/signaling` 信令 Hub（协议与 `zeroo-media-fusion/libs/zsignal` 完全对齐）
- `internal/media` 媒体引擎子进程守护、配置生成、HTTP 客户端、自动录制
- `internal/api`、`internal/httpx` 页面 API 与统一入口（鉴权 / 反代 / 静态页）
- `internal/auth` HMAC token、`internal/config` TOML 配置
- `web/` 页面（原生 ES Modules，无构建步骤；`vendor/hls.min.js` 为 hls.js 1.5.20）
- `conf/` 配置模板；`scripts/` 构建与部署脚本；`deploy/` systemd 与远端安装脚本
