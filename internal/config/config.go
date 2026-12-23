// Package config 加载 zcloud.toml：唯一配置源。
//
// 设计约定：
//   - 文件里缺失的键取程序默认值，未知键直接报错（防止拼错静默生效）。
//   - 媒体引擎（zeroo-media-fusion）的运行时 ini 不手写，由本配置生成
//     （见 internal/media/inigen.go）。
//   - 相对路径按进程工作目录解析（systemd 的 WorkingDirectory 即部署根）。
package config

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
)

// Config 是 zcloud 的完整配置树，与 zcloud.toml 一一对应。
type Config struct {
	Server    ServerConfig    `toml:"server"`
	Log       LogConfig       `toml:"log"`
	Auth      AuthConfig      `toml:"auth"`
	Signaling SignalingConfig `toml:"signaling"`
	Media     MediaConfig     `toml:"media"`
	Record    RecordConfig    `toml:"record"`
}

// ServerConfig 对外 HTTP/HTTPS 服务配置。
type ServerConfig struct {
	// Listen 监听地址，默认 "0.0.0.0:80"（裸跑直连）；上 Nginx 后改 "0.0.0.0:8081"。
	Listen string `toml:"listen"`
	// PublicURL 对外访问基地址（例如 https://cam.example.com 或 http://1.2.3.4）。
	// 用于拼 whip/whep 地址；留空则按 WS 握手请求的 Host 推导（适合单机直连）。
	PublicURL string `toml:"public_url"`
	// TLSCert/TLSKey 非空时直接由 Go 提供 TLS（也可交给前置 nginx 反代，二者择一）。
	TLSCert string `toml:"tls_cert"`
	TLSKey  string `toml:"tls_key"`
	// WebDir 静态页面目录。
	WebDir string `toml:"web_dir"`
}

// LogConfig 进程日志。
type LogConfig struct {
	// File 为空时输出到 stderr（systemd journal）。
	File  string `toml:"file"`
	Level string `toml:"level"`
}

// AuthConfig 鉴权配置。token 采用 HMAC-SHA256 签名，格式见 internal/auth。
type AuthConfig struct {
	// Secret 签名密钥，必填且不少于 16 字节。
	Secret string `toml:"secret"`
	// TokenTTL 仅作为 CLI 签发 token 的默认有效期。
	TokenTTL string `toml:"token_ttl"`
}

// SignalingConfig 信令 Hub 行为参数（与 C 版 signaling_server.c 对齐）。
type SignalingConfig struct {
	Path                string `toml:"path"`
	HeartbeatSec        int    `toml:"heartbeat_sec"`
	IdleStopTimeoutSec  int    `toml:"idle_stop_timeout_sec"`
	StartTimeoutSec     int    `toml:"start_timeout_sec"`
	MaxViewersPerStream int    `toml:"max_viewers_per_stream"`
	MaxConnections      int    `toml:"max_connections"`
	ControlTimeoutSec   int    `toml:"control_timeout_sec"`
	AIDetectEnable      bool   `toml:"ai_detect_enable"`
	// AllowedOrigins 浏览器 WS 的 Origin 白名单；空 = 不校验（开发期）。
	AllowedOrigins []string `toml:"allowed_origins"`
	// MaxConnsPerIP 单 IP 并发信令连接上限；0 = 默认 32。
	MaxConnsPerIP int `toml:"max_conns_per_ip"`
	// AllowedHosts 握手 Host 白名单；public_url 为空时媒体地址只认这些 Host。
	AllowedHosts []string `toml:"allowed_hosts"`
}

// MediaConfig 媒体引擎（zmedia-fusion 子进程）配置。
type MediaConfig struct {
	// Enabled=false 时不拉起子进程，直接连 http_addr 上已运行的引擎。
	Enabled bool   `toml:"enabled"`
	Bin     string `toml:"bin"`
	// Config 生成的运行时 ini 路径。
	Config string `toml:"config"`
	// Template 可选：编译期模板文件（zms.ini.example），生成 ini 前读入；
	// 为空时使用内建模板。模板里 `{{key}}` 占位符会被配置值替换。
	Template string `toml:"template"`
	LogFile  string `toml:"log_file"`
	// HTTPAddr 子进程 HTTP 监听地址（默认 0.0.0.0:8080），同时是 Go 反代目标；
	// 监听 0.0.0.0 时内部连接自动归一为 127.0.0.1（见 DialAddr）。
	HTTPAddr string `toml:"http_addr"`
	// APISecret 写入媒体引擎 [api] secret；留空则只允许回环访问（默认安全）。
	// 注意：设备 WHIP 推流用的网关凭据由 auth.secret 派生（auth.DeriveMediaToken），
	// 与该字段无关，无需也不应把 api_secret 下发给设备/页面。
	APISecret string `toml:"api_secret"`
	// PublicIP 媒体面对外公告 IP；留空时从 Server.PublicURL 推导，再空则回退 127.0.0.1。
	PublicIP      string `toml:"public_ip"`
	RTSPPort      int    `toml:"rtsp_port"`
	RTMPPort      int    `toml:"rtmp_port"`
	PollerThreads int    `toml:"poller_threads"`
	LogLevel      string `toml:"log_level"`

	WebRTC WebRTCConfig `toml:"webrtc"`
	Turn   TurnConfig   `toml:"turn"`
}

