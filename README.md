# zcloud-server

zeroo vision 的云端一体服务：一个进程同时是信令服务器、媒体分发引擎（内嵌 zmedia-fusion，自带 WebRTC 与 TURN，不需要 coturn）和 Web 页面。

## 做什么的

设备推流上来，浏览器打开页面就能看实时画面、回放录像、控制设备。适合把多台设备或边缘节点接到一个公网入口统一分发。

## 有什么

- 信令服务：WebSocket（`/ws`，zsignal v1 协议），设备注册、心跳、开停流、控制请求转发、AI 检测框转发
- 鉴权：HMAC-SHA256 token，角色分 device / viewer / admin，命令行签发
- 媒体分发：内嵌 zmedia-fusion（自动拉起并守护子进程），支持 WHIP 推流、WHEP 播放、FLV、HLS，自带 STUN / TURN（替代 coturn）
- 自动录制：设备流上线自动 fMP4 录制，停推自动停
- Web 页面：原生 ES Modules，无构建步骤，支持设备流列表、实时预览、录像回放、云台控制
- 配置自动生成媒体引擎的 `runtime_zms.ini`，只需维护一份 `conf/zcloud.toml`

## 优势

- 一个进程 = 信令 + 媒体 + 页面，不用另起 nginx、coturn、SRS
- WebRTC 和 TURN 内置，公网部署填好 `public_ip`、放通端口就能用
- 设备 WHIP 推流、浏览器 WHEP 播放，浏览器不用装插件
- 一份 `zcloud.toml` 自动生成媒体引擎配置，不用分别维护两套
- 命令行签发 token，角色分 device / viewer / admin，接入简单

## 怎么编译

zcloud 由三部分组成：Go 二进制（无 CGO）+ `web/` 静态页面 + 同平台的 zmedia-fusion 产物。媒体引擎要先准备好，有两种方式：

- **二进制模式（推荐）**：从 [zmedia-fusion-pub](https://github.com/zervision/zmedia-fusion-pub) 下载对应平台的 `releases/<版本>/linux-x64/`，构建时用 `MF_DIST` 指过去
- **源码模式**：同机有 zmedia-fusion 源码，先编出 `../zmedia-fusion/build/linux-x64/bin`（`cmake --preset linux-x64 && cmake --build --preset linux-x64`），`make build` 默认从那里收集

Linux x64：

```bash
make build
# 二进制模式：MF_DIST=../zmedia-fusion-pub/releases/v1.0.0/linux-x64 make build
```

产物在 `dist/zcloud-<ver>/`：`bin/zcloud`、`media/`、`web/`、`conf/`。

Linux arm64（云主机 / 边缘服务器）：

```bash
make build GOOS=linux GOARCH=arm64
# 媒体产物用 MF_DIST 指向 arm64 的 zmedia-fusion 目录
```

Windows 只建议开发调试，生产按 Linux 走。Windows 下编 Go 二进制和页面后，把媒体引擎的 `zmedia-fusion.exe` 和 `modules/` 放进去，`conf/zcloud.toml` 里 `media.bin` 指向它即可（也可以在 WSL2 里直接用 Linux 命令）。

## 怎么用

```bash
# 1) 复制并修改配置：auth.secret（必填，>=16 字节）、server.public_url、media.public_ip
cp conf/zcloud.toml.example conf/zcloud.toml

# 2) 检查配置
./dist/zcloud-<ver>/bin/zcloud check -c conf/zcloud.toml

# 3) 启动
./dist/zcloud-<ver>/bin/zcloud serve -c conf/zcloud.toml

# 4) 签发 token（角色：device / viewer / admin）
./bin/zcloud token -c conf/zcloud.toml --role viewer --sub alice --ttl 24h
./bin/zcloud token -c conf/zcloud.toml --role device --sub door-1 --ttl never
```

浏览器打开 `http://<host>/`（默认监听 80；前置 Nginx 时走 HTTPS 443），粘贴 token 就能看到设备流、预览、回放和控制面板。

端口要放通：HTTP 80（或 443）、媒体引擎内部 8080（本机）、UDP 3478（TURN）和 UDP 50000–50999（ICE 媒体）、51000–51200（TURN relay）。公网部署记得填 `media.public_ip`，否则 WebRTC 候选地址会是内网 IP，外网连不上。

部署：

```bash
make package                              # 打 dist/zcloud-<ver>.tar.gz（不含真实配置）
HOST=root@<server> make deploy            # 上传到 /opt/zcloud、切换、健康检查，失败自动回滚
```

systemd 单元见 `deploy/zcloud.service`。

## 目录

- `cmd/zcloud` 入口（serve / token / check / version）
- `internal/signaling` 信令 Hub（协议与 zmedia-fusion 的 libs/zsignal 对齐）
- `internal/media` 媒体引擎子进程守护、配置生成、HTTP 客户端、自动录制
- `internal/api`、`internal/httpx` 页面 API 与统一入口（鉴权 / 反代 / 静态页）
- `internal/auth` HMAC token；`internal/config` TOML 配置
- `web/` 页面；`conf/` 配置模板；`scripts/` 构建部署脚本；`deploy/` systemd 与安装脚本

## 许可

MIT，见 [LICENSE](LICENSE)。Copyright (c) 2026 chenqianwu (Zeroo Vision)。
