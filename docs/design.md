# zcloud 云端平台设计（草案 v1）

> 状态：待评审（先定设计，评审通过后再动手）
> 范围：云端信令（Go）、内嵌媒体引擎（替代 coturn）、完整 Web 页面、编译与远程部署

## 0. 意图理解（先对齐）

1. **云端信令统一用 Go 重写**。替换现有 `zeroo-media-fusion/modules/signaling`（C 模块）以及更早的 Node.js 信令。协议沿用 `libs/zsignal` v1（WebSocket JSON 信封 + 消息类型），设备端 `zsmart-device` 的 zsig 客户端与协议字段**零改动**，保证板端、中台继续可用。
2. **zeroo-media-fusion 里的信令模块代码不动**：保留不删、不修 bug，云端不加载它；后续只维护客户端（`libs/zsignal` / `signaling_client`）。
3. **zcloud 内置 zeroo-media-fusion 作为媒体引擎**：WHIP 推入 / WHEP 播放 / ICE / DTLS-SRTP / 内嵌 TURN（**替代 coturn**）/ 录像与回放。但 **zeroo-media-fusion 源码不拷进 zcloud 仓库**，编译期通过外部路径或预编译产物引用。
4. **页面做完整**：实时预览（WHEP）、设备控制（control.request/response 通道：云台/对讲/AI 等）、录像回放（云端录像列表 + 网页播放）。
5. **分支约定**：zcloud 统一以 `dev` 为开发主干，`main` 废弃（本地已切到 `dev` 并删除本地 `main`，远端 `main` 与默认分支请在推送时一并处理）。

几点需要确认的边界（不影响先做设计）：

- 设备端目前 `control.request` 是 unsupported 占位，控制通道页面先做完整（协议 + UI + 路由），云台/对讲等设备侧业务另行排期。
- 回放形态：云端录像按 fMP4 录制，网页用 HLS（m3u8 + init.mp4 + m4s）播放；PS 槽位回放仍只给桌面客户端，不进网页。
- 鉴权先用共享 token（device/viewer/admin 三个），协议里预留签名 token 扩展位。

## 1. 总体架构

```
┌──────────────── 板端 zsmart-device ────────────────┐
│ 采集/编码/OSD/YOLO → 同进程 zms ingest → WHIP 推流      │
│ 设备业务 → zsig client（WS 信令 v1，不动）              │
└───────┬──────────────────────────────┬──────────────┘
        │ WS /ws (信令)                 │ WHIP (媒体, HTTP/UDP)
        ▼                               ▼
┌──────────── 云端主机 ───────────────────────────────────────────┐
│  zcloud (Go, :8089)                 media-fusion (子进程)        │
│  ├ 静态页面  /                       ├ HTTP 127.0.0.1:18090      │
│  ├ 信令 WS   /ws                     │   /index/api/whip|whep    │
│  ├ 页面 API  /api/*                  │   /index/api/storage/*    │
│  ├ 反代      /index/api/* ───────►   │   /index/api/turn/*       │
│  └ 守护 zmedia-fusion 子进程          ├ 内嵌 TURN（替代 coturn）    │
│                                      ├ 云端录像（fMP4）与 HLS 回放  │
│                                      └ ICE/STUN/SRTP             │
└───────┬─────────────────────────────────────────────────────────┘
        │ HTTP 页面 + WS + REST；媒体 WHEP
        ▼
   浏览器（预览 / 控制 / 回放）
```

- 对外只暴露 **一个 TCP 端口 8089**：页面、WebSocket、REST、以及反代到 media-fusion 的 `/index/api/*`（WHIP/WHEP 上传下载、存储、回放）都走它。WHIP/WHEP URL 用对外地址拼（`http://<public>:8089/index/api/...`）。
- 媒体面 UDP：TURN 3478/UDP（内嵌）、ICE 媒体端口段（如 51000~52000/UDP）。
- 内嵌 TURN 替代 coturn：媒体引擎已带 STUN/TURN 服务端与 `/index/api/turn/credentials` 签发逻辑；Go 信令的 `turn.credentials` 消息直接转调该接口，设备与页面不感知 TURN 由谁提供。

