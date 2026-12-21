# zcloud 安全基线与流程（草案，待评审）

> 状态：**评审稿**，评审通过后再按「§5 整改计划」动手改代码/配置。
> 范围：zcloud（Go 信令 + 页面 + 反代）+ 内嵌 zeroo-media-fusion（WHIP/WHEP/ICE/DTLS-SRTP/TURN/录制）
> + 板端 zsmart-device（信令客户端 / WHIP 客户端 / 板端引擎 / 本地配置页）。
> 原则：分层设防、复用成熟原语（TLS、HMAC、DTLS-SRTP、短时票据）、边界清晰、可验证、可轮换；
> 不在密码学与协议解析上造轮子；不为了"看起来安全"上重装备（mTLS/OCSP/KMS 集群属于 P2 或暂缓）。

---

## 1. 资产、角色与信任边界

### 1.1 资产

| 资产 | 说明 | 最高敏感度 |
|---|---|---|
| 实时/回放音视频 | 摄像头画面（含隐私） | 高 |
| 设备控制通道 | 云台/对讲/重启/规则（本期仅预留通道） | 高 |
| `auth.secret` | zcloud 主密钥：签发/校验所有 `zc1` token，并派生网关推流凭据 | 极高 |
| 设备 token（`--sub <deviceId>`） | 设备接入信令与换取推流凭据 | 高 |
| 观看 token | 页面/API/WHEP 播放 | 中 |
| 网关推流凭据（`zmg1.*`） | `DeriveMediaToken(auth.secret)`，仅下发给设备，仅放行 `/index/api/whip*` | 中 |
| TURN 临时凭证 / 静态账号 | 中继分配 | 中 |
| `media.api_secret` | zcloud ↔ 媒体引擎内部密钥（可空，空=仅回环） | 中 |
| 云端录像数据 | `/opt/zcloud/data/record`（保留 3 天） | 高 |
| 设备本地配置 | `runtime_overrides.json` 含 device token、设备配置 | 高 |

### 1.2 角色

| 角色 | 凭据 | 允许做什么 |
|---|---|---|
| 设备（door-1 等） | device token（绑定 deviceId）+ 网关推流凭据 | `/ws` 设备消息、`/index/api/whip*`、`turn.credentials` |
| 观看者（页面） | viewer token | `/ws` 观看消息、`/api/*`、`/index/api/whep*`、HLS 回放、**当前也可发 `control.request`** |
| 管理员 | admin token | 以上全部 |
| 局域网用户（板端本地页面） | 当前无（配置为空即开放） | 读/改板端全套配置 |

### 1.3 信任边界（每条边界都要能回答：谁能过、凭什么、拿什么权限）

```
B1 设备 ↔ 云端信令/网关        板端(公网 NAT 后)      ←→  zcloud :8089
B2 浏览器 ↔ 云端页面/API       用户浏览器            ←→  zcloud :8089
B3 云端 ↔ 媒体引擎              zcloud 回环进程        ←→  127.0.0.1:18090
B4 设备/浏览器 ↔ 媒体面        ICE/WHIP/WHEP/TURN    ←→  UDP 3478/49152-49200/50000-60000
B5 局域网 ↔ 板端本地页面        LAN                    ←→  板端 :80
B6 板端业务 ↔ 板端媒体引擎      同进程/回环            ←→  zms 单例
```

要点：

- B1/B2/B3/B4 原则上同属「云端」；B1 与 B2 共用 8089 入口，鉴权在 `internal/httpx` 统一完成；
  B3 依赖"只绑回环"，引擎侧鉴权刻意关闭以简化（见 §4 风险 R-07）。
- **B5 是当前最薄弱边界**：板端本地页面无鉴权且会返回 device token（`GET /api/config`）。
- B4 媒体面媒体流由 DTLS-SRTP 端到端加密；信令面（8089）目前明文 HTTP/WS（待 HTTPS）。

