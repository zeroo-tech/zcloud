package media

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"text/template"

	"github.com/zeroo-tech/zcloud/internal/config"
)

// runtimeINITemplate 是 zmedia-fusion 的运行配置模板（由 zcloud.toml 生成）。
// 键名与 zeroo-media-fusion 的 config.c / zcs_settings.c 对应；改这里务必同步
// conf/zms.ini.example（仅供阅读的示例）。
const runtimeINITemplate = `# ═══════════════════════════════════════════════════════════════════════════
# 本文件由 zcloud 根据 zcloud.toml 自动生成，请勿手改（重启 zcloud 即覆盖）。
# 媒体引擎：zmedia-fusion（内嵌 WebRTC/WHIP/WHEP + TURN + 云端 fMP4 录制）
# 信令由 Go 服务 zcloud 承担，C 信令模块关闭。
# ═══════════════════════════════════════════════════════════════════════════

[mode]
mode = media-storage-all
server_id = cloud

[server]
bind = {{.BindHost}}
public_ip = {{.PublicIP}}
log_level = {{.LogLevel}}
poller_threads = {{.PollerThreads}}

[ports]
rtsp = {{.RTSPPort}}
rtmp = {{.RTMPPort}}
http = {{.HTTPPort}}

[api]
secret = {{.APISecret}}

[protocol]
enable_rtmp = 0
enable_rtsp = 0
enable_hls = 0
enable_hls_fmp4 = 0
enable_audio = 1
handshake_timeout_sec = 10
idle_timeout_sec = 60

[hls]
seg_dur = 2
seg_num = 3

[record]
app = vod
playback_app = playback
root = {{.RecordDir}}

[webrtc]
enable = {{.WebRTCEnable}}
# WebRTC UDP 必须对外收流（HTTP 只绑回环），否则远端 ICE 打不通（媒体无流）。
bind = 0.0.0.0
port_min = {{.WebRTCPortMin}}
port_max = {{.WebRTCPortMax}}
max_sessions = {{.WebRTCMaxSessions}}
advertise_host = {{.PublicIP}}

[turn]
enable = {{.TurnEnable}}
bind = 0.0.0.0
port = {{.TurnPort}}
external_ip = {{.PublicIP}}
relay_port_min = {{.TurnRelayMin}}
relay_port_max = {{.TurnRelayMax}}
realm = {{.TurnRealm}}
secret = {{.TurnSecret}}
users = {{.TurnUsers}}
max_allocations = {{.TurnMaxAlloc}}
max_allocations_per_ip = {{.TurnMaxAllocPerIP}}
allocation_lifetime = {{.TurnAllocLifetime}}
nonce_ttl = 600
peer_deny_private = 0

[storage]
enable = 1
dir = {{.RecordDir}}
capacity_gb = {{.RecordCapacityGB}}
retention_days = {{.RecordRetentionDays}}
slot_max_second = {{.RecordSlotMaxSecond}}
default_format = {{.RecordFormat}}
source = inproc

[db]
auto_resume = 1

[plugins]
recorder = auto
webrtc = auto
`

type iniData struct {
	BindHost            string
	PublicIP            string
	LogLevel            string
	PollerThreads       int
	RTSPPort            int
	RTMPPort            int
	HTTPPort            int
	APISecret           string
	RecordDir           string
	WebRTCEnable        int
	WebRTCPortMin       int
	WebRTCPortMax       int
	WebRTCMaxSessions   int
	TurnEnable          int
	TurnPort            int
	TurnRelayMin        int
	TurnRelayMax        int
	TurnRealm           string
	TurnSecret          string
	TurnUsers           string
	TurnMaxAlloc        int
	TurnMaxAllocPerIP   int
	TurnAllocLifetime   int
	RecordCapacityGB    uint64
	RecordRetentionDays int
	RecordSlotMaxSecond int
	RecordFormat        string
}

