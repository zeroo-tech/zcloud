> **归档说明（2026-12-21）**：本文是 C 版信令服务端（`zeroo-media-fusion/modules/signaling`）的原始设计稿。
> 该服务端已从 `zeroo-media-fusion` 删除，云端信令由本仓库 Go 实现（`internal/signaling`，见 `docs/design.md`）；
> 设备端客户端 `libs/zsignal` 仍保留在 `zeroo-media-fusion`。协议消息定义以 `libs/zsignal/include/zsignal/proto.h` 与 `internal/signaling/proto.go` 为准。

# zeroo 信令系统设计与实施计划

> 状态：草案（Phase 0 设计定稿前评审）
> 目标读者：云端 / 板端 / 中台开发
> 关联：`docs/zeroo-media-fusion并发模型契约.md`

## 1. 背景与目标

### 1.1 现状

- 云端（`zero-mini/cloud`）：`coturn` + Node.js 信令（`/ws`，JSON：`join/offer/answer/candidate/leave/ping`，房间 = 1 master + N viewer，浏览器与设备直连 P2P）；`/record/*` 接收设备上传录像；`viewer.html` 观看页面。
- 板端（`zero-mini`）：KVS WebRTC SDK + WS 信令客户端，以 master 身份接收浏览器 offer 并直连出流；AI 检测框走 WebRTC SCTP DataChannel（`detect`）。
- 已具备（`zeroo-media-fusion`）：WHIP/WHEP HTTP 端点、ICE（lite/client）、DTLS-SRTP（mbedtls）、内嵌 STUN/TURN 服务端 + `/index/api/turn/credentials`、WebRTC 客户端推拉（`client_start` kind=whip/whep）、录制/回放、动态模块机制。
- 板端新框架（`zeroo-smart-device`）：`device_adapter` + `IProtocolPlugin`；当前推流仍是 `RtpPushPlugin`（RTP-PS），下一步去掉。

### 1.2 目标

1. 用自研 C 栈（znet/zice/mbedtls/media-fusion）替换云端信令服务器与板端信令客户端，统一语言与协议规则。
2. 协议标准对齐：媒体面用标准 WHIP/WHEP + ICE/TURN + DTLS-SRTP + SDP；控制面用统一的零自定义协议（WebSocket JSON）。
3. 信令服务端做成 media-fusion 内置模块；TURN 可继续用 coturn，也可切 media-fusion 内嵌 TURN（标准协议 + `/index/api/turn/credentials`，客户端无感）。
4. 信令客户端是一份共享 C 库，宿主通过接口注入媒体能力：
   - 板端：调板端流媒体接口；
   - 中台（zeroo-web-server）：调协议插件接口。
5. 按需推流：板端常驻信令连接，**有人看才推流**，无人观看超时自动停推；P2P 不考虑，但预留扩展。
6. AI 检测框能力保留，可开可关，不二次编码视频。
7. 控制类能力（对讲、云台、AI、机器人）统一消息信封，先预留接口与消息定义，后续实现不推翻重来。

### 1.3 非目标（本轮明确不做）

- 不兼容旧 Node.js 信令协议与旧 `viewer.html`，页面按新协议重写。
- 不做浏览器与设备 P2P 直连（后续如需要，在协议中预留 `transport:"p2p"` 扩展位）。
- **板端不走 RTP-PS 本地回路**：自研 SoC 流水线编码帧经 `MediaSource` 同进程进入 media-fusion（`zms_live_ingest_input_*`），由 media-fusion 直接 WHIP 推云。RTP-PS 仅作为 media-fusion 对**外部 IPC / GB28181 设备**的接入协议保留，不用于本机内部。（替代原“不做 RTP-PS 推流”的笼统说法。）
- 不在本轮实现对讲/云台/机器人业务，只定接口和消息信封。

### 1.4 验收标准

- 替换云端信令服务（Node.js → media-fusion signaling 模块）后：板端推流到云端、页面可看、可录制回放。
- 替换板端信令客户端（KVS 客户端 → 共享 C 信令客户端）后：同样可推流、可看。
- 替换 TURN（coturn ↔ media-fusion 内嵌 TURN）后：两端无需改代码，仅改配置/凭证接口。
- 按需推流：无观看者时不推流；首个观看者进入后自动推流；最后一个观看者离开且超过空闲超时后停推。
- AI 检测框：可开关；开启时页面叠加显示；无观看订阅时不转发。