---

## 2. 当前已具备的基线（已上线 / 已验证）

| 项 | 实现位置 | 说明 |
|---|---|---|
| 统一鉴权 | `internal/auth/token.go`、`internal/httpx/server.go` | `zc1.<base64url(payload)>.<HMAC-SHA256(secret,"zc1."+payload)>`；`Authorization: Bearer` 或 `?token=`；常量时间比较 |
| 角色与设备绑定 | `internal/signaling/handlers.go` | device token 的 `sub` 与 `device.hello.deviceId` 不一致 → 403；重复 deviceId 踢旧连接 |
| 网关推流凭据 | `auth.DeriveMediaToken`、`server.go` | 由 `auth.secret` 派生，只下发设备（`stream.start.token`），只放行 `/index/api/whip*`；不下发给观看端 |
| 观看/推流 URL 隔离 | `internal/httpx/server.go` 路由 | `/api/*`、`/index/api/*`、`/zcs_server/*` 全部要求鉴权；`/api/health` 公开且不含敏感信息；静态页无目录列举 |
| 媒体引擎隔离 | 生成 `runtime_zms.ini` | HTTP 只绑 `127.0.0.1:18090`；WebRTC UDP 绑 `0.0.0.0` 仅媒体端口段；RTSP/RTMP 关闭 |
| 媒体加密 | 引擎 WHIP/WHEP | DTLS-SRTP 强制；SDP 协商仅 H264 + G711U |
| TURN | 引擎内嵌 TURN | 临时凭证（HMAC 短时 username）经 `turn.credentials` / `/api/turn` 签发；`max_allocations`、每 IP 分配数有上限 |
| 连接/并发上限 | `hub.go` | 全局 `max_connections=256`、每流 `max_viewers`、单帧 256KB、pending 控制请求上限、控制等待超时 30s |
| 日志 | `httpx.logRequests` | 只记录 `path` 不记录 query（token 不进日志） |
| 设备在线状态 | `hub.go` | 设备心跳超时（3×heartbeat_sec）自动摘流、停录 |
| 密钥不入库 | `.gitignore` | 真实 `zcloud.toml`、`runtime_zms.ini`、`data/`、`logs/`、`dist/` 均忽略；生产配置 0600 |

---

## 3. 风险登记与现状评估

级别：**P0**=上线前必须解决；**P1**=公网暴露前/近期；**P2**=有余力再做。

### 3.1 控制面（信令 + REST）

