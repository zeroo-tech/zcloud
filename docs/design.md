# zcloud 云端平台设计（v2）

> 状态：设计已确认，M0–M3 已在本仓库实现并通过本地联调；M4 部署脚本就绪，待上线。
> 范围：云端信令（Go）、内嵌媒体引擎（替代 coturn）、完整 Web 页面、编译与远程部署。

## 0. 目标与已确认决策

1. **云端信令统一用 Go 重写**（`internal/signaling`），替换 `zeroo-media-fusion/modules/signaling`（C 模块）与更早的 Node.js 信令。协议沿用 `libs/zsignal` v1（WebSocket JSON 信封 + 消息类型），设备端 `zsmart-device` 的 zsig 客户端与协议字段**零改动**。
2. **zeroo-media-fusion 里的 C 信令服务端已删除**：`modules/signaling`、旧观看页 `www/`、旧云部署目录 `deploy-cloud/` 与 `[signaling]` 配置均已清理（设计稿归档在 `docs/history/zeroo信令系统设计与实施计划.md`）；`zeroo-media-fusion` 只保留引擎与客户端 `libs/zsignal`（设备端在用）。
3. **zcloud 内嵌 zeroo-media-fusion 作为媒体引擎**：WHIP 推入 / WHEP 播放 / ICE / DTLS-SRTP / 内嵌 TURN（**替代 coturn**）/ 云端 fMP4 录像与 HLS 回放。**zeroo-media-fusion 源码不进 zcloud 仓库**，构建时通过 `MF_DIR` / `MF_DIST` 收集产物。
4. **页面做完整**：实时预览（WHEP + 检测框叠加 + 统计）、录像回放（fMP4 → HLS）、设备控制（统一 `control.request` 通道，PTZ/对讲/AI 规则）。
5. **分支约定**：zcloud 统一以 `dev` 为开发主干，`main` 废弃。

已确认的边界与参数：

| 议题 | 结论 |
|---|---|
| HTTPS / 域名 | 上 HTTPS；域名已申请（在另一台服务器，尚未配置）。zcloud 支持直出 TLS（`server.tls_cert/tls_key`）或前置 nginx 反代 |
| 鉴权 | 直接上 **HMAC-SHA256 签名 token**（`zc1.<payload>.<sig>`），角色 `device / viewer / admin` |
| 云端录像保留 | 最近 **3 天**、容量上限约 **30GB**（`record.retention_days = 3`、`capacity_gb = 30`） |
| 设备端 PTZ/对讲 | 等设备采购/固件实现后再开放；本期**预留协议槽位与 UI**，页面已可通过统一控制通道下发，设备未实现时返回 `unsupported` 并由页面提示 |
| 回放形态 | 云端录像按 fMP4 录制，网页用 HLS（`index.m3u8` + `init.mp4` + `*.m4s`）播放；PS/MP4 录像仍只给桌面客户端 |
| 多设备约定 | 信令流键是 `app/stream`，且录制通道键（`channel_key`）取 `stream`；**多设备场景请把设备端 `signaling.app` 设为设备唯一名**（如 deviceId），默认 `live` 仅适合单设备 |

## 1. 总体架构

```
┌──────────────── 板端 zsmart-device ────────────────┐
│ 采集/编码/OSD/YOLO → 同进程 zms ingest → WHIP 推流      │
│ 设备业务 → zsig client（WS 信令 v1，不动）              │
└───────┬──────────────────────────────┬──────────────┘
        │ WS /ws (信令)                 │ WHIP (HTTP + UDP ICE)
        ▼                               ▼
┌──────────── 云端主机 ───────────────────────────────────────────┐
│  zcloud (Go, :8089)                 media-fusion (子进程)        │
│  ├ 静态页面  /                       ├ HTTP 127.0.0.1:18090      │
│  ├ 信令 WS   /ws                     │   /index/api/whip|whep    │
│  ├ 页面 API  /api/*                  │   /index/api/storage/*    │
│  ├ 反代      /index/api/* ───────►   │   /index/api/turn/*       │
│  ├ 反代      /zcs_server/hls/* ──►   │   /zcs_server/hls/*（fMP4 回放）│
│  └ 守护 zmedia-fusion 子进程          ├ 内嵌 TURN（替代 coturn）    │
│                                      ├ 云端录像（fMP4，自动启停）  │
│                                      └ ICE/STUN/SRTP             │
└───────┬─────────────────────────────────────────────────────────┘
        │ HTTP 页面 + WS + REST；媒体 WHEP / HLS
        ▼
   浏览器（预览 / 回放 / 控制）
```