## 2. 总体架构

```
┌───────────────────── 板端 zeroo-smart-device ─────────────────────┐
│ 采集/编码/OSD/YOLO ──► 媒体源 ──► media-fusion(客户端/本地引擎)      │
│                                  │  WHIP push（有人看才推）           │
│ 设备业务 ──► zsignal client ─────┼──► WS 控制信令（注册/心跳/按需/事件）│
└──────────────────────────────────┼──────────────────────────────────┘
                                   ▼
┌───────────────────── 云端 media-fusion ───────────────────────────┐
│  modules/signaling  ── 设备注册、流目录、观看订阅、按需推流调度、事件转发 │
│  媒体分发/录制/回放  ◄── WHIP 推入   WHEP 拉出 ──► 浏览器页面(新)     │
│  STUN/TURN（内嵌或 coturn）  /index/api/turn/credentials            │
└──────────────────────────────────▲──────────────────────────────────┘
                                   │ WS + WHEP + detect 事件
┌───────────────────── 中台 zeroo-web-server ────────────────────────┐
│ 业务/设备管理 ──► 协议插件 ──► zsignal client（同一份库，换 ops 实现） │
└─────────────────────────────────────────────────────────────────────┘
```

### 2.1 协议分层

| 层 | 协议 | 说明 |
|---|---|---|
| 媒体协商 | WHIP（推）/ WHEP（拉） | HTTP POST SDP，标准端点：`/index/api/whip`、`/index/api/whep` |
| 媒体传输 | ICE / STUN / TURN / DTLS-SRTP / RTP | 标准，媒体引擎实现；TURN 可换 |
| 控制信令 | WebSocket JSON（`/ws`） | 设备注册、流目录、观看订阅、按需推流、检测事件、控制指令、TURN 凭证 |
| 录制回放 | HTTP（media-fusion 存储模块） | 云端媒体引擎录制，页面通过 HTTP 回放 |
| 鉴权 | Token（设备/观看者）+ TURN 临时凭证 | 服务端统一校验，权限按角色/流隔离 |

## 3. 模块与代码落位

| 模块 | 位置 | 职责 |
|---|---|---|
| JSON 基础库 | `libs/zjson`（in-tree cJSON） | 服务端/客户端共用 JSON 解析与生成 |
| 信令协议与客户端 | `libs/zsignal`（C，依赖 zbase/znet/zjson） | 消息编解码、WS 客户端、重连/心跳、设备端状态机、`media_ops` 接口 |
| 信令服务端模块 | `modules/signaling`（media-fusion 动态模块） | WS 服务、设备/流/观看者注册表、按需推流调度、事件转发、HTTP 查询接口 |
| TURN | `closed/webrtc`（已有）或 coturn | 标准 STUN/TURN；凭证统一 `/index/api/turn/credentials` |
| 媒体引擎 | media-fusion 核心/webrtc 模块（已有） | WHIP/WHEP、ICE、DTLS-SRTP、录制/回放 |
| 板端适配 | `zeroo-smart-device`：新增 `zsignal` 接入 + 媒体 ops 实现 | `MediaSource` 同进程 `zms_live_ingest_input_*` 入 media-fusion；`push_start/push_stop` 调 `zms_webrtc_client_launch("whip",…)/client_stop`；无 RTP-PS 回路；检测上报走 `zsignal` |
| 中台适配 | `zeroo-web-server`：协议插件实现 ops | 用同一 `zsignal` 库连接云端，不感知传输细节 |
| 页面 | 新观看页（重写） | WS 订阅 + WHEP 播放 + `ai.detect` 画框 + 回放 |

### 3.1 信令模块配置（草案，`[signaling]`）

```ini
[signaling]
enable = 1
token = <共享鉴权密钥>
device_token = <设备侧密钥，可空则用 token>
viewer_token = <观看侧密钥，可空则用 token>
idle_stop_timeout = 15       ; 秒，无观看者后停推延迟
start_timeout = 20           ; 秒，推流启动超时
heartbeat_sec = 15
max_viewers = 8
ai_detect_enable = 1         ; 服务端检测事件总开关
```