| ID | 级别 | 问题 | 现状/位置 | 建议 |
|---|---|---|---|---|
| R-01 | P0 | 传输明文：8089 为 HTTP/WS，device token、viewer token、WHIP Bearer 均明文过网 | 生产 `public_url = http://…:8089`，TLS 域名在另一台服务器未配 | 配好域名证书后 zcloud 直出 TLS（`server.tls_cert/tls_key`）或前置反代；强制 TLS1.2+（优先 1.3）；页面与设备改 `https/wss`；上 TLS 后 `?token=` 仅保留调试用途 |
| R-02 | P0 | 设备本地页无鉴权 + 泄密（B5） | `zeroo-smart-device/src/web/config_api.cpp:120`（`user_` 空即 `return true`），`GET /api/config` 返回整份生效配置含 `signaling.token`；监听 `0.0.0.0:80` | 配置 `web.user/password`（或仅绑管理网段）；`GET /api/config` 对 `token/secret/password` 字段打码，`POST` 时空值不覆盖原值（顺带修 `runtime_overrides.json` 覆盖 token 为空的问题） |
| R-03 | P0 | 任何 viewer 都能发 `control.request` | `handlers.go:onViewerControlRequest` 只校验 `AllowsRole(viewer)` | 本期控制未实现，零成本：定义控制权限位（admin 或 token 带 `ctl` scope）；协议保持 `channel+payload` 不变，页面用 admin/带权 token |
| R-04 | P1 | 设备 token 永不过期、无吊销表 | `--ttl never`；`auth.secret` 轮换会使全部 token + 派生推流凭据同时失效 | 设备 token 短时化（7–30 天）自动续期（`device.hello` 挑战或 `token.refresh`）；云端维护 `deviceId→token 版本/吊销` 表；不建议用 mTLS 替代（ARM32 运维成本高） |
| R-05 | P1 | WHEP 使用长期 viewer token，无按流授权/短票 | `viewer.subscribed` 返回 whepUrl，浏览器带自身 token 打 `/index/api/whep` | 参考 TURN 模式：`viewer.subscribed` 附带短时播放票（HMAC，TTL 60–300s，绑定 app/stream/session），WHEP 仅认票或 viewer token；多租户时按流 ACL |
| R-06 | P1 | 无重放/幂等保护；`CheckOrigin: true` | `hub.go:228`；信封有 `id/ref/ts` 但不校验 | 控制类消息（`control.request`、`stream.start` 回执）带 `nonce`，服务端短窗（如 60s）去重并校验 `ts` 偏差；WS `Origin` 校验收敛到 `public_url` 主机 |
| R-07 | P1 | 媒体引擎内部鉴权关闭，依赖"只绑回环" | 生产 `media.api_secret = ""`，引擎 `[auth] token verify disabled`；zcloud 已支持 `api_secret` 自动携带 | 生产设随机 `media.api_secret`（zcloud 调引擎与反代自动带 `secret`），纵深防御本机其它进程 |
| R-08 | P1 | 限流粒度粗 | 仅全局连接上限与 `max_viewers`；`turn.credentials` 无频控；无 per-IP 限速 | per-IP WS 连接上限与建链速率、每 session `turn.credentials` 限频、`/api/control` 每 viewer 限频 |
| R-09 | P1 | 反代请求体无上限 | `/index/api/*`、`/zcs_server/*` 直接反代，无 `MaxBytesReader` | 反代加 `http.MaxBytesReader`（如 1MB；HLS 文件走响应侧不限） |
| R-10 | P2 | 无结构化审计事件 | 仅 info 日志（不含 token，但也不含审计字段） | 设备上线/离线、鉴权失败、订阅/退订、控制请求与结果、TURN 签发与拒绝写入独立审计日志（JSON 行，字段脱敏） |
| R-11 | P2 | `auth.secret` 轮换无灰度 | 单 secret | 支持双 secret（current/previous）验收窗口，配合 R-04 的 device 吊销表做平滑轮换 |

### 3.2 数据面（WHEP / WHIP / TURN / 媒体）

| ID | 级别 | 问题 | 现状/位置 | 建议 |
|---|---|---|---|---|
| R-12 | P0 | TURN 中继允许回打内网/元数据地址 | 生成 ini `peer_deny_private = 0`；relay 段 49152-49200 | 改 `peer_deny_private = 1`（禁回环/私网/链路本地/169.254.169.254）；relay 段保持窄范围 |
| R-13 | P0 | TURN 遗留静态账号 `zeromini:…` | 生产 `[media.turn] users` 为兼容旧板端保留 | 板端已改用 signaling 下发的 `turn.credentials` 后删掉静态 users |
| R-14 | P1 | TURN 分配/带宽无配额细分 | `max_allocations=64`、每 IP 8；无带宽限制（引擎能力待确认） | 评估引擎是否支持每分配/每会话带宽上限；至少按会话数×带宽估算并发上限 |
| R-15 | P2 | SDP/信令解析健壮性 | 引擎 C 代码解析 SDP/JSON；网关只做长度（256KB/1MB）限制 | 对 C 侧解析做一次模糊测试（SDP offer/answer、candidate、STUN/TURN 消息）；异常输入不得崩溃/越界 |
| R-16 | 已做 | 媒体加密 | 引擎 WHIP/WHEP 强制 DTLS-SRTP，视频 H264、音频 G711U | 后续可评估 AEAD SRTP 套件偏好，非必须 |
| R-17 | 已做 | 设备 WHIP 与会话回收 | 网关 `whip` 凭据独立；引擎 30s 空闲会话 reap；`max_sessions=64` | 观察是否需要在网关再做每设备 WHIP 频率限制 |