## 2. 目录布局

```
zcloud/
├─ cmd/zcloud/main.go            程序入口（配置加载、组件装配、信号处理）
├─ internal/
│  ├─ config/                    配置结构体与加载（zcloud.toml）
│  ├─ signaling/                 信令 v1：协议信封、消息编解码、连接管理
│  │  ├─ proto.go                v1 信封与消息类型常量（与 libs/zsignal/proto.h 对齐）
│  │  ├─ hub.go                  设备表 / 流表 / 观看者表 / 按需推流状态机
│  │  ├─ device.go               设备连接（hello/心跳/stream.*/ai.detect/control.*）
│  │  ├─ viewer.go               观看连接（hello/list/subscribe/ai/p2p/control）
│  │  ├─ p2p.go                  p2p.* 消息在设备与观看者之间的转发
│  │  └─ turn.go                 TURN 凭证签发（转调媒体引擎 HTTP）
│  ├─ media/                     media-fusion 集成
│  │  ├─ proc.go                 子进程启停/守护/健康检查
│  │  ├─ client.go               本地 HTTP 客户端（whip/whep/turn/storage/health）
│  │  └─ inigen.go               由 zcloud.toml 生成 media-fusion 运行时 ini
│  ├─ api/                       页面 REST API（/api/*）
│  │  ├─ streams.go              流列表/状态
│  │  ├─ records.go              录像列表/回放地址/下载代理
│  │  └─ control.go              控制通道 HTTP 入口（可选，等价 WS control.request）
│  └─ httpx/                     静态页服务、/index/api 反代、鉴权中间件
├─ web/                          页面（原生 JS，无构建步骤，和现有 www 风格一致）
│  ├─ index.html
│  ├─ app.js                     路由、WS 连接、全局状态
│  ├─ live.js                    预览：WHEP 播放、AI 框叠加、状态/统计
│  ├─ control.js                 控制面板：云台/对讲/AI 开关（control.* 通道）
│  ├─ playback.js                回放：录像检索、时间轴、HLS 播放
│  ├─ api.js / ws.js             页面 API/WS 封装
│  ├─ style.css
│  └─ vendor/hls.min.js          HLS 播放（第三方，注明版本与许可）
├─ conf/
│  ├─ zcloud.toml.example        Go 配置模板
│  └─ zms.ini.example            media-fusion 配置模板
├─ deploy/
│  ├─ zcloud.service             systemd unit
│  └─ remote-install.sh          远端安装/切换脚本（部署时随包上传）
├─ scripts/
│  ├─ build.sh                   编译 Go + 组装 dist
│  ├─ build-media.sh             编译/收集 media-fusion 产物（外部路径）
│  └─ deploy.sh                  远程部署（打包上传、原子切换、健康检查）
├─ docs/
│  └─ design.md                  本文档
├─ Makefile
├─ go.mod / go.sum
└─ .gitignore                    忽略 dist/、*.so、产物与本地配置
```

不放入仓库的内容：zeroo-media-fusion 源码、任何二进制/动态库、真实配置（含 token/密码）、`dist/`。

## 3. 信令服务（Go）设计

### 3.1 协议兼容

- 传输：WebSocket 文本帧，路径 `/ws`（可配）；单帧上限 256KB。
- 鉴权：握手 `?token=` 或 `Authorization: Bearer`，按 token 区分设备/观看者角色与权限。
- 信封：`{"v":1,"type":"...","id":"...","ref":null,"ts":<ms>,"payload":{...}}`。
- 消息类型与 payload 字段与 `libs/zsignal/include/zsignal/proto.h`、C 版 `modules/signaling/signaling_server.c` **逐字段对齐**，见下表。

