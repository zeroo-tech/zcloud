package signaling

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/zeroo-tech/zcloud/internal/auth"
)

// StreamState 是单路流的按需推流状态机（与 C 版 SIG_ST_* 对齐）。
type StreamState int

// 流状态枚举。
const (
	StateIdle StreamState = iota
	StateStarting
	StatePushing
	StateStopping
)

// String 返回协议里的状态字符串。
func (s StreamState) String() string {
	switch s {
	case StateStarting:
		return "starting"
	case StatePushing:
		return "pushing"
	case StateStopping:
		return "stopping"
	default:
		return "idle"
	}
}

const (
	// maxSubsPerViewer 单观看连接最多订阅的流数（与 C 版 SIG_MAX_SUBS 对齐）。
	maxSubsPerViewer = 8
	// maxDevStreams 单设备最多上报的流数（与 C 版 SIG_MAX_DEV_STREAMS 对齐）。
	maxDevStreams = 4
	// maxPendingControls 全局同时在途的控制请求上限（与 C 版对齐）。
	maxPendingControls = 64
	// reaperInterval 巡检周期（心跳超时/启动超时/空闲停推/控制超时）。
	reaperInterval = time.Second
)

// 面向 HTTP 调用方（/api/control）的错误。
var (
	ErrBadRequest     = errors.New("请求参数缺失")
	ErrDeviceOffline  = errors.New("设备离线或流不存在")
	ErrTooManyPending = errors.New("在途控制请求过多")
	ErrForbidden      = errors.New("角色无权限")
)

// RecorderHook 在流状态变化时收到通知（由 Hub 事件协程串行回调，不在全局锁内）。
// 云端录制模块据此自动启停 fMP4 录制任务，本包不依赖媒体引擎 HTTP。
type RecorderHook interface {
	StreamPushing(deviceID, app, stream string)
	StreamIdle(deviceID, app, stream string)
}

// Options 是 Hub 的运行参数。
type Options struct {
	HeartbeatSec        int
	IdleStopTimeout     time.Duration
	StartTimeout        time.Duration
	ControlTimeout      time.Duration
	MaxViewersPerStream int
	MaxConnections      int
	AIDetectEnable      bool

	// AllowedOrigins 是浏览器 WebSocket 的 Origin 白名单（形如
	// "https://cam.example.com" 或裸主机名 "cam.example.com"）。
	// 为空表示不校验（兼容开发期）；设备等非浏览器客户端不带 Origin，始终放行。
	AllowedOrigins []string
	// AllowedHosts 是握手 Host 白名单（host[:port]）。public_url 为空时，
	// buildMediaURL 只认白名单内的 Host，其他一律回落首项，防 Host 注入。
	AllowedHosts []string
	// MaxConnsPerIP 限制单 IP 的并发信令连接数（0 表示使用默认 32）。
	MaxConnsPerIP int

	// AlwaysPush 为 true 时设备上线即保持推流（不依赖观看者），用于云端连续录制；
	// 仅设备离线或推流失败（按 PushRetryDelay 退避重试）才停。观看者订阅/退订
	// 不再影响推流生命周期（"按需推流"退化为纯粹的事件视图）。
	AlwaysPush bool
	// PushRetryDelay 是 AlwaysPush 模式下推流失败/被设备停止后的重试间隔（默认 5s）。
	PushRetryDelay time.Duration

	// MediaSecret 是网关→媒体的推流凭据（auth.DeriveMediaToken 派生），
	// 写入 stream.start 的 token 字段下发给设备；设备 WHIP 推流时以 Bearer 回带。
	// 不下发给观看端：页面 WHEP 用自己的 zc1 token。
	MediaSecret string
	// PublicURL 对外基地址（如 https://cam.example.com）；为空时按握手 Host 推导。
	PublicURL string

	// TurnCredentials 签发 TURN 临时凭证；返回的 JSON 对象直接作为 turn.credentials
	// 的 payload。为空或返回错误时回 404 "turn not configured"。
	TurnCredentials func(ctx context.Context, user string) (json.RawMessage, error)

	// WhepTicket 为观看订阅签发短时播放票据（scope=whep:<app>/<stream>），
	// 随 viewer.subscribed 下发；页面用它走 WHEP，不再把长期 viewer token
	// 放进 URL。为空时不签发（过渡期仍可用 viewer token）。
	WhepTicket func(app, stream string) (string, error)

	// Recorder 可空：流推流/停止事件钩子。
	Recorder RecorderHook
}