- 对外只暴露 **一个 TCP 端口 8089**：页面、WebSocket、REST、媒体 API 反代（WHIP/WHEP/存储/TURN 凭证/录像 HLS）。
- UDP：TURN 3478 + TURN relay 51000–51200 + WebRTC ICE 50000–50999（按 `conf/zcloud.toml.example` 默认值）。
- 媒体引擎只监听 `127.0.0.1:18090`，所有外部访问都经 Go 鉴权后反代。

## 2. 目录布局

```
zcloud/
├─ cmd/zcloud/main.go            入口：serve / token / check / version
├─ internal/
│  ├─ config/config.go           配置结构、默认值、严格校验（未知键报错）
│  ├─ auth/token.go              HMAC token 签发/校验（zc1 格式）
│  ├─ signaling/
│  │  ├─ proto.go                v1 信封、消息类型常量、payload 工具
│  │  ├─ conn.go                 WS 连接：读/写协程、有界发送队列（慢客户端断开）
│  │  ├─ hub.go                  Hub：连接表/流表/在途控制/巡检/按需推流状态机/统计
│  │  ├─ handlers.go             消息分发：设备/观看/AI/控制/TURN
│  │  ├─ p2p.go                  p2p.* 消息按 from/to 转发
│  │  └─ hub_test.go             协议级测试（双端模拟，覆盖全流程与超时）
│  ├─ media/
│  │  ├─ client.go               媒体引擎本地 HTTP 客户端（health/turn/storage/media list）
│  │  ├─ inigen.go               由 zcloud.toml 生成 runtime_zms.ini
│  │  ├─ proc.go                 zmedia-fusion 子进程守护（指数退避重启、优雅退出）
│  │  └─ recorder.go             录制钩子：流推流上线自动起 fMP4 录制、停推自动停
│  ├─ api/api.go                 /api/* 与 /index/api/signaling/* 兼容接口
│  └─ httpx/server.go            路由、鉴权中间件、静态页、/index/api 与 /zcs_server 反代
├─ web/                          页面（原生 ES Modules，无构建步骤）
│  ├─ index.html / style.css
│  ├─ js/{app,api,ws,live,playback,control,ui}.js
│  └─ vendor/hls.min.js          hls.js 1.5.20（Apache-2.0，回放用）
├─ conf/
│  ├─ zcloud.toml.example        Go 配置模板（含逐项注释）
│  └─ zms.ini.example            生成后的媒体引擎 ini 示例（只读参考）
├─ deploy/
│  ├─ zcloud.service             systemd unit
│  └─ remote-install.sh          远端安装/切换/健康检查/回滚
├─ scripts/
│  ├─ build.sh                   编译 Go + 组装 dist/zcloud-<ver>/
│  ├─ build-media.sh             从 MF_DIR / MF_DIST 收集媒体产物
│  └─ deploy.sh                  上传发布包并远端执行
├─ docs/design.md                本文档
├─ Makefile / go.mod / go.sum
└─ .gitignore                    忽略 dist/、真实配置、data/logs
```

不放入仓库：zeroo-media-fusion 源码与二进制、真实配置（含 secret/token）、`dist/`。

## 3. 信令服务（Go）

### 3.1 协议兼容