| 分类 | 消息 | 方向 | 说明 |
|---|---|---|---|
| 设备 | `device.hello` / `device.welcome` | c→s / s→c | 注册、分配 sessionId、心跳间隔、推流地址模板 |
| 设备 | `heartbeat` / `heartbeat.ack` | 双向 | 应用层心跳（超时清理设备与流） |
| 推流 | `stream.start` / `stream.stop` | s→c | 按需推流：携带 whipUrl、token、aiDetect、reason |
| 推流 | `stream.started` / `stream.stopped` | c→s | 设备确认推流启停（ok/error） |
| 观看 | `viewer.hello` / `viewer.list`→`stream.list` | c→s / s→c | 流目录与状态（state/pushing/watchers/codecs/ai） |
| 观看 | `viewer.subscribe`→`viewer.subscribed` | c→s / s→c | 订阅观看，返回 whepUrl/token；首订阅触发推流 |
| 观看 | `viewer.unsubscribe` / `stream.state` | c→s / s→c | 退订（WS 断开同样退订）；流状态变化推送 |
| AI | `ai.subscribe` / `ai.unsubscribe` / `ai.detect` | 双向 | 检测框仅转发给订阅者；payload 与 KVS detect 对齐 |
| P2P | `p2p.request/offer/answer/candidate/stop/closed` | 双向 | 设备与观看者之间按 `from/to` 转发，不做媒体中继 |
| 控制 | `control.request/response/event` | 双向 | `channel` + `payload`；观看者→设备按 ref 回送；设备事件→订阅者 |
| 其它 | `turn.credentials`、`ping`/`pong`、`error` | 双向 | TURN 临时凭证转调媒体引擎；错误统一信封 |

### 3.2 状态模型与按需推流

- `device`：`deviceId → {conn, app, streams, lastSeen, caps}`；同 deviceId 重连踢旧连接；心跳超时断开并回收。
- `stream`：`app/stream → {deviceId, state(idle|starting|pushing|stopping), watchers, aiSubs, startAt, idleTimer}`。
- 调度：`watchers 0→1` 立即发 `stream.start`，启动 `start_timeout`（默认 20s）等待 `stream.started` 或媒体源上线；`watchers 1→0` 起 `idle_stop_timeout`（默认 15s）后发 `stream.stop`；推流失败/超时向观看者推 `stream.state(stopped)` 并回收。
- 并发：每连接一个读协程 + 一个有界写队列（满则断开慢客户端）；Hub 用单把锁保护全部表，消息处理临界区内不做网络/磁盘 IO。

### 3.3 页面 API（Go，/api/*）

- `GET /api/streams`：流目录（信令 Hub 合并媒体引擎 `/index/api/media/list` 的在线/推流状态）。
- `GET /api/records?channel=&date=`：代理媒体引擎 `/index/api/storage/record/list`，归一化为 `{id, channel, format, startMs, endMs, bytes, state}`。
- `GET /api/records/{id}/playlist`：返回该段 fMP4 的 HLS 地址（经反代的相对 URL）。
- `POST /api/control`：`{channel, payload}`，走与 WS `control.request` 相同的路由。
- `GET /api/turn`：TURN 凭证（转调媒体引擎，同 `turn.credentials`）。
- `GET /api/health`：Go + 子进程健康状态。
- 兼容旧路径 `GET /index/api/signaling/stats|streams`（返回 Go Hub 的统计/流表）。
- `/index/api/*` 其余路径（whip/whep/storage/playback/media/...）原样反代到 `127.0.0.1:18090`，页面不直连媒体引擎端口。

## 4. media-fusion 集成（替代 coturn）

- 运行形态：`zcloud` 启动时拉起 `zmedia-fusion --config conf/runtime_zms.ini` 子进程并守护（健康检查 `/index/api/system/health`，异常退出自动重启）；退出时优雅停止。
- 配置：`conf/zcloud.toml` 为唯一配置源，Go 生成/覆盖 `runtime_zms.ini`（与板端 `write_effective_zms_ini` 同思路），模板见 `conf/zms.ini.example`。关键段：