### 3.2 共享客户端接口（草案）

```c
/* libs/zsignal/include/zsignal/zsignal.h */
typedef struct zsig_media_ops {
    void *user;
    /* 收到 stream.start：启动 WHIP 推流到 whip_url（板端调流媒体引擎/协议插件） */
    int (*push_start)(void *user, const char *app, const char *stream,
                      const char *whip_url, const char *token);
    int (*push_stop)(void *user, const char *app, const char *stream);
    /* 收到 control.request：交给本地设备业务（对讲/云台/机器人） */
    int (*control)(void *user, const char *channel, const char *payload_json);
} zsig_media_ops;

typedef struct zsig_client_config {
    const char *url;          /* ws://host:port/ws */
    const char *token;
    const char *device_id;
    const char *app;
    const char *streams[4];   /* 可多个流 */
    int stream_count;
    const char *caps_json;    /* 可选能力声明 */
} zsig_client_config;

zsig_client *zsig_client_create(const zsig_client_config *cfg,
                                const zsig_media_ops *ops);
int  zsig_client_start(zsig_client *c);
void zsig_client_stop(zsig_client *c);
void zsig_client_destroy(zsig_client *c);
/* 检测框上行（设备侧业务调用，内部限频/仅在服务端订阅时发送） */
int  zsig_client_send_detect(zsig_client *c, const char *stream,
                             const char *detect_json);
int  zsig_client_send_control_response(zsig_client *c, const char *ref,
                                       const char *channel, const char *payload_json);
```

## 4. 信令协议设计（v1 草案）

### 4.1 传输与封装

- 传输：WebSocket（文本帧），路径 `/ws`（配置可改）。
- 鉴权：握手时 `?token=` 或 `Authorization: Bearer`；服务端校验后根据 hello 判定角色。
- 信封：

```json
{ "v": 1, "type": "stream.start", "id": "srv-123", "ref": null, "ts": 1797400000000,
  "payload": { } }
```

- `v` 协议版本；`type` 消息类型；`id` 发送方消息 ID；`ref` 响应对应的请求 ID；`ts` 毫秒时间戳。
- 单帧上限 256KB；错误统一 `{"type":"error","payload":{"code":400,"message":"...","ref":"..."}}`。

### 4.2 消息清单

**设备侧（device ↔ server）**

| type | 方向 | payload | 说明 |
|---|---|---|---|
| `device.hello` | c→s | `deviceId, app, streams:[{stream, codecs:{video,audio}, ai:{detect}}], caps:{whip:true, detect:["signaling"], talk:false, ptz:false}, version` | 上线注册 |
| `device.welcome` | s→c | `sessionId, heartbeatSec, serverTime, whip:{url?}` | 注册成功 |
| `heartbeat` / `heartbeat.ack` | 双向 | `{}` | 应用层心跳（另配合 WS ping） |
| `stream.start` | s→c | `stream, reason:"viewer", whipUrl, token?, aiDetect:bool` | 按需启动 WHIP 推流 |
| `stream.stop` | s→c | `stream, reason:"idle"\|"shutdown"` | 停止推流 |
| `stream.started` / `stream.stopped` | c→s | `stream, ok, error?` | 推流启动/停止确认 |
| `ai.detect` | c→s | `stream, pts_ms, w, h, objs:[{cls,s,x,y,bw,bh}], transport:"signaling"` | 检测框上行（字段对齐 KVS `detect` 通道） |
| `control.request` | s→c | `channel:"ptz"\|"talk"\|"robot"\|"ai"\|..., payload:{...}` | 控制指令下发（预留） |
| `control.response` | c→s | `ref, channel, payload` | 控制响应（预留） |
| `control.event` | c→s | `channel, payload` | 设备主动事件（预留） |

**观看侧（viewer ↔ server）**