- 传输：WebSocket 文本帧，路径 `/ws`（可配），单帧上限 256KB。
- 握手鉴权：`?token=` 或 `Authorization: Bearer`，校验 HMAC token；失败 401。
- token 格式：

```
zc1.<base64url(payload)>.<base64url(HMAC-SHA256(secret, "zc1."+payload))>
payload = {"role":"viewer|device|admin","sub":"可选主体","iat":...,"exp":...}
```

  - 角色权限：`device` 仅设备消息（`device.hello` 等），`viewer` 仅观看消息，`admin` 两者皆可。
  - `device` token 签发时带 `--sub <deviceId>` 即绑定设备 ID：设备 `hello` 上报不同 `deviceId` 返回 403。
  - `exp=0` 表示永不过期（`--ttl never`，仅用于设备长期 token）。
  - 签发：`zcloud token -c conf/zcloud.toml --role viewer --sub alice --ttl 24h`。
  - 网关推流凭据：`zcloud` 由 `auth.secret` 经 HMAC 派生（`auth.DeriveMediaToken`，形如 `zmg1.<base64url>`），只随 `stream.start.token` 下发给设备；设备 WHIP 推流时以 `Authorization: Bearer` 回带，HTTP 入口仅对 `/index/api/whip*` 放行。不落盘、不单独配置，轮换 `auth.secret` 即失效。观看端 WHEP 用自己的 `zc1` token，不接收该凭据。
- 信封：`{"v":1,"type":"...","id":"...","ref":"...","ts":<ms>,"payload":{...}}`；请求-响应用 `ref` 关联原始 `id`。
- 消息类型与 payload 字段与 `libs/zsignal/include/zsignal/proto.h`、C 版 `signaling_server.c` **逐字段对齐**：

| 分类 | 消息 | 方向 | 说明 |
|---|---|---|---|
| 设备 | `device.hello` / `device.welcome` | c→s / s→c | `deviceId/app/streams[{stream,codecs{video,audio},ai{detect}}]/caps{p2p}` → `sessionId/heartbeatSec/serverTime` |
| 设备 | `heartbeat` / `heartbeat.ack` | 双向 | 心跳超时 = 3×`heartbeat_sec`，超时断开设备并摘流 |
| 推流 | `stream.start` / `stream.stop` | s→c | `stream.start`: `stream/reason/whipUrl/token?/aiDetect`（`token` 为网关推流凭据，仅设备可见）；`stream.stop`: `stream/reason:"idle"` |
| 推流 | `stream.started` / `stream.stopped` | c→s | `stream/ok/error?` |
| 观看 | `viewer.hello` / `viewer.list`→`stream.list` | c→s / s→c | 流目录：`{streams:[{app,stream,deviceId,state,pushing,p2p,codecs,ai,watchers}]}` |
| 观看 | `viewer.subscribe`→`viewer.subscribed` | c→s / s→c | 入参 `app/stream/aiDetect`；响应 `app/stream/state/whepUrl/aiDetect/p2p` |
| 观看 | `viewer.unsubscribe` / `stream.state` | c→s / s→c | 退订（WS 断开等价退订）；`stream.state{app,stream,state,error?}` |
| AI | `ai.subscribe`(v) / `ai.unsubscribe` / `ai.detect` | 双向 | 有 AI 订阅者才向设备下发 `ai.subscribe enabled=true`；`ai.detect` 仅转发给 ai=true 的订阅者并补 `app/stream/transport:"signaling"` |
| P2P | `p2p.request/offer/answer/candidate/stop/closed` | 双向 | 按 `from/to`（sessionId）转发，不做媒体中继 |
| 控制 | `control.request/response/event` | 双向 | `channel + payload`；观看→设备换新 id，按 `ref` 回送并注入 `channel`；设备事件广播给订阅者 |
| 其它 | `turn.credentials`、`ping`/`pong`、`error` | 双向 | `turn.credentials` 转调媒体引擎签发 TURN 临时凭证；`error{code,message,ref}` |