// WebRTCConfig 内嵌 WebRTC（WHIP/WHEP + ICE）参数。
type WebRTCConfig struct {
	Enable      bool `toml:"enable"`
	PortMin     int  `toml:"port_min"`
	PortMax     int  `toml:"port_max"`
	MaxSessions int  `toml:"max_sessions"`
}

// TurnConfig 内嵌 TURN（替代 coturn）参数。
type TurnConfig struct {
	Enable       bool   `toml:"enable"`
	Port         int    `toml:"port"`
	RelayPortMin int    `toml:"relay_port_min"`
	RelayPortMax int    `toml:"relay_port_max"`
	Realm        string `toml:"realm"`
	// Secret 临时凭证 HMAC 密钥（空=每次生成随机值写入 runtime ini）。
	Secret string `toml:"secret"`
	// Users 静态 TURN 账号（user:pass 逗号分隔），用于兼容旧板端/客户端写死的
	// turn_user/turn_pass；临时凭证（turn.credentials）仍走 secret 机制。
	Users          string `toml:"users"`
	MaxAllocations int    `toml:"max_allocations"`
	// MaxAllocationsPerIP 单个源 IP 允许的 TURN 分配数（默认 32）。同一 NAT 下
	// 设备 + 多个观看者会共用出口 IP，过小会 508 Insufficient Capacity。
	MaxAllocationsPerIP int `toml:"max_allocations_per_ip"`
	AllocationTTLSec    int `toml:"allocation_lifetime_sec"`
}

// RecordConfig 云端录制（存储模块）策略。
type RecordConfig struct {
	// Auto=true 时设备流上线后自动为该通道启动录制，离线后停止。
	Auto bool `toml:"auto"`
	// AlwaysOn=true 且 Auto=true 时，设备上线即保持推流并持续录制（不依赖是否有人
	// 观看预览）；false 则仅在有人订阅预览时按需推流并顺带录制。
	AlwaysOn bool `toml:"always_on"`
	// Dir 录像根目录。
	Dir string `toml:"dir"`
	// CapacityGB 录像容量上限（0=不限，仅按保留期回收）。
	CapacityGB uint64 `toml:"capacity_gb"`
	// RetentionDays 保留天数（0=不按时间回收）。
	RetentionDays int `toml:"retention_days"`
	// SlotMaxSecond 单个 fMP4 分片目录的最长时长（秒）。默认 600（10 分钟）。
	SlotMaxSecond int `toml:"slot_max_second"`
	// DefaultFormat 默认录制格式：fmp4（网页回放）| mp4 | ps。
	DefaultFormat string `toml:"default_format"`
}

// Default 返回默认配置；Load 会先铺默认值再覆盖文件内容。
func Default() Config {
	return Config{
		Server: ServerConfig{
			Listen: "0.0.0.0:80",
			WebDir: "./web",
		},
		Log: LogConfig{
			Level: "info",
		},
		Auth: AuthConfig{
			TokenTTL: "24h",
		},
		Signaling: SignalingConfig{
			Path:                "/ws",
			HeartbeatSec:        15,
			IdleStopTimeoutSec:  15,
			StartTimeoutSec:     20,
			MaxViewersPerStream: 8,
			MaxConnections:      256,
			ControlTimeoutSec:   30,
			AIDetectEnable:      true,
		},
		Media: MediaConfig{
			Enabled:       true,
			Bin:           "./media/bin/zmedia-fusion",
			Config:        "./conf/runtime_zms.ini",
			LogFile:       "./logs/zmedia-fusion.log",
			HTTPAddr:      "0.0.0.0:8080",
			RTSPPort:      0,
			RTMPPort:      0,
			PollerThreads: 4,
			LogLevel:      "info",
			WebRTC: WebRTCConfig{
				Enable:      true,
				PortMin:     50000,
				PortMax:     50999,
				MaxSessions: 16,
			},
			Turn: TurnConfig{
				Enable:              true,
				Port:                3478,
				RelayPortMin:        51000,
				RelayPortMax:        51999,
				Realm:               "zeroo",
				MaxAllocations:      64,
				MaxAllocationsPerIP: 32,
				AllocationTTLSec:    600,
			},
		},
		Record: RecordConfig{
			Auto:          true,
			AlwaysOn:      true,
			Dir:           "./data/record",
			CapacityGB:    30,
			RetentionDays: 3,
			SlotMaxSecond: 600,
			DefaultFormat: "fmp4",
		},
	}
}