| type | 方向 | payload | 说明 |
|---|---|---|---|
| `viewer.hello` | c→s | `{}` | 观看者身份声明 |
| `viewer.list` → `stream.list` | c→s / s→c | `streams:[{app, stream, deviceId, state, pushing, codecs, ai:{detect}}]` | 流目录与状态 |
| `viewer.subscribe` → `viewer.subscribed` | c→s / s→c | 请求：`app, stream, aiDetect?`；响应：`app, stream, state, whepUrl, token?` | 订阅观看；首个订阅触发按需推流 |
| `stream.state` | s→c | `app, stream, state:"idle"\|"starting"\|"pushing"\|"stopped"` | 流状态变化推送 |
| `viewer.unsubscribe` | c→s | `app, stream` | 取消订阅（WS 断开也视为取消） |
| `ai.subscribe` / `ai.unsubscribe` | c→s | `app, stream, enabled:bool` | 开关检测框订阅（可并入 subscribe，独立消息便于运行中切换） |
| `ai.detect` | s→c | `app, stream, pts_ms, w, h, objs:[{cls,s,x,y,bw,bh}]` | 检测框下行（仅转发给订阅者） |
| `turn.credentials` | c→s / s→c | 请求：`{}`；响应：`username, password, realm, ttl, expiresAt` | TURN 临时凭证（与 HTTP 接口同源） |
| `record.list` / `record.playUrl` | c→s / s→c | `app, stream, date?` / `url, expiresAt?` | 录制回放（Phase 5，复用存储模块） |
| `control.request` | c→s | `channel, payload` | 观看者下发控制（服务端校验权限并路由到设备） |
| `ping` / `pong` | 双向 | `t` | 兼容旧客户端习惯（WS ping 之外的业务 ping） |

### 4.3 典型时序（按需推流 + 观看 + 检测）

```
设备上线:  device.hello ──►  device.welcome
观看者进入: viewer.subscribe(app,stream,aiDetect=true)
           服务端: watchers++，若流 idle → stream.start(stream, whipUrl, aiDetect=true)
设备:      WHIP POST /index/api/whip ──► 云端 media-fusion
           stream.started
服务端:    stream.state(pushing) ──► viewer
页面:      WHEP POST /index/api/whep ──► 云端 media-fusion（播放）
设备:      ai.detect（仅当有订阅）──► 服务端 ──► ai.detect ──► viewer
观看者离开: viewer.unsubscribe / WS close → watchers--
           watchers==0 → 启动 idle_stop_timeout 定时器 → stream.stop
设备:      停止 WHIP 推流 → stream.stopped
```

### 4.4 服务端状态模型

- `device`：`deviceId → {ws, app, streams, lastSeen, caps}`；心跳超时断开并清理。
- `stream`：`app/stream → {deviceId, state, watchers, aiSubscribers, pushStartedAt, idleTimer}`；状态 `idle | starting | pushing | stopping`。
- `viewer`：`ws → {subscriptions:Set<app/stream>, aiSubs:Set}`；WS 关闭自动取消订阅并重算 watchers。
- 推流启动失败/超时：`stream.start` 发出后 `start_timeout` 内未收到 `stream.started` 或媒体源未上线，向观看者发 `stream.state(stopped)` 并可在有限次数内重试。
- 云端媒体引擎侧可提供 WHEP 会话事件作为兜底：若某流长时间无 WHEP 会话而仍有 watcher，触发停推检查。

## 5. 按需推流设计

1. 设备常驻一条 WS 信令连接（心跳 15s，重连指数退避），不推流时仅信令流量。
2. 观看订阅计数由服务端维护（`viewer.subscribe` / `viewer.unsubscribe` / WS 断开）。
3. watchers 从 0→1：立即下发 `stream.start`（携带云端 WHIP URL 与 token，设备也可用本地配置的 URL 兜底）。
4. watchers 从 1→0：启动 `idle_stop_timeout`（默认 15s，可配），到期下发 `stream.stop`。
5. 设备推流失败或断线：上报 `stream.started{ok:false}`；服务端向观看者推送错误状态并清理 watcher 会话；设备重连后重新 `device.hello`。
6. 扩展位：`stream.start` 中预留 `transport`（默认 `"whip"`），后续如需 P2P/其他推流方式可扩展而不改消息骨架。

## 6. AI 检测框通道（KVS 做法与我们的选择）

### 6.1 KVS 怎么做

- 浏览器在 SDP offer 中 `pc.createDataChannel('detect', {ordered:true})` 创建数据通道。
- 设备侧 KVS WebRTC SDK 在 `peerConnectionOnDataChannel` 收到通道后，将 `DetectionResult` 组装成紧凑 JSON 通过 `dataChannelSend` 发送（文本帧）：
  `{"pts_ms":123,"w":1280,"h":720,"objs":[{"cls":0,"s":0.91,"x":0.1,"y":0.2,"bw":0.3,"bh":0.4}]}`