### 3.2 状态模型与按需推流（与 C 版逐条对齐）

- `device`：`deviceId → conn`；同 deviceId 重连踢旧连接并摘流通知；心跳超时断开。
- `stream`：`app/stream → {dev, state(idle|starting|pushing|stopping), aiCapable, aiSent, idleDeadline, startDeadline}`。
- 调度：
  - `viewer.subscribe` / `p2p.request` 且流为 `idle` → 立即 `stream.start`，起 `start_timeout`（默认 20s）等 `stream.started`；超时置 `idle` 并推 `stream.state(stopped,"start timeout")`。
  - 设备 `stream.started ok=true` → `pushing` 并推 `stream.state`，同时触发录制钩子（自动起 fMP4 录制）。
  - watchers 归零（退订/断开）→ 起 `idle_stop_timeout`（默认 15s）→ `stream.stop`；`stream.stopped` 后若有观看者自动重新 `stream.start`。
  - **常驻推流（`record.always_on=true`，默认）**：设备上线即 `stream.start`（`reason:"record"`）并保持，不依赖观看者；退订不再触发空闲停推；设备主动停推/推流失败/启动超时按 `push_retry_delay`（默认 5s）自动重新 `stream.start`；只有设备离线才停。观看者订阅/退订只影响 `ai.subscribe` 与 WHEP。`always_on=false` 恢复为"有人看才推、顺带录"。
  - 设备离线/被踢 → 摘流、推 `stream.state(stopped,"device offline")`、向订阅者推 `p2p.closed(reason:"device offline")`、触发录制停止。
- 并发模型：每连接读协程 + 写协程（gorilla/websocket）；Hub 单锁保护全部表；发送走每连接有界队列（256 条，满则判定慢客户端断开），**临界区内不做任何阻塞 IO**。
- 巡检协程每秒轮询：控制超时（默认 30s → `error 504`）、设备心跳超时、启动超时、空闲停推。

### 3.3 HTTP API

除 `/api/health` 外均需 `Authorization: Bearer <token>` 或 `?token=`（viewer/device/admin 任一有效 token）：

| 路径 | 说明 |
|---|---|
| `GET /api/health` | **无需鉴权**。`{ok, version, uptimeMs, signaling:{...统计}, media:{ok,error,httpAddr}}` |
| `GET /api/streams` | 信令流目录 + 媒体引擎在线状态：`{streams:[{...,online}]}` |
| `GET /api/records?channel=&date=YYYY-MM-DD`（或 `start/end` 毫秒） | 录像分段归一化：`{channel,startMs,endMs,total,items:[{id,channel,format,formatName,startMs,endMs,durationMs,bytes,playable,playlistUrl?}]}`；`playable` = fMP4（format 3），`playlistUrl` = `/zcs_server/hls/<id>/index.m3u8` |
| `GET /api/records/{id}/playlist` | 返回 `{id,url,contentType}`（url 即上面的 HLS 地址） |
| `POST /api/control` | `{app,stream,channel,payload}`，与 WS `control.request` 走同一 Hub 路由，同步等待设备应答（超时 504） |
| `GET /api/turn?user=` | TURN 临时凭证（转调媒体引擎 `/index/api/turn/credentials`） |
| `GET /index/api/signaling/stats\|streams` | 兼容旧路径，返回 Go Hub 统计/流表 |
| `/index/api/*`（其余） | 反代到 `127.0.0.1:18090`（WHIP/WHEP/storage/media/system/turn 等）；`/index/api/whip*` 额外接受网关推流凭据（`stream.start.token`）作为 token |
| `/zcs_server/hls/<object>/<file>` | 反代到媒体引擎的 fMP4 录像 HLS 文件服务（鉴权同上） |

## 4. media-fusion 集成（替代 coturn）

