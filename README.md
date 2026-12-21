# zcloud

zeroo 云端一体服务：**Go 信令（zsignal v1）** + **内嵌媒体引擎（zeroo-media-fusion，替代 coturn）** + **Web 页面（预览 / 回放 / 控制）**。

完整设计见 zdesign 文档仓库：[`zcloud/01-平台设计.md`](../zdesign/zcloud/01-平台设计.md)（信令协议、ABI、安全基线等同仓 `contracts/`、`security/`）。

## 快速开始

```bash
# 1) 构建发布目录 dist/zcloud-<ver>/（自动从 ../zeroo-media-fusion 收集媒体产物）
make build

# 2) 本地试跑
cp conf/zcloud.toml.example conf/zcloud.toml   # 修改 auth.secret、server.public_url、media.public_ip
./dist/zcloud-<ver>/bin/zcloud check -c conf/zcloud.toml
./dist/zcloud-<ver>/bin/zcloud serve -c conf/zcloud.toml

# 3) 签发 token（角色：device / viewer / admin）
./bin/zcloud token -c conf/zcloud.toml --role viewer --sub alice --ttl 24h
./bin/zcloud token -c conf/zcloud.toml --role device --sub door-1 --ttl never
```

浏览器打开 `http://<host>:8089/`，粘贴 token 即可看到设备流列表、实时预览、录像回放与设备控制面板。

## 部署

```bash
make package                                   # 打 dist/zcloud-<ver>.tar.gz（不含真实配置）
HOST=root@<server> make deploy                 # 上传 → /opt/zcloud 切换 → 健康检查 → 失败回滚
```

远端目录 `/opt/zcloud/`，systemd unit 见 `deploy/zcloud.service`。端口/防火墙：TCP 8089；UDP 3478、50000–51200。

## 目录

- `cmd/zcloud` 入口（serve / token / check / version）
- `internal/signaling` 信令 Hub（协议与 `zeroo-media-fusion/libs/zsignal` 完全对齐）
- `internal/media` 媒体引擎子进程守护、配置生成、HTTP 客户端、自动录制
- `internal/api`、`internal/httpx` 页面 API 与统一入口（鉴权 / 反代 / 静态页）
- `internal/auth` HMAC token、`internal/config` TOML 配置
- `web/` 页面（原生 ES Modules，无构建步骤；`vendor/hls.min.js` 为 hls.js 1.5.20）
- `conf/` 配置模板；`scripts/` 构建与部署脚本；`deploy/` systemd 与远端安装脚本