// Load 读取并校验配置文件。
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取配置失败: %w", err)
	}
	cfg := Default()
	dec := toml.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("解析配置 %s 失败: %w", path, err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("配置校验失败: %w", err)
	}
	return &cfg, nil
}

// Validate 做跨字段校验，尽早暴露部署错误。
func (c *Config) Validate() error {
	var errs []error
	add := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf(format, args...))
	}
	if strings.TrimSpace(c.Server.Listen) == "" {
		add("server.listen 不能为空")
	}
	if (c.Server.TLSCert == "") != (c.Server.TLSKey == "") {
		add("server.tls_cert 与 server.tls_key 必须同时配置")
	}
	if c.Server.PublicURL == "" {
		// 留空合法：按握手 Host 推导；仅提示性检查。
	} else if !strings.HasPrefix(c.Server.PublicURL, "http://") &&
		!strings.HasPrefix(c.Server.PublicURL, "https://") {
		add("server.public_url 必须带 http:// 或 https:// 前缀")
	}
	if len(c.Auth.Secret) < 16 {
		add("auth.secret 必填且不少于 16 字节（HMAC 签名密钥）")
	}
	if _, err := time.ParseDuration(c.Auth.TokenTTL); err != nil {
		add("auth.token_ttl 不是合法时长: %v", err)
	}
	switch c.Log.Level {
	case "debug", "info", "warn", "error":
	default:
		add("log.level 只能是 debug|info|warn|error")
	}
	if c.Signaling.Path == "" || !strings.HasPrefix(c.Signaling.Path, "/") {
		add("signaling.path 必须以 / 开头")
	}
	if c.Signaling.HeartbeatSec <= 0 {
		add("signaling.heartbeat_sec 必须 > 0")
	}
	if c.Signaling.IdleStopTimeoutSec < 0 {
		add("signaling.idle_stop_timeout_sec 不能为负")
	}
	if c.Signaling.StartTimeoutSec <= 0 {
		add("signaling.start_timeout_sec 必须 > 0")
	}
	if c.Signaling.MaxViewersPerStream <= 0 {
		add("signaling.max_viewers_per_stream 必须 > 0")
	}
	if c.Signaling.MaxConnections <= 0 {
		add("signaling.max_connections 必须 > 0")
	}
	if c.Signaling.ControlTimeoutSec <= 0 {
		add("signaling.control_timeout_sec 必须 > 0")
	}
	if c.Media.Enabled {
		if c.Media.Bin == "" {
			add("media.bin 不能为空")
		}
		if c.Media.Config == "" {
			add("media.config 不能为空")
		}
	}
	if c.Media.HTTPAddr == "" {
		add("media.http_addr 不能为空")
	}
	if c.Media.WebRTC.PortMin > c.Media.WebRTC.PortMax || c.Media.WebRTC.PortMin < 1024 {
		add("media.webrtc.port_min/port_max 范围非法")
	}
	if c.Media.Turn.Enable && c.Media.Turn.RelayPortMin > c.Media.Turn.RelayPortMax {
		add("media.turn.relay_port_min/relay_port_max 范围非法")
	}
	if c.Media.Turn.Enable && c.Media.Turn.MaxAllocationsPerIP <= 0 {
		add("media.turn.max_allocations_per_ip 必须 > 0")
	}
	switch c.Record.DefaultFormat {
	case "fmp4", "mp4", "ps":
	default:
		add("record.default_format 只能是 fmp4|mp4|ps")
	}
	if c.Record.Dir == "" {
		add("record.dir 不能为空")
	}
	if c.Record.RetentionDays < 0 {
		add("record.retention_days 不能为负")
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

// PublicHost 从 PublicURL 提取主机名（不含端口），供媒体面公告 IP/域名使用。
func (c *Config) PublicHost() string {
	u := strings.TrimPrefix(strings.TrimPrefix(c.Server.PublicURL, "https://"), "http://")
	if u == "" {
		return ""
	}
	if i := strings.IndexAny(u, "/:"); i >= 0 {
		return u[:i]
	}
	return u
}

// MediaPublicIP 决定媒体面对外公告地址：media.public_ip > public_url 主机 > 127.0.0.1。
func (c *Config) MediaPublicIP() string {
	if c.Media.PublicIP != "" {
		return c.Media.PublicIP
	}
	if h := c.PublicHost(); h != "" {
		return h
	}
	return "127.0.0.1"
}

// DialAddr 把配置中的监听地址归一为可连接的目标地址：
// 监听通配地址（0.0.0.0 / [::] / 空 host）在部分平台不可直接连接，统一回退 127.0.0.1。
func DialAddr(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	switch host {
	case "", "0.0.0.0", "::":
		return net.JoinHostPort("127.0.0.1", port)
	}
	return addr
}