- 运行形态：`zcloud` 启动时生成 `runtime_zms.ini`，以子进程拉起 `zmedia-fusion --config <ini> --log <log>` 并守护（异常退出指数退避重启；退出时先 SIGTERM，5s 后强杀）；健康检查 `/index/api/system/health`。
- 生成的 `runtime_zms.ini` 关键点（完整示例见 `conf/zms.ini.example`）：
  - `[mode] mode = media-storage-all`
  - `[signaling] enable = 0`（信令只走 Go）
  - `[webrtc] enable = 1` + `bind = 0.0.0.0`（HTTP 只绑回环，但 WebRTC UDP 必须对外收流，引擎需含 `[webrtc] bind` 支持）+ `advertise_host = <公网 IP>`
  - `[turn] enable = 1` + `external_ip` + `relay_port_min/max` + `secret=<自动随机>`（临时凭证签发/校验同进程内闭环）
  - `[storage] dir=<record.dir> capacity_gb=<record.capacity_gb> retention_days=<record.retention_days> slot_max_second=<record.slot_max_second> default_format=fmp4 source=inproc`、`[db] auto_resume=1`
  - `[server] bind=127.0.0.1`（只允许 Go 反代访问）、`[ports] http=<http_addr 端口> rtsp=0 rtmp=0`；`[api] secret` 取自 `media.api_secret`，留空即仅回环可访问（zcloud 调引擎、反代时自动带上该 secret）
- 云端录制自动启停（`internal/media/recorder.go`，实现 `signaling.RecorderHook`）：
  - 设备流进入 `pushing` → `GET /index/api/storage/record/start?channel=<stream>&format=3`
  - 流停止/离线 → `GET /index/api/storage/record/stop?channel=<stream>`
  - 录像目录：`<record.dir>/fmp4/<stream>/<YYYY-MM-DD>/<HHMMSS>/{index.m3u8,init.mp4,00000.m4s,...}`
  - 分片时长由 `record.slot_max_second` 控制（默认 600 = 10 分钟/片）；`[storage] max_second` 到点轮转新目录。
  - 保留策略由存储模块回收（`retention_days` / `capacity_gb`）。`always_on=false` 恢复原按需推流+录制。容量参考：主码流 1080p/2Mbps ≈ 18GB/天，生产 30GB 盘（可用 24GB）下 `capacity_gb=20` ≈ 约 1 天滚动覆盖。
- TURN 凭证：信令 `turn.credentials` 与 `/api/turn` 都转调 `/index/api/turn/credentials`；coturn 从部署清单移除，防火墙只需 8089/TCP + 3478/UDP + 50000–51200/UDP。
- 产物收集：`scripts/build-media.sh` 只收 `zmedia-fusion`、`libzms/libznet/libzbase.so` 与 `libzms_{webrtc,storage,webapi,http_play}.so`（**不含** `libzms_signaling.so`），布局为 `media/bin/{zmedia-fusion,*.so,modules/*.so}`（与引擎的 `<exe>/modules` 加载约定一致）。

## 5. 编译设计

| 命令 | 作用 |
|---|---|
| `make build` | 编译 Go（`CGO_ENABLED=0`，`-ldflags -X main.version`）+ 组装 `dist/zcloud-<ver>/`；自动收集媒体产物（找不到时给提示，不失败） |
| `make build-media` | 单独调 `scripts/build-media.sh` 收集媒体产物到 `dist/zcloud-<ver>/media` |
| `make package` | 打 `dist/zcloud-<ver>.tar.gz`（不含真实配置） |
| `make deploy HOST=root@x.x.x.x` | 上传发布包并远端切换 + 健康检查 + 失败回滚 |
| `make test` / `make vet` / `make clean` | 测试 / 静态检查 / 清 `dist/` |

`dist/zcloud-<ver>/` 布局：

```
bin/zcloud
media/bin/zmedia-fusion
media/bin/{libzms,libznet,libzbase}.so
media/bin/modules/libzms_{webrtc,storage,webapi,http_play}.so
web/...（含 js/ 与 vendor/hls.min.js）
conf/zcloud.toml.example、conf/zms.ini.example
deploy/zcloud.service、deploy/remote-install.sh
VERSION
```