// streamSlot 是 Hub 里一路流（app/stream）的完整状态。
type streamSlot struct {
	app    string
	stream string

	dev    *conn
	devIdx int
	video  string
	audio  string

	aiCapable bool
	state     StreamState
	aiSent    bool

	idleDeadline  time.Time
	startDeadline time.Time
	pushSince     time.Time
	retryAt       time.Time // AlwaysPush 下推流失败后的重试时刻
}

type ctrlResult struct {
	payload json.RawMessage
	err     error
}

// pendingCtrl 是一条在途控制请求：要么回给信令观看连接，要么回给 HTTP 调用方。
type pendingCtrl struct {
	id      string
	viewer  *conn // 信令来源（与 waiter 二选一）
	waiter  chan ctrlResult
	origRef string
	channel string
	created time.Time
}

type streamEvent struct {
	pushing  bool
	deviceID string
	app      string
	stream   string
}

// Hub 是信令服务核心：连接表 / 流表 / 在途控制请求全部由 mu 保护。
// 网络写走各连接的有界发送队列，临界区内不做任何阻塞 IO。
type Hub struct {
	opts    Options
	started time.Time

	mu        sync.Mutex
	conns     map[*conn]struct{}
	connsByIP map[string]int // 单 IP 并发连接计数（连接建立/关闭时维护）
	streams   map[string]*streamSlot
	pending   map[string]*pendingCtrl
	sessSeq   uint32
	stopping  bool

	events chan streamEvent
	stopCh chan struct{}
	wg     sync.WaitGroup
}

// NewHub 构造 Hub 并启动巡检与事件协程；Close 释放。
func NewHub(opts Options) *Hub {
	if opts.HeartbeatSec <= 0 {
		opts.HeartbeatSec = 15
	}
	if opts.StartTimeout <= 0 {
		opts.StartTimeout = 20 * time.Second
	}
	if opts.ControlTimeout <= 0 {
		opts.ControlTimeout = 30 * time.Second
	}
	if opts.MaxViewersPerStream <= 0 {
		opts.MaxViewersPerStream = 8
	}
	if opts.MaxConnections <= 0 {
		opts.MaxConnections = 256
	}
	if opts.MaxConnsPerIP <= 0 {
		opts.MaxConnsPerIP = 32
	}
	if opts.PushRetryDelay <= 0 {
		opts.PushRetryDelay = 5 * time.Second
	}
	h := &Hub{
		opts:      opts,
		started:   time.Now(),
		conns:     make(map[*conn]struct{}),
		connsByIP: make(map[string]int),
		streams:   make(map[string]*streamSlot),
		pending:   make(map[string]*pendingCtrl),
		events:    make(chan streamEvent, 128),
		stopCh:    make(chan struct{}),
	}
	h.wg.Add(2)
	go h.reaperLoop()
	go h.eventLoop()
	return h
}

// Close 停止 Hub 并断开全部连接。
func (h *Hub) Close() {
	h.mu.Lock()
	if h.stopping {
		h.mu.Unlock()
		return
	}
	h.stopping = true
	conns := make([]*conn, 0, len(h.conns))
	for c := range h.conns {
		c.closing = true
		conns = append(conns, c)
	}
	h.mu.Unlock()
	close(h.stopCh)
	for _, c := range conns {
		c.close()
	}
	h.wg.Wait()
}