### 3.3 页面（zcloud web/）

| ID | 级别 | 问题 | 现状/位置 | 建议 |
|---|---|---|---|---|
| R-18 | P1 | 无 CSP，token 存 localStorage，`?token=` 写入 localStorage | `web/js/api.js` | 加 CSP：`default-src 'self'; connect-src 'self' ws: wss:; media-src 'self' blob:; img-src 'self' data: blob:; object-src 'none'; base-uri 'none'; frame-ancestors 'self'`；上 HTTPS 后取消 `?token=`（或仅一次性使用不落盘） |
| R-19 | P1 | viewer token 有效期过长 | 生产 720h | 默认 24h，支持续签（或页面重新输入）；配合 R-05 短票 |
| R-20 | P2 | 认证 Cookie/CSRF 评估 | 当前纯 Bearer（无 Cookie），不存在 CSRF；若未来改 Cookie 会话 | 若改 Cookie：`HttpOnly; Secure; SameSite=Strict` + 写操作 CSRF token（double-submit 或同源校验） |
| R-21 | P2 | 响应头安全 | 未见 `X-Content-Type-Options`、`Referrer-Policy`、`X-Frame-Options` | 入口统一加：`X-Content-Type-Options: nosniff`、`Referrer-Policy: no-referrer`、CSP、`frame-ancestors 'self'` |

### 3.4 运维与密钥

| ID | 级别 | 问题 | 建议 |
|---|---|---|---|
| R-22 | P1 | 密钥轮换无文档（`auth.secret` / `media.api_secret` / `turn.secret` / 设备 token） | 按 §6 的 runbook 执行并留记录；`turn.secret` 未配置时每次重启随机（短期凭证随重启失效可接受） |
| R-23 | P1 | 部署后安全检查未自动化 | `remote-install.sh` 健康检查后追加 §7 的安全冒烟项 |
| R-24 | P2 | 备份与恢复 | 定期的 `/opt/zcloud/conf/zcloud.toml` 与设备 token 台账备份（离线/权限 0600）；`data/record` 可不备份 |
| R-25 | P2 | 依赖与主机基线 | `go.sum` 锁定依赖并定期 `go vet` / 漏洞扫描；云主机 sshd 仅密钥登录、限制来源 IP；安全组只放通 8089/TCP、3478/UDP、49152-49200/UDP、50000-60000/UDP（**禁止 18090**） |

---

## 4. 推荐整改顺序

| 批次 | 内容 | 是否改板端 | 备注 |
|---|---|---|---|
| **P0-A** | R-02 板端本地页鉴权 + 配置脱敏；R-12 `peer_deny_private=1`；R-13 删静态 TURN 账号（确认板端只用动态凭证）；R-03 控制权限位；R-09 反代体量限制 | R-02 改 config_api.cpp；R-03 改 token 角色语义（需同步页面/签发） | 不改架构，风险低 |
| **P0-B** | R-01 HTTPS/WSS（等域名与证书就位）；上 TLS 后做 R-18 页面收紧 | 板端 signaling.url 改 wss、tls_verify=1 | 需要证书前置条件 |
| **P1-A** | R-07 `media.api_secret`；R-06 nonce/Origin；R-08 限流；R-05 WHEP 短票；R-19 viewer TTL | 板端无感 | |
| **P1-B** | R-04 设备 token 短时化 + 吊销表；R-22 轮换 runbook；R-23 部署冒烟 | 板端 zsignal 需支持续期/重连换 token | 改动最大，单独排期 |
| **P2** | R-10 审计、R-11 双密钥、R-15 模糊测试、R-20/R-21 页面加固、R-24/R-25 | | |