## 6. 远程部署与配置结构

- 远端目录 `/opt/zcloud/`（`deploy/remote-install.sh` 维护）：

```
/opt/zcloud/
├─ bin/zcloud                 Go 二进制
├─ media/bin/{...,modules}    media-fusion 及模块
├─ web/                       静态页面
├─ conf/zcloud.toml           真实配置（首次从模板生成，升级保留）
├─ conf/runtime_zms.ini       每次启动由 zcloud 重新生成
├─ data/record/fmp4/...       云端录像（升级保留）
└─ logs/{zcloud,zmedia-fusion}.log
```

- systemd：`deploy/zcloud.service`（`Restart=always`，`WorkingDirectory=/opt/zcloud`，`ExecStart=/opt/zcloud/bin/zcloud serve -c /opt/zcloud/conf/zcloud.toml`，`KillMode=control-group` 保证子进程一起停）。
- 上线步骤（服务器维护者执行）：
  1. 首次：编辑 `/opt/zcloud/conf/zcloud.toml`（`auth.secret`、`server.public_url`、`media.public_ip`）。
  2. 签发 token：`/opt/zcloud/bin/zcloud token -c /opt/zcloud/conf/zcloud.toml --role viewer --sub <name> --ttl 24h`；设备 long-lived：`--role device --sub <deviceId> --ttl never`。
  3. 安全组/防火墙：TCP 8089；UDP 3478、50000–51200。
  4. 设备端只需把 `signaling.url` 指向 `ws(s)://<域名/IP>:8089/ws`、`signaling.token` 填设备 token（可选 `signaling.app` 设为设备唯一名）。
- `scripts/deploy.sh`：`HOST=root@<ip> [SSH_PORT=22]` 环境变量指定目标，不上传/不内置任何凭据；远端 `remote-install.sh` 解包到 staging → 保留旧 `conf/data/logs` → 停服务 → 切换 → 启服务 → 20s 内轮询 `/api/health` 要求 `"ok":true`，失败自动回滚 `/opt/zcloud.prev`。

## 7. 页面设计（web/）

原生 ES Modules，无构建步骤，所有请求同源：`/api/*`、`/ws`、`/index/api/*`、`/zcs_server/*`。令牌存 `localStorage`（`zcloud.token`），支持 `?token=` 一次性注入。页面按 C 端观看体验设计（参考 `docs/zcloud_c.html` 视觉稿，纯本地 CSS + 内联 SVG 图标，无外部 CDN/字体，可离线部署）：深色影音舞台 + 单一 16:9 画面 + 底部悬浮玻璃控制条 + 侧边抽屉（移动端为底部抽屉）。