- 浏览器 `dc.onmessage` 解析并在 canvas 上画框；设备配置 `enable_datachannel` / `send_detections` 控制开关。
- 本质：依赖 WebRTC SCTP DataChannel，不经过信令服务器，不二次编码视频。

### 6.2 我们的现状与选择

- media-fusion 当前**没有实现 SCTP/DataChannel**（SDP 仅保留 `m=application` 占位），补齐 SCTP/DCEP 成本较高。
- 第一阶段选择：**复用统一控制信令通道（同一条 WS 连接）承载检测事件**，消息类型 `ai.detect`，payload 字段与 KVS 完全对齐（`pts_ms,w,h,objs[{cls,s,x,y,bw,bh}]`，外层加 `app/stream`）。
  - 设备 → 云端 signaling 模块 → 仅转发给订阅了 `ai.detect` 的观看者。
  - 不经过媒体流，不二次编码，不影响 WHIP/WHEP 媒体面。
  - 延迟在百毫秒级，页面按 `pts_ms` 对齐视频帧做叠加，满足目标框显示需求。
- 可开可关（三层）：
  1. 设备配置：`ai.send_detections`（现有 `ipc_mini.json` 字段沿用）；
  2. 服务端配置：`[signaling] ai_detect_enable` 总开关；
  3. 会话订阅：观看者 `viewer.subscribe` 的 `aiDetect` 或 `ai.subscribe`，无人订阅时服务端不转发、并可通知设备暂停发送。
- 限频：设备侧沿用节流（默认 200ms/次），服务端可按会话限速、丢弃过期帧。
- 演进预留：`ai.detect` 的 `transport` 字段与 `device.hello.caps.detect` 列表声明支持的传输方式（当前 `["signaling"]`，未来可加 `"datachannel"`、`"sei"`）；媒体引擎后续补齐 DataChannel 或 SEI 嵌入时，只换传输，不改 payload schema 与页面画框逻辑。

## 7. 录制回放与 TURN 凭证

- **录制**：板端 WHIP 推流到云端 media-fusion 后，由云端媒体引擎直接录制（fMP4/HLS/MP4），设备不再做 `/record` 上传。
- **回放**：页面通过 media-fusion 存储模块既有回放 HTTP 接口（或信令 `record.list/record.playUrl` 返回带 token 的 URL）播放。
- **TURN 凭证**：统一 `GET /index/api/turn/credentials`（已实现）；信令通道预留 `turn.credentials` 消息，内部复用同一签发逻辑。TURN 服务端可配置为 coturn 或 media-fusion 内嵌 TURN。

## 8. 控制指令预留（对讲/云台/AI/机器人）

- 统一信封：`control.request / control.response / control.event`，字段 `channel` + `payload`（`payload` 为 JSON 对象，按 channel 定义子协议）。
- 预留 channel：`talk`（对讲）、`ptz`（云台）、`ai`（AI 规则/开关/告警）、`robot`（机器人控制）、`custom`。
- 路由：观看者 → 服务端校验权限 → 设备；设备 → 服务端 → 订阅该流的观看者。
- 本轮只实现消息编解码与路由骨架，不实现具体业务；后续新增 channel 不改协议骨架。

## 9. 分阶段实施计划

### Phase 0：设计定稿（文档 + 头文件）

- 交付：
  - 本设计文档定稿（消息字段、错误码、状态机、鉴权规则）。
  - 头文件草案：`libs/zsignal/include/zsignal/*.h`、`modules/signaling` 配置项。
- 验收：评审通过；协议字段与页面/板端/中台三方对齐。

### Phase 1：公共基础库

- 交付：
  - `libs/zjson`（in-tree cJSON，MIT）。
  - `libs/zsignal`：消息编解码、错误码、WS 客户端封装（基于 `zms_ws_framer`/znet poller 或 znet socket）、重连/心跳、设备端状态机、`media_ops` 接口。
  - 单元测试：编解码往返、重连、心跳。
- 验收：本地单测通过；C99 编译无告警；不依赖 closed 代码（板端/中台可独立链接）。