---

## 5. 新接口 / 新消息准入检查（提交前必答四问）

任何新增 WS 消息类型、HTTP 路由、媒体路径，评审时必须回答（写进提交说明或 PR 描述）：

1. **谁能调**：需要哪种角色/权限位？设备绑定如何校验？（`role` 检查点在哪一行）
2. **防重放/幂等**：状态变更类消息是否带 `nonce`，重复到达会发生什么？
3. **资源上限**：请求体/帧大小上限、频率上限、并发上限（超限返回什么错误码）？
4. **日志与脱敏**：会记录哪些字段？token/secret/SDP 凭据/签名 URL 是否已排除或打码？

配套要求：

- 每个新鉴权分支必须有至少一个**负向测试**（无 token 401、错角色 403、过期 401、绑定不符 403、超限 429/503）。
- 页面新功能：不得引入 inline script/外链脚本（配合 CSP）；不得把 token 放 URL、console.log 或 DOM。

---

## 6. 密钥与轮换 Runbook

| 密钥 | 位置 | 轮换影响 | 步骤 |
|---|---|---|---|
| `auth.secret` | `/opt/zcloud/conf/zcloud.toml`（0600） | 所有 `zc1` token 失效；网关推流凭据（派生）失效；在线设备/页面需重连重签 | 生成新值 → 逐设备签发新 device token（先用 tool 签发新 token 再滚动更新板端 `runtime_overrides.json` 与 `config.json`）→ 页面用户换新 viewer token → 更新 `auth.secret` 重启 zcloud → 观察设备/页面重连；若需平滑，先做 R-11 双 secret |
| `media.api_secret` | 同上 `[media] api_secret` | zcloud 与引擎同时读同一配置，重启即生效；外部无感知 | 设置新值 → 重启 zcloud（生成 ini 并拉起引擎） |
| `turn.secret` | 生成 ini 的 `[turn] secret` | 仅影响**未过期**的 TURN 临时凭证（TTL 内）；重启引擎会重新随机 | 无需手工：未显式配置则随引擎重启轮换；如需固定/灰度，在 `zcloud.toml` 显式配置 `[media.turn] secret` |
| TURN 静态账号 `users` | `zcloud.toml [media.turn] users` | 旧板端使用 | 完成 R-13 后清空 |
| 设备 token | 云端 `zcloud token --role device --sub <id>` 签发；板端 `runtime_overrides.json` 与 `config.json` | 单设备失效 | 重签 → 写板端（`config.json` 与 `runtime_overrides.json` 同步，后者优先级最高）→ 重启板端程序 |
| viewer token | 用户自行输入 / `zcloud token --role viewer --sub <name> --ttl …` | 单用户失效 | 重签分发 |
| TLS 证书 | `server.tls_cert/tls_key` | 全站 | 到期前 30 天续签与替换，验证 wss/https |

操作纪律：

- 任何 secret/token **不得**出现在聊天记录、提交、日志或命令行历史里；签发结果只写文件（0600）或粘贴给用户。
- 生产配置修改后先 `zcloud check -c …` 校验，再 `systemctl restart zcloud`，观察 `/api/health` 与日志。

---

## 7. 发布前安全冒烟（每次部署后执行）