```ini
[mode]
mode = media-storage-all        ; 媒体分发 + 云端录制；不含信令
[signaling]
enable = 0                      ; 信令统一走 Go，不加载 C 信令模块
[http]
port = 18090
listen_host = 127.0.0.1         ; 只给 Go 反代
[webrtc]
enable = 1
public_ip = <EIP>
port_min = 51000
port_max = 52000
max_sessions = 16
[turn]
enable = 1                      ; 内嵌 TURN 替代 coturn
realm = zeroo
listen_port = 3478
[storage]
dir = /opt/zcloud/data/record
default_format = fmp4           ; 网页回放用 HLS/fMP4
capacity_gb = 20
retention_days = 7
slot_max_second = 180
```

- 源码不入库：`scripts/build-media.sh` 通过环境变量 `MF_DIR`（默认 `../zeroo-media-fusion`）调用其既有 x86_64 构建（`build/linux-cloud`）取产物，或直接消费外部预编译包 `MF_DIST`；只收集 `zmedia-fusion`、`libzms/libznet/libzbase.so`、`modules/libzms_{webrtc,storage,webapi,http_play}.so`（不含 `libzms_signaling.so`）。
- TURN 凭证：`turn.credentials` 与 `/api/turn` 都转调 `/index/api/turn/credentials`；coturn 从部署清单移除，防火墙只留 3478/UDP + 媒体 UDP 段 + 8089/TCP。

## 5. 编译设计

| 命令 | 作用 |
|---|---|
| `make build` | 编译 Go（`CGO_ENABLED=0`，版本 ldflags）+ 组装 `dist/`（含 web、conf 模板；如已有 `MF_DIST` 则一并收集媒体产物） |
| `make build-media` | 调外部 media-fusion 编译/收集产物到 `dist/media/` |
| `make package` | 打 `dist/zcloud-<version>.tar.gz`（不含真实配置） |
| `make deploy HOST=root@x.x.x.x` | 上传发布包并执行远端切换 + 健康检查 |
| `make clean` | 清 `dist/` 与构建缓存 |

`dist/` 布局（部署包内容）：

```
bin/zcloud
media/bin/zmedia-fusion
media/lib/{libzms,libznet,libzbase}.so
media/modules/libzms_{webrtc,storage,webapi,http_play}.so
web/...
conf/zcloud.toml.example
conf/zms.ini.example
```

## 6. 远程部署与配置结构

- 远端目录 `/opt/zcloud/`：

```
/opt/zcloud/
├─ bin/zcloud                 Go 二进制
├─ media/{bin,lib,modules}    media-fusion 及模块
├─ web/                       静态页面
├─ conf/zcloud.toml           真实配置（首次从 example 拷，升级不覆盖）
├─ conf/runtime_zms.ini       由 Go 生成
├─ data/record/               云端录像
└─ logs/                      zcloud.log / zmedia-fusion.log
```

- systemd：`zcloud.service`（`Restart=always`，`ExecStart=/opt/zcloud/bin/zcloud -c /opt/zcloud/conf/zcloud.toml`；media-fusion 由 zcloud 子进程管理，不单独建 unit）。
- `scripts/deploy.sh`：`make package` → scp 到远端 `/tmp` → 远端解包到 `/opt/zcloud.staging` → 保留旧 `conf/` 与 `data/` → 停服务 → 切换目录（符号链接或 rename）→ 启服务 → `curl /api/health` 验证，失败回滚上一版目录。
- 端口/防火墙：TCP 8089（页面+WS+REST+反代）；UDP 3478（TURN）；UDP 51000~52000（ICE/TURN relay）。
- `conf/zcloud.toml` 结构：

```toml
[server]
listen = ":8089"
public_url = "http://<公网IP>:8089"

[auth]
device_token = "..."
viewer_token = "..."
admin_token = "..."

[signaling]
path = "/ws"
heartbeat_sec = 15
idle_stop_timeout_sec = 15
start_timeout_sec = 20
max_viewers_per_stream = 8

[media]
bin = "/opt/zcloud/media/bin/zmedia-fusion"
config = "/opt/zcloud/conf/runtime_zms.ini"
http_addr = "127.0.0.1:18090"
auto_start = true

[media.webrtc]
public_ip = "<公网IP>"
port_min = 51000
port_max = 52000
max_sessions = 16

[media.turn]
enable = true
listen_port = 3478
realm = "zeroo"

[record]
dir = "/opt/zcloud/data/record"
capacity_gb = 20
retention_days = 7
slot_max_second = 180
```