### Phase 2：云端 signaling 模块

- 交付：
  - `modules/signaling`：WS 路由（复用 `zms_ws_handshake_accept`/framer）、鉴权、设备注册/心跳、流目录、viewer 订阅、按需推流状态机、检测事件转发、`turn.credentials`、`/index/api/signaling/stats|streams` 查询。
  - 配置 `[signaling]` 接入 config.c；模块注册与构建。
  - Python/Node 测试脚本：设备模拟客户端 + 观看者模拟客户端。
- 验收：
  - 设备上线/心跳/断线清理；viewer 订阅触发 `stream.start`；watchers 归零触发 `stream.stop`；
  - `ai.detect` 仅转发给订阅者；无订阅不转发；开关生效；
  - 服务端进程稳定，无并发契约违规（poller 线程归属检查通过）。

### Phase 3：按需推流闭环（板端 WHIP + 页面 WHEP + AI 框）

- 交付：
  - 板端：`zeroo-smart-device` 接入 `zsignal`，实现 `media_ops.push_start/push_stop`。
    - **同进程直喂（无 RTP-PS 回路）**：SoC 流水线（H.264 无 B 帧、DTS=PTS；G.711）经 `MediaSource` 抽象，直接调用 media-fusion 入站 API `zms_live_ingest_input_h264_annexb / input_g711_es / input_frame` 进入本地流（`app/stream`），不做 PS 封装、不走 UDP 回环、不另起引擎进程。
    - `push_start`：`zms_webrtc_client_launch("whip", whip_url, app, stream, token)` 启动 WHIP 客户端把本地流推到云端；`push_stop`：`zms_webrtc_client_stop(id)`。此二者为 media-fusion 已具备的运行时 C API，无需 webapi/HTTP。
    - 该形态对齐并替换原 `ipc-mini` 的 `MediaSource.subscribe → peer connection` 直喂模式（KVS 由自研 media-fusion 取代）。
  - 参考：`ipc-mini/protocol/webrtc/webrtc_media.cpp`（MediaSource 订阅后帧直接入 WebRTC，无 PS/RTP 回路）。
  - 云端：`stream.start` 返回 WHIP URL/token；viewer 页面按新协议重写（WS 订阅 + WHEP 播放 + 检测框叠加 + 回放）。
  - 录制回放页面验证（云端录制）。
- 验收：
  - 无观看者：板端不推流；页面打开后：板端开始 WHIP 推流，页面 WHEP 看到画面；关闭页面后超时自动停推；
  - AI 检测框：开关打开时页面显示目标框；关闭时无框；多观看者共享同一路推流；页面刷新/重连正常。

### Phase 4：云端替换与 TURN 切换

- 交付：
  - 云端部署替换：Node.js 信令下线，启用 media-fusion signaling 模块；`up.sh`/compose 更新。
  - TURN 切换验证：coturn 与 media-fusion 内嵌 TURN 两种配置切换；`/index/api/turn/credentials` 统一。
  - 旧 `cloud/signaling` 目录归档/移除。
- 验收：仅改部署配置，板端与页面零改动完成切换；推流/观看/回放全通。

### Phase 5：中台接入与扩展

- 交付：
  - `zeroo-web-server` 协议插件接入 `zsignal`（实现其 `media_ops`），可替代板端发起/管理推流或观看。
  - 录制回放信令消息（`record.list/playUrl`）完善。
  - 控制指令示例：先实现一个 channel（建议 `talk` 或 `ptz`）跑通预留信封。
- 验收：中台与板端使用同一 `zsignal` 库连接同一云端；控制指令端到端闭环；页面与板端无协议变更。

## 10. 风险与待确认