var runtimeINITmpl = template.Must(template.New("runtime_zms.ini").Parse(runtimeINITemplate))

// BuildRuntimeINI 由 zcloud 配置生成 zmedia-fusion 运行时 ini 内容。
// TURN 临时凭证依赖 [turn] secret：未配置时生成随机密钥（写入生成文件的
// secret 字段，凭证签发与校验都在同一进程内完成，不依赖外部配置）。
func BuildRuntimeINI(cfg *config.Config) ([]byte, error) {
	recordDir := cfg.Record.Dir
	if abs, err := filepath.Abs(recordDir); err == nil {
		recordDir = abs
	}
	host, portStr, err := net.SplitHostPort(cfg.Media.HTTPAddr)
	if err != nil {
		return nil, fmt.Errorf("media.http_addr 非法（应为 host:port）: %w", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		return nil, fmt.Errorf("media.http_addr 端口非法: %q", portStr)
	}
	if host == "" {
		host = "127.0.0.1"
	}

	turnSecret := cfg.Media.Turn.Secret
	if turnSecret == "" {
		var b [24]byte
		if _, err := rand.Read(b[:]); err != nil {
			return nil, err
		}
		turnSecret = hex.EncodeToString(b[:])
	}

	boolInt := func(v bool) int {
		if v {
			return 1
		}
		return 0
	}
	d := iniData{
		BindHost:            host,
		PublicIP:            cfg.MediaPublicIP(),
		LogLevel:            cfg.Media.LogLevel,
		PollerThreads:       cfg.Media.PollerThreads,
		RTSPPort:            cfg.Media.RTSPPort,
		RTMPPort:            cfg.Media.RTMPPort,
		HTTPPort:            port,
		APISecret:           cfg.Media.APISecret,
		RecordDir:           recordDir,
		WebRTCEnable:        boolInt(cfg.Media.WebRTC.Enable),
		WebRTCPortMin:       cfg.Media.WebRTC.PortMin,
		WebRTCPortMax:       cfg.Media.WebRTC.PortMax,
		WebRTCMaxSessions:   cfg.Media.WebRTC.MaxSessions,
		TurnEnable:          boolInt(cfg.Media.Turn.Enable),
		TurnPort:            cfg.Media.Turn.Port,
		TurnRelayMin:        cfg.Media.Turn.RelayPortMin,
		TurnRelayMax:        cfg.Media.Turn.RelayPortMax,
		TurnRealm:           cfg.Media.Turn.Realm,
		TurnSecret:          turnSecret,
		TurnUsers:           cfg.Media.Turn.Users,
		TurnMaxAlloc:        cfg.Media.Turn.MaxAllocations,
		TurnMaxAllocPerIP:   cfg.Media.Turn.MaxAllocationsPerIP,
		TurnAllocLifetime:   cfg.Media.Turn.AllocationTTLSec,
		RecordCapacityGB:    cfg.Record.CapacityGB,
		RecordRetentionDays: cfg.Record.RetentionDays,
		RecordSlotMaxSecond: cfg.Record.SlotMaxSecond,
		RecordFormat:        cfg.Record.DefaultFormat,
	}
	var buf bytes.Buffer
	if err := runtimeINITmpl.Execute(&buf, d); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// WriteRuntimeINI 原子写出运行时 ini（先写临时文件再 rename），并确保录像目录存在。
func WriteRuntimeINI(cfg *config.Config) error {
	content, err := BuildRuntimeINI(cfg)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.Record.Dir, 0o755); err != nil {
		return fmt.Errorf("创建录像目录失败: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(cfg.Media.Config), 0o755); err != nil {
		return fmt.Errorf("创建配置目录失败: %w", err)
	}
	tmp := cfg.Media.Config + ".tmp"
	if err := os.WriteFile(tmp, content, 0o640); err != nil {
		return err
	}
	return os.Rename(tmp, cfg.Media.Config)
}