- **顶栏**：设备选择器（按 `deviceId` 聚合 `/api/streams` + `viewer.list`，显示在线状态）、状态胶囊（实时中/回放中/已离线/连接中/未连接，点击展开网络诊断：传输方式、信令状态、码率、分辨率/帧率、端到端 RTT）、画质切换（流畅 `sub` / 高清 `main`，设备无该路流时提示并保持原画质）、画中画、设置抽屉入口。
- **实时预览（live.js）**：`viewer.subscribe(app,stream,aiDetect)` → 等 `state=pushing` → WHEP POST（`Authorization: Bearer`）建 `RTCPeerConnection`，`Location` 作为资源 URL 以便 DELETE；失败按 1.5s×5 重试；`ai.detect` 在 canvas 上按 `object-fit: contain` 映射绘制检测框（1.5s 无更新自动消失，右上角 AI 框开关）；`getStats` 每秒回调 `onStats`（码率/帧率/分辨率/丢包/RTT）；`stream.state` 变化联动（停推自动断流，重新推流自动重连 WHEP）；切换/停止发 `viewer.unsubscribe` + DELETE WHEP；信令重连后自动重新订阅恢复；设备离线（`online=false` 持续 5s）显示离线遮罩与“重新连接”。
- **画面工具**：时间戳 + 本地录屏计时（`MediaRecorder`，结束后下载 webm/mp4）；声音开关（默认静音自动播放）；截图（当前画面 → PNG 下载 + 闪光反馈）；本地录屏；全屏；画中画（`requestPictureInPicture`）。
- **云台（control.js 通道 `ptz`）**：画面左下角可折叠云台面板：方向/归位/变倍/预置位（门口/玄关/走廊），经 `control.request` 下发，设备未实现时提示“设备暂不支持”。
- **对讲（通道 `talk`）**：底部中央“按住对讲”按钮，按下发 `talk start`、松开发 `talk stop`；HTTP 页面提示需 HTTPS 授权麦克风；设备未实现时提示不支持。
- **录像回放（playback.js，回放抽屉）**：按当前设备流通道 + 日期（今天/往前 6 天，前后切换）查询 `/api/records` → 24h 时间轴（可回放蓝色、录制中红色、非 fMP4 灰色）+ 片段卡片列表（倒序、时长/大小/格式/标签）；点击 fMP4 段 → `/api/records/{id}/playlist` → `hls.js` 加载 `/zcs_server/hls/<id>/index.m3u8`（`xhrSetup` 统一加 `Authorization`）在主画面播放：回放横幅（时间 + 返回直播）、进度条（播放/暂停、点击跳转、时间）、倍速 1x/2x/4x；回放时隐藏直播叠加并静音直播；关闭抽屉或返回直播即退出回放。PS/MP4 段标记不可网页回放并给明确提示。
- **设置抽屉**：访问令牌（保存并连接 / 清除，首次访问自动打开）；AI 规则开关（人形/移动/人脸/车辆 → `control.request` 通道 `ai`，失败回滚）；高级诊断（工程师模式，默认折叠）：版本、流路径、编解码、媒体状态、信令状态 + 控制回执日志（最近 80 条，可清空）。
- 移动端：`@media` 下视频全宽、抽屉改为底部 72dvh 上滑面板、顶栏隐藏次要按钮。

## 8. 里程碑与当前状态

| 阶段 | 内容 | 状态 |
|---|---|---|
| M0 | Go 骨架、配置加载/校验、静态页、`/api/health`、反代 | ✅ 已实现并本地验证 |
| M1 | 信令全量消息 + Hub 状态机 + 统计/流表兼容接口 + 单测 | ✅ 已实现；`go test ./...` 通过；真实 C 设备客户端（zsignal_client_smoke）联调通过 |
| M2 | 媒体产物收集、子进程守护、runtime ini 生成、内嵌 TURN、fMP4 自动录制 | ✅ 代码与本地联调通过（`/api/health` 媒体 ok、`/api/turn` 与 `turn.credentials` 返回凭证、`/index/api/*` 反代正常）；待真实板端 WHIP 推流端到端验证 |
| M3 | 页面：预览（WHEP+AI+统计）、回放（列表+时间轴+HLS）、控制面板 | ✅ 已实现；浏览器端到端待真实流验证 |
| M4 | deploy.sh + systemd + 云端切换 + 回滚 | ✅ 脚本就绪；尚未部署到线上主机 |

## 9. 待办 / 需线上确认

1. 域名与 HTTPS 落地方式（zcloud 直出 TLS vs 前置 nginx 反代）——证书与域名配置在另一台服务器，部署时确定。
2. 真实设备端到端验证：设备 `signaling.url/token` 指向 zcloud 后，WHIP 推流 → 云端 fMP4 录像 → 页面 WHEP 预览/HLS 回放/控制 unsupported 回执。
3. 设备端控制插件（PTZ/对讲/AI 规则）实现排期；协议与页面槽位已就绪。
4. 线上部署时替换旧 `zeroo-media-fusion` 一体服务（旧 C 信令 + coturn 下线），数据目录与端口迁移核对。