```bash
# 1) 未授权必须 401
curl -s -o /dev/null -w '%{http_code}\n' http://HOST:8089/api/streams            # 期望 401
curl -s -o /dev/null -w '%{http_code}\n' -X POST http://HOST:8089/index/api/whip # 期望 401
curl -s -o /dev/null -w '%{http_code}\n' -X POST http://HOST:8089/index/api/whep # 期望 401

# 2) viewer token 不能推流（whip 仅设备凭据/admin）
curl -s -o /dev/null -w '%{http_code}\n' -X POST -H "Authorization: Bearer $VIEWER" \
  http://HOST:8089/index/api/whip                                                  # 期望 401/403

# 3) 角色不匹配：viewer token 走设备信令、device token 发控制/观看消息应 403
# 4) 健康接口不泄露敏感信息
curl -s http://HOST:8089/api/health   # 只应含 ok/version/uptime/connections 等计数

# 5) 监听面核对：18090 仅 127.0.0.1；8089 对外；WebRTC/TURN UDP 仅预期端口段
ss -lntup | grep -E '8089|18090|3478|49152|5[0-9]{4}'
```

| 检查项 | 期望 |
|---|---|
| 8089/TCP、TURN/WebRTC UDP 端口段开放，18090 仅回环 | 一致 |
| `/api/health` 无 secret/token/内网拓扑 | 一致 |
| 日志不含 `token=`、`Authorization`、`secret` | 抽查通过 |
| 板端本地页：匿名访问 `/api/config` 被拒（R-02 落地后） | 401 |
| 控制权限（R-03 落地后）：viewer 发 `control.request` 返回 403，admin 正常 | 一致 |

---

## 8. 负向测试基线（`internal/signaling/hub_test.go` 已有 + 待补）

已有：`TestRoleAndSubjectBinding`（角色/设备绑定）、`TestDuplicateDeviceKick`、`TestDeviceViewerOnDemandFlow`、`TestControlTimeout`、`TestP2PForwarding`、`TestTurnCredentials`、`TestStartTimeout`。

待补（与整改同步）：

- httpx：无 token / 错签名 / 过期 token → 401；viewer 打 whip → 拒绝；网关推流凭据打 whep/其它 API → 401；`MaxBytesReader` 超限 → 413；CSP/安全响应头存在。
- signaling：`control.request` 权限位（viewer 403 / admin 通过）；`nonce` 重放被拒；`Origin` 非白名单握手被拒；per-IP 连接/订阅超限 → 429。
- media：`turn.credentials` 频控；`peer_deny_private` 生效（中继到 127.0.0.1/172.16.0.1/169.254.169.254 被拒）。
- 板端：`config_api` 匿名 401；`GET /api/config` 中 token 字段打码；`POST` 空 token 不覆盖已有值。

---

## 9. 明确暂缓 / 不建议现在做

| 项 | 原因 |
|---|---|
| 设备 mTLS / 证书自动轮换 / OCSP | ARM32 板端运维与证书生命周期成本高；短时 device token + 吊销表（R-04）覆盖同样威胁，性价比更高 |
| KMS / Vault / 多活密钥 | 当前单机单实例、一个主密钥 + 若干 token；用 0600 配置文件 + runbook 足够，规模上来再迁移 |
| WAF / 专业 IDS | 入口只有 2 类协议；CSP、限流、鉴权失败审计 + 主机防火墙收益更大 |
| 自研信令端到端加密（应用层） | 信令上 TLS 即可；媒体已有 DTLS-SRTP，不需要再造一层 |

---

## 10. 评审待确认

- [ ] P0-A 的 5 项是否本迭代做？其中 R-03「控制权限位」有两种语义：a) 仅 `admin` 可控制；b) token 增加可选 `ctl` scope。建议 a) 简单，等对讲/PTZ 实装前再细化到 b)。
- [ ] R-04 设备 token 短时化是否接受板端 `zsignal` 增加续期逻辑（会影响一次板端发版）？
- [ ] R-05 WHEP 短票是否本期做，还是继续用 viewer token（在 HTTPS 已启用的前提下风险可接受）？
- [ ] 板端本地页：设口令（Basic Auth over HTTP 仍在局域网明文）还是仅绑管理网段/反代加 TLS？建议至少设口令 + 打码，后续看是否加 TLS。
- [ ] 是否需要独立的 `docs/security-checklist.md` 作为提交前勾选清单，还是以本文 §5/§7 为准。