## 7. 页面设计

- 形态：静态单页，原生 JS（ES modules）+ CSS，无构建步骤；所有请求走同源 `/api/*` 与 `/ws`，由 Go 服务与反代，页面不感知媒体引擎端口。
- 布局：顶部设备/流选择与状态徽标；主区三个 Tab——**实时预览**、**回放**、**控制**（也可把控制并进预览右侧面板）。移动端自适应。

**实时预览（live）**
1. 选流 → WS `viewer.subscribe(app, stream, aiDetect)` → 取 `whepUrl/token` → WHEP `POST` 建 `RTCPeerConnection` → `<video>` 播放；断线重试（沿用现有 viewer.js 的重试/清理逻辑）。
2. 流状态条：`idle/starting/pushing/stopped`（`stream.state` 推送）、在线人数、`getStats` 码率/帧率/丢包。
3. AI 叠加：`ai.detect` 消息按 `pts_ms` 对齐画在 canvas 上；开关发 `ai.subscribe`。
4. 离开页面/切流：`viewer.unsubscribe` + DELETE WHEP 资源；无观看者时云端超时自动停推。

**控制（control）**
- 复用统一通道：WS `control.request{channel, payload}`，按 `ref` 匹配 `control.response` 显示结果。
- 首个 channel `ptz`：方向/变倍/聚焦/预置位（payload 字段随设备端 PTZ 协议定稿）；`talk` 对讲（需要 HTTPS + 麦克风，预留 UI 与开关）；`ai` 规则开关/灵敏度。
- 设备端未实现前页面显示“设备不支持”，不报错。

**回放（playback）**
- 日期 + 通道筛选 → `GET /api/records` 列表（时间段、时长、大小）+ 24h 时间轴条 → 点击某段 → `hls.js` 播放 `/api/records/{id}/playlist` 的 `index.m3u8`（fMP4）；支持倍速/暂停/下载（`/api/records/{id}/download`）。
- 无录像/加载失败/过期给出明确空态。

## 8. 里程碑

| 阶段 | 内容 | 验收 |
|---|---|---|
| M0 | dev 分支、Go 骨架、配置加载、静态页服务、/api/health、/index/api 反代 | `zcloud` 能起、反代通、页面能打开 |
| M1 | Go 信令全量消息（device/viewer/p2p/ai/control/turn/ping）+ Hub 状态机 + stats/streams | 模拟设备/观看者脚本跑通：注册→订阅→按需推流→停推→P2P 转发→检测转发；与 C 版行为对齐 |
| M2 | media-fusion 构建脚本、子进程守护、runtime ini 生成、内嵌 TURN 替代 coturn、fMP4 录制 | 板端不改动连上 Go 信令，WHIP 推到云端、WHEP 可出流、TURN 不走 coturn |
| M3 | 页面：预览（WHEP+AI 叠加+统计）→ 回放（列表+HLS）→ 控制面板 | 浏览器能看、能回放、控制通道往返 |
| M4 | deploy.sh + systemd + 云端切换 | 一键部署、健康检查、失败回滚；旧 Node/C 信令下线 |

## 9. 待确认

1. 域名与 HTTPS：对讲/麦克风需要 HTTPS，是否上证书（页面、WHEP、WS 统一 TLS）。
2. 鉴权：共享 token 是否够用，是否需要 HMAC 签名 token（协议已预留）。
3. 云端录像容量/保留策略（码率 × 时长 × 并发路数）与磁盘大小。
4. 设备端控制插件（PTZ/对讲/AI 规则）的实现排期。
5. 是否保留旧 `viewer.html` 的兼容入口（默认不保留，新页面统一）。