1. 板端本地媒体接入（已定方向）：音视频经 `MediaSource` 同进程调用 `zms_live_ingest_input_*` 进入 media-fusion，**不做 RTP-PS 回路**。待办：确定是把 media-fusion 作为库**同进程链接进** `zeroo-smart-device`（推荐，省去进程/IPC），还是以本地引擎进程 + 轻量本地通道喂帧（备选）。内存实测：media-fusion 满配（storage+webrtc+signaling+一路 720p）常驻约 **12.6MB**；板端引擎只需 media 核心 + webrtc（不装 storage），~10–13MB，40MB RAM 可行；30GB SD 卡放程序/库/录像足够。
2. 板端 WHIP 客户端栈的交叉编译（ARM32 musl / Hi3516CV610）需在构建机验证（mbedtls/zice/media-fusion 客户端部分）；与 Phase 3 的 `zms_webrtc_client_launch` 联调。
3. 云端录制存储路径/容量与回放接口沿用 media-fusion 现有存储模块，需确认页面所需接口清单。
4. 检测框同步精度：当前按 `pts_ms` 对齐；若后续要求帧级精确，可评估 SEI 或 DataChannel 传输。
5. 鉴权模型：先支持共享 token + 设备 ID；后续可扩展为签名 token（HMAC，含设备/流/角色/过期时间），协议字段预留。

## 11. 实施状态（Phase 3：板端同进程媒体引擎 · 已完成代码集成）

方向已落地：**把 media-fusion 当“库”同进程嵌入 `zeroo-smart-device`**，去掉 RTP-PS 本地回路、去掉独立 zmedia-fusion 进程。

已交付（代码）：
- `transport/media_fusion_engine.{h,cpp}`：进程内 zms 单例。`init()` 加载模块目录（`zms_module_load_dir`）→ `zms_server_create_from_ini` → `zms_server_start`（内部装配模块并注入 WebRTC 端口）。`feed_video/feed_audio` 把 ES 直接写 `zms_live_ingest_input_h264_annexb / h265_annexb / g711_es / aac_es`。`whip_start` 走 `zms_webrtc_port_get()->client_launch("whip",…)`；`whip_stop` 经 `client_stats_all` 找到 id 后 `client_stop`。
- `transport/media_fusion_feeder_plugin.{h,cpp}`：替代 `RtpPushPlugin`。`MediaSource.subscribe` → 引擎入站（无 PS/RTP/UDP）。按需模式下由信令触发 `set_active()`。
- `transport/media_fusion_bridge.{h,cpp}`：替代 `LocalEnginePushBridge`（不再走 HTTP 控制独立进程）。`stream.start` → 激活喂流 + 等关键帧 + 直接 `whip_start`；`stream.stop` → `whip_stop` + 停喂流。
- `src/app/main.cpp`：装配改为 Feeder + MediaFusionBridge；`RtpPushPlugin/RtpPushPlugin/local_engine_push` 下线（文件保留未编译）。
- `CMakeLists.txt`：不再源码编 zbase/znet/zjson/zsignal；改为链接 zeroo-media-fusion 的 arm32 构建产物——共享 `libzms/libznet/libzbase.so`（`RPATH=$ORIGIN/lib`）+ 静态 `libzsignal.a/libzjson.a`；`-static-libstdc++ -static-libgcc`，`libc` 仍动态（musl）。

构建/部署：
- 先构建媒体引擎：`zeroo-media-fusion` + `cmake/toolchains/hisilicon-arm32-musl.cmake` → `build/arm32/{bin,bin/modules,_libs}`。
- 再构建设备：`zeroo-smart-device/build.sh` → `build/zsmart-device`（ARM32 musl 动态 ELF，NEEDED: libzms/libznet/libzbase/libc）。
- 板端 `zsd/` 布局：`zsmart-device`、`lib/{libzms,libznet,libzbase}.so`、`modules/{libzms_webrtc,libzms_storage}.so`、`etc/zms.ini`（板端引擎配置：webrtc enable + ICE 指向云端 STUN/TURN；storage 录 fmp4 到 `/mnt/sd/zrec`；不跑 TURN/信令服务端）。

待板端实测确认：
1. WHIP 客户端经云端 STUN/TURN 打通 NAT（板端在公网后，需云端 TURN relay 方可被云端回连）——若云端 TURN 需鉴权需回填 `turn_user/turn_pass`。
2. `[storage] dir` 需改成板子上 SD 卡真实挂载点；确认 fmp4 落盘与回放。
3. 内存实测：板端只装 webrtc+storage 两模块，量测 RSS 是否在预算内。
4. 模块 RPATH 里残留构建机绝对路径：板端 `$ORIGIN`（指向 modules/）不含 zms 库，靠可执行文件已加载的同名 .so 复用，理论可行，需实测 dlopen 绑定。