// HandleWS 完成 WebSocket 升级并进入该连接的读写循环（阻塞到连接结束）。
// claims 是已在握手阶段校验通过的 token 载荷。
// originAllowed 校验浏览器 WS 的 Origin；设备等非浏览器客户端不带 Origin，始终放行。
func (h *Hub) originAllowed(origin string) bool {
	origin = strings.TrimSpace(origin)
	if origin == "" || len(h.opts.AllowedOrigins) == 0 {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, a := range h.opts.AllowedOrigins {
		a = strings.ToLower(strings.TrimSpace(a))
		if a == "*" || a == host || a == strings.ToLower(u.Host) {
			return true
		}
		if strings.HasPrefix(a, "*.") && strings.HasSuffix(host, a[1:]) {
			return true
		}
	}
	return false
}

func hostOnly(addr string) string {
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return addr
}

// hostAllowed 判断握手 Host（host[:port]）是否在白名单内；白名单项可写
// "host:port" 或裸 "host"。
func hostAllowed(host string, allow []string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	hostname := host
	if h, _, err := net.SplitHostPort(host); err == nil {
		hostname = h
	}
	for _, a := range allow {
		a = strings.ToLower(strings.TrimSpace(a))
		if a != "" && (a == host || a == hostname) {
			return true
		}
	}
	return false
}

func (h *Hub) HandleWS(w http.ResponseWriter, r *http.Request, claims *auth.Claims) {
	ip := hostOnly(r.RemoteAddr)
	h.mu.Lock()
	if h.stopping {
		h.mu.Unlock()
		http.Error(w, "server stopping", http.StatusServiceUnavailable)
		return
	}
	if len(h.conns) >= h.opts.MaxConnections {
		h.mu.Unlock()
		http.Error(w, "too many connections", http.StatusServiceUnavailable)
		return
	}
	if h.connsByIP[ip] >= h.opts.MaxConnsPerIP {
		h.mu.Unlock()
		slog.Warn("单 IP 信令连接超限", "ip", ip, "limit", h.opts.MaxConnsPerIP)
		http.Error(w, "too many connections from this ip", http.StatusTooManyRequests)
		return
	}
	h.mu.Unlock()

	up := websocket.Upgrader{
		ReadBufferSize:  4096,
		WriteBufferSize: 4096,
		// 页面跨域由 token + 配置的 Origin 白名单共同控制（安全文档 M2）。
		CheckOrigin: func(r *http.Request) bool {
			ok := h.originAllowed(r.Header.Get("Origin"))
			if !ok {
				slog.Warn("WS Origin 被拒", "origin", r.Header.Get("Origin"),
					"remote", r.RemoteAddr)
			}
			return ok
		},
	}
	ws, err := up.Upgrade(w, r, nil)
	if err != nil {
		slog.Warn("WS 升级失败", "remote", r.RemoteAddr, "err", err)
		return
	}
	c := newConn(h, ws)
	c.claims = claims
	c.host = r.Host
	c.scheme = "http"
	if r.TLS != nil {
		c.scheme = "https"
	}
	if p := r.Header.Get("X-Forwarded-Proto"); p == "https" {
		c.scheme = "https"
	}

	h.mu.Lock()
	if h.stopping {
		h.mu.Unlock()
		c.close()
		return
	}
	h.sessSeq++
	c.sessionID = fmt.Sprintf("sess-%08x", h.sessSeq)
	c.ip = ip
	h.conns[c] = struct{}{}
	h.connsByIP[ip]++
	sid := c.sessionID
	h.mu.Unlock()

	slog.Info("信令连接建立", "session", sid, "remote", c.remote, "role", claims.Role, "sub", claims.Sub)
	go c.writePump()
	c.readPump()
	h.removeConn(c)
}

// removeConn 在连接关闭后清理全部关联状态（设备摘流 / 观看退订 / 待决控制）。
func (h *Hub) removeConn(c *conn) {
	h.mu.Lock()
	_, ok := h.conns[c]
	if !ok {
		h.mu.Unlock()
		c.close()
		return
	}
	delete(h.conns, c)
	if c.ip != "" {
		if n := h.connsByIP[c.ip] - 1; n > 0 {
			h.connsByIP[c.ip] = n
		} else {
			delete(h.connsByIP, c.ip)
		}
	}
	c.closing = true

	// 清理该观看连接发起的在途控制请求。
	for id, p := range h.pending {
		if p.viewer == c {
			delete(h.pending, id)
		}
	}
	switch c.role {
	case roleDevice:
		h.detachDeviceStreams(c, true)
		slog.Info("设备离线", "deviceId", c.deviceID, "session", c.sessionID)
	case roleViewer:
		subs := make([]*subEntry, 0, len(c.subs))
		for _, sb := range c.subs {
			subs = append(subs, sb)
		}
		c.subs = make(map[string]*subEntry)
		for _, sb := range subs {
			h.p2pViewerLeft(c, sb.app, sb.stream)
			h.streamAfterViewerLeft(h.findStreamLocked(sb.app, sb.stream))
		}
	}
	h.mu.Unlock()
	c.close()
}

// dropSlow 由发送队列打满触发：异步断开慢连接。
func (h *Hub) dropSlow(c *conn) {
	h.mu.Lock()
	if _, ok := h.conns[c]; ok && !c.closing {
		c.closing = true
		slog.Warn("信令连接出站队列已满，断开慢客户端", "session", c.sessionID, "remote", c.remote)
	}
	h.mu.Unlock()
	c.close()
}

// reaperLoop 每秒巡检：控制超时、设备心跳超时、启动超时、空闲停推。
func (h *Hub) reaperLoop() {
	defer h.wg.Done()
	t := time.NewTicker(reaperInterval)
	defer t.Stop()
	for {
		select {
		case <-h.stopCh:
			return
		case <-t.C:
			h.reap(time.Now())
		}
	}
}

func (h *Hub) reap(now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stopping {
		return
	}
	hbTimeout := time.Duration(h.opts.HeartbeatSec) * 3 * time.Second

	for id, p := range h.pending {
		if now.Sub(p.created) > h.opts.ControlTimeout {
			if p.waiter != nil {
				p.waiter <- ctrlResult{err: context.DeadlineExceeded}
			} else if p.viewer != nil {
				h.sendError(p.viewer, p.origRef, 504, "control timeout")
			}
			delete(h.pending, id)
		}
	}

	for c := range h.conns {
		if c.role == roleDevice && !c.closing && now.Sub(c.lastSeen) > hbTimeout {
			slog.Warn("设备心跳超时，断开", "deviceId", c.deviceID, "session", c.sessionID)
			c.closing = true
			c.close()
		}
	}

	for _, st := range h.streams {
		watchers := h.countWatchersLocked(st.app, st.stream)
		if (st.state == StateStarting || st.state == StatePushing) &&
			!st.idleDeadline.IsZero() && !now.Before(st.idleDeadline) && watchers == 0 &&
			!h.opts.AlwaysPush {
			h.streamSendStop(st)
		} else if st.state == StateStarting && !st.startDeadline.IsZero() &&
			!now.Before(st.startDeadline) {
			st.state = StateIdle
			st.startDeadline = time.Time{}
			h.notifyStreamState(st, "stopped", "start timeout")
			h.emitEvent(streamEvent{pushing: false, deviceID: st.deviceID(), app: st.app, stream: st.stream})
			if h.opts.AlwaysPush && st.dev != nil {
				st.retryAt = now.Add(h.opts.PushRetryDelay)
			}
			slog.Warn("推流启动超时", "app", st.app, "stream", st.stream)
		} else if h.opts.AlwaysPush && st.state == StateIdle && st.dev != nil &&
			!st.retryAt.IsZero() && !now.Before(st.retryAt) {
			h.streamSendStart(st)
		}
	}
}

// eventLoop 串行回调录制钩子，避免在 Hub 锁内做 IO。
func (h *Hub) eventLoop() {
	defer h.wg.Done()
	for {
		select {
		case <-h.stopCh:
			return
		case ev := <-h.events:
			if h.opts.Recorder == nil {
				continue
			}
			if ev.pushing {
				h.opts.Recorder.StreamPushing(ev.deviceID, ev.app, ev.stream)
			} else {
				h.opts.Recorder.StreamIdle(ev.deviceID, ev.app, ev.stream)
			}
		}
	}
}

func (h *Hub) emitEvent(ev streamEvent) {
	if h.opts.Recorder == nil {
		return
	}
	select {
	case h.events <- ev:
	default:
		slog.Warn("录制事件队列已满，丢弃", "app", ev.app, "stream", ev.stream)
	}
}

// ── 发送辅助 ──────────────────────────────────────────────────────────────

func (h *Hub) send(c *conn, typ, id, ref string, payload any) {
	if c == nil {
		return
	}
	data, err := EncodeMessage(typ, id, ref, payload)
	if err != nil {
		slog.Error("信令消息编码失败", "type", typ, "err", err)
		return
	}
	c.enqueue(data)
}

func (h *Hub) sendError(c *conn, ref string, code int, message string) {
	h.send(c, TypeError, "", ref, errorPayload(code, message, ref))
}

// buildMediaURL 拼 WHIP/WHEP 地址。public_url 配置了就直接用（推荐，生产必配）；
// 为空时用该连接握手的 Host 推导，但仅在 AllowedHosts 白名单内，否则回落到
// 白名单第一项——防止伪造 Host 把设备/观看端的媒体地址指到别处。
func (h *Hub) buildMediaURL(c *conn, whep bool, app, stream string) string {
	base := strings.TrimRight(h.opts.PublicURL, "/")
	if base == "" {
		scheme := "http"
		host := "127.0.0.1"
		if c != nil {
			if c.scheme != "" {
				scheme = c.scheme
			}
			if c.host != "" {
				host = c.host
			}
		}
		if len(h.opts.AllowedHosts) > 0 && !hostAllowed(host, h.opts.AllowedHosts) {
			slog.Warn("握手 Host 不在白名单，媒体地址回落到白名单首项",
				"host", host, "fallback", h.opts.AllowedHosts[0])
			host = h.opts.AllowedHosts[0]
		}
		base = scheme + "://" + host
	}
	kind := "whip"
	if whep {
		kind = "whep"
	}
	return fmt.Sprintf("%s/index/api/%s?app=%s&stream=%s", base, kind,
		url.QueryEscape(app), url.QueryEscape(stream))
}

// ── 流表查询/维护 ─────────────────────────────────────────────────────────

func (h *Hub) findStreamLocked(app, stream string) *streamSlot {
	return h.streams[subKey(app, stream)]
}

func (h *Hub) findOrCreateStreamLocked(app, stream string) *streamSlot {
	if st := h.findStreamLocked(app, stream); st != nil {
		return st
	}
	st := &streamSlot{app: app, stream: stream, video: "h264", audio: "opus", devIdx: -1}
	h.streams[subKey(app, stream)] = st
	return st
}

func (st *streamSlot) deviceID() string {
	if st.dev != nil {
		return st.dev.deviceID
	}
	return ""
}

// connFindSub 取观看连接对某路流的订阅。
func connFindSub(c *conn, app, stream string) *subEntry {
	if c == nil || c.role != roleViewer {
		return nil
	}
	return c.subs[subKey(app, stream)]
}

func (h *Hub) countWatchersLocked(app, stream string) int {
	n := 0
	for c := range h.conns {
		if connFindSub(c, app, stream) != nil {
			n++
		}
	}
	return n
}

func (h *Hub) countAIViewersLocked(app, stream string) int {
	n := 0
	for c := range h.conns {
		if sb := connFindSub(c, app, stream); sb != nil && sb.ai {
			n++
		}
	}
	return n
}

// notifyStreamState 向订阅了该流的观看者推送 stream.state。
func (h *Hub) notifyStreamState(st *streamSlot, state, errMsg string) {
	if st == nil {
		return
	}
	type payload struct {
		App    string `json:"app"`
		Stream string `json:"stream"`
		State  string `json:"state"`
		Error  string `json:"error,omitempty"`
	}
	p := payload{App: st.app, Stream: st.stream, State: state, Error: errMsg}
	for c := range h.conns {
		if connFindSub(c, st.app, st.stream) != nil {
			h.send(c, TypeStreamState, "", "", p)
		}
	}
}

// shouldKeepPushingLocked 判断流是否应保持推流：有人在看，或开启常驻推流（连续录制）。
func (h *Hub) shouldKeepPushingLocked(st *streamSlot) bool {
	if st == nil {
		return false
	}
	if h.opts.AlwaysPush {
		return true
	}
	return h.countWatchersLocked(st.app, st.stream) > 0
}

// streamSendStart 向设备下发推流指令（watchers 0→1、设备重连恢复或常驻推流）。
func (h *Hub) streamSendStart(st *streamSlot) {
	if st == nil || st.dev == nil {
		return
	}
	whipURL := h.buildMediaURL(st.dev, false, st.app, st.stream)
	ai := h.opts.AIDetectEnable && h.countAIViewersLocked(st.app, st.stream) > 0
	reason := "viewer"
	if h.countWatchersLocked(st.app, st.stream) == 0 && h.opts.AlwaysPush {
		reason = "record"
	}
	type payload struct {
		Stream   string `json:"stream"`
		Reason   string `json:"reason"`
		WhipURL  string `json:"whipUrl"`
		Token    string `json:"token,omitempty"`
		AIDetect bool   `json:"aiDetect"`
	}
	h.send(st.dev, TypeStreamStart, "", "", payload{
		Stream: st.stream, Reason: reason, WhipURL: whipURL,
		Token: h.opts.MediaSecret, AIDetect: ai,
	})
	st.state = StateStarting
	st.startDeadline = time.Now().Add(h.opts.StartTimeout)
	st.idleDeadline = time.Time{}
	st.retryAt = time.Time{}
	slog.Info("下发推流指令", "app", st.app, "stream", st.stream, "reason", reason,
		"ai", ai, "device", st.dev.deviceID)
}

// streamSendStop 向设备下发停推指令。
func (h *Hub) streamSendStop(st *streamSlot) {
	if st == nil || st.dev == nil {
		return
	}
	h.send(st.dev, TypeStreamStop, "", "", struct {
		Stream string `json:"stream"`
		Reason string `json:"reason"`
	}{Stream: st.stream, Reason: "idle"})
	st.state = StateStopping
	st.idleDeadline = time.Time{}
	st.startDeadline = time.Time{}
	st.retryAt = time.Time{}
	slog.Info("下发空闲停推", "app", st.app, "stream", st.stream)
}

// streamSyncAI 同步设备侧检测框开关：有 AI 订阅者且设备支持才开启。
func (h *Hub) streamSyncAI(st *streamSlot) {
	if st == nil || st.dev == nil {
		return
	}
	want := h.opts.AIDetectEnable && st.aiCapable && h.countAIViewersLocked(st.app, st.stream) > 0
	if st.aiSent == want {
		return
	}
	st.aiSent = want
	h.send(st.dev, TypeAISubscribe, "", "", struct {
		Stream  string `json:"stream"`
		Enabled bool   `json:"enabled"`
	}{Stream: st.stream, Enabled: want})
}

// detachDeviceStreams 设备下线时摘流：清空绑定并通知观看者与录制钩子。
func (h *Hub) detachDeviceStreams(dev *conn, notify bool) {
	for _, st := range h.streams {
		if st.dev != dev {
			continue
		}
		st.dev = nil
		st.devIdx = -1
		wasPushing := st.state == StatePushing
		st.state = StateIdle
		st.idleDeadline = time.Time{}
		st.startDeadline = time.Time{}
		st.retryAt = time.Time{}
		st.aiSent = false
		if notify {
			h.notifyStreamState(st, "stopped", "device offline")
		}
		if wasPushing {
			h.emitEvent(streamEvent{pushing: false, deviceID: dev.deviceID, app: st.app, stream: st.stream})
		}
	}
	if notify {
		h.p2pNotifyDeviceOffline(dev)
	}
}

// streamAfterViewerLeft 观看者离开后：watchers 归零则安排空闲停推。
func (h *Hub) streamAfterViewerLeft(st *streamSlot) {
	if st == nil {
		return
	}
	h.streamSyncAI(st)
	if h.opts.AlwaysPush {
		return
	}
	watchers := h.countWatchersLocked(st.app, st.stream)
	if watchers == 0 && (st.state == StateStarting || st.state == StatePushing) {
		st.idleDeadline = time.Now().Add(h.opts.IdleStopTimeout)
	}
}

// ── 对外查询（/api/*、/index/api/signaling/*）────────────────────────────

// Stats 是信令服务统计快照。
type Stats struct {
	Enabled     bool  `json:"enabled"`
	UptimeMs    int64 `json:"uptimeMs"`
	Connections int   `json:"connections"`
	Devices     int   `json:"devices"`
	Viewers     int   `json:"viewers"`
	Streams     int   `json:"streams"`
	Pushing     int   `json:"pushing"`
}

// Snapshot 返回统计快照。
func (h *Hub) Snapshot() Stats {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := Stats{Enabled: true, UptimeMs: time.Since(h.started).Milliseconds()}
	for c := range h.conns {
		s.Connections++
		switch c.role {
		case roleDevice:
			s.Devices++
		case roleViewer:
			s.Viewers++
		}
	}
	for _, st := range h.streams {
		s.Streams++
		if st.state == StatePushing {
			s.Pushing++
		}
	}
	return s
}

// Codecs 编码信息。
type Codecs struct {
	Video string `json:"video"`
	Audio string `json:"audio"`
}

// AIInfo AI 能力信息。
type AIInfo struct {
	Detect bool `json:"detect"`
}

// StreamInfo 是流目录条目（stream.list 元素结构，与 C 版逐字段一致，附加 watchers）。
type StreamInfo struct {
	App      string `json:"app"`
	Stream   string `json:"stream"`
	DeviceID string `json:"deviceId"`
	State    string `json:"state"`
	Pushing  bool   `json:"pushing"`
	P2P      bool   `json:"p2p"`
	Codecs   Codecs `json:"codecs"`
	AI       AIInfo `json:"ai"`
	Watchers int    `json:"watchers"`
}

// Streams 返回当前流目录快照。
func (h *Hub) Streams() []StreamInfo {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.streamListLocked()
}

func (h *Hub) streamListLocked() []StreamInfo {
	list := make([]StreamInfo, 0, len(h.streams))
	for _, st := range h.streams {
		list = append(list, StreamInfo{
			App:      st.app,
			Stream:   st.stream,
			DeviceID: st.deviceID(),
			State:    st.state.String(),
			Pushing:  st.state == StatePushing,
			P2P:      st.dev != nil && st.dev.p2pCapable,
			Codecs:   Codecs{Video: st.video, Audio: st.audio},
			AI:       AIInfo{Detect: h.opts.AIDetectEnable && st.aiCapable},
			Watchers: h.countWatchersLocked(st.app, st.stream),
		})
	}
	return list
}

// streamListPayload 生成 stream.list 的 payload：{"streams":[...]}。
func (h *Hub) streamListPayload() json.RawMessage {
	raw, _ := json.Marshal(struct {
		Streams []StreamInfo `json:"streams"`
	}{Streams: h.streamListLocked()})
	return raw
}

// StreamsJSON 供 /index/api/signaling/streams 兼容接口使用。
func (h *Hub) StreamsJSON() []byte {
	return StreamsEnvelope(h.Streams())
}

// StatsJSON 供 /index/api/signaling/stats 兼容接口使用。
func (h *Hub) StatsJSON() []byte {
	raw, _ := json.Marshal(struct {
		Code int   `json:"code"`
		Data Stats `json:"data"`
	}{Code: 0, Data: h.Snapshot()})
	return raw
}

// StreamsEnvelope 把流列表包成 {"code":0,"data":{"streams":[...]}}。
func StreamsEnvelope(list []StreamInfo) []byte {
	if list == nil {
		list = []StreamInfo{}
	}
	raw, _ := json.Marshal(struct {
		Code int `json:"code"`
		Data struct {
			Streams []StreamInfo `json:"streams"`
		} `json:"data"`
	}{Code: 0, Data: struct {
		Streams []StreamInfo `json:"streams"`
	}{Streams: list}})
	return raw
}

// Control 通过 HTTP API 发一条控制请求并等待设备应答（等价 WS control.request）。
func (h *Hub) Control(ctx context.Context, app, stream, channel string, inner json.RawMessage) (json.RawMessage, error) {
	if channel == "" {
		return nil, ErrBadRequest
	}
	if len(inner) == 0 || string(inner) == "null" {
		inner = json.RawMessage("{}")
	}
	h.mu.Lock()
	if h.stopping {
		h.mu.Unlock()
		return nil, errors.New("服务正在停止")
	}
	st := h.findStreamLocked(app, stream)
	if st == nil || st.dev == nil {
		h.mu.Unlock()
		return nil, ErrDeviceOffline
	}
	if len(h.pending) >= maxPendingControls {
		h.mu.Unlock()
		return nil, ErrTooManyPending
	}
	id := newID()
	p := &pendingCtrl{
		id:      id,
		waiter:  make(chan ctrlResult, 1),
		channel: channel,
		created: time.Now(),
	}
	h.pending[id] = p
	h.send(st.dev, TypeControlReq, id, "", struct {
		Channel string          `json:"channel"`
		Payload json.RawMessage `json:"payload"`
		App     string          `json:"app"`
		Stream  string          `json:"stream"`
	}{Channel: channel, Payload: inner, App: st.app, Stream: st.stream})
	h.mu.Unlock()

	select {
	case res := <-p.waiter:
		return res.payload, res.err
	case <-ctx.Done():
		h.mu.Lock()
		delete(h.pending, id)
		h.mu.Unlock()
		return nil, ctx.Err()
	}
}
