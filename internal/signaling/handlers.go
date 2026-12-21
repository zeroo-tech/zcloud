package signaling

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/zeroo-tech/zcloud/internal/auth"
)

// handleMessage 在 Hub.mu 保护下分发一条入站信令消息。
func (h *Hub) handleMessage(c *conn, m *Message) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.conns[c]; !ok || c.closing {
		return
	}
	c.lastSeen = time.Now()

	switch m.Type {
	// ── 设备侧 ──
	case TypeDeviceHello:
		h.onDeviceHello(c, m)
	case TypeDeviceWelcome:
		// 服务端→设备，忽略。
	case TypeStreamStarted:
		h.onStreamStarted(c, m)
	case TypeStreamStopped:
		h.onStreamStopped(c, m)
	case TypeAIDetect:
		h.onAIDetect(c, m)
	case TypeControlResponse:
		h.onDeviceControlResponse(c, m)
	case TypeControlEvent:
		h.onDeviceControlEvent(c, m)

	// ── 观看侧 ──
	case TypeViewerHello:
		h.onViewerHello(c, m)
	case TypeViewerList:
		h.onViewerList(c, m)
	case TypeViewerSubscribe:
		h.onViewerSubscribe(c, m)
	case TypeViewerUnsubscribe:
		h.onViewerUnsubscribe(c, m)
	case TypeAISubscribe:
		h.onAISubscribe(c, m, true)
	case TypeAIUnsubscribe:
		h.onAISubscribe(c, m, false)
	case TypeControlReq:
		if c.role == roleViewer || c.role == roleNone {
			h.onViewerControlRequest(c, m)
		} else {
			h.sendError(c, m.ID, 403, "role mismatch")
		}

	// ── P2P（见 p2p.go）──
	case TypeP2PRequest:
		h.onViewerP2PRequest(c, m)
	case TypeP2POffer:
		h.onDeviceP2POffer(c, m)
	case TypeP2PAnswer:
		h.onViewerP2PAnswer(c, m)
	case TypeP2PCandidate:
		if c.role == roleDevice {
			h.onDeviceP2PCandidate(c, m)
		} else {
			h.onViewerP2PCandidate(c, m)
		}
	case TypeP2PStop:
		h.onViewerP2PStop(c, m)
	case TypeP2PClosed:
		h.onDeviceP2PClosed(c, m)

	// ── 通用 ──
	case TypeHeartbeat:
		h.send(c, TypeHeartbeatAck, "", "", struct{}{})
	case TypeHeartbeatAck:
		// 忽略。
	case TypeTurnCreds:
		// 转调媒体引擎的 TURN 凭证接口，网络 IO 放在锁外执行。
		h.serveTurnCredentials(c, m)
	case TypePing:
		h.send(c, TypePong, "", "", m.Payload)
	case TypePong:
		// 忽略。
	default:
		slog.Debug("忽略未知信令类型", "type", m.Type, "session", c.sessionID)
	}
}

// ── 设备端 ────────────────────────────────────────────────────────────────

type deviceHelloPayload struct {
	DeviceID string `json:"deviceId"`
	App      string `json:"app"`
	Streams  []struct {
		Stream string `json:"stream"`
		Codecs struct {
			Video string `json:"video"`
			Audio string `json:"audio"`
		} `json:"codecs"`
		AI struct {
			Detect bool `json:"detect"`
		} `json:"ai"`
	} `json:"streams"`
	Version string `json:"version"`
	Caps    struct {
		P2P bool `json:"p2p"`
	} `json:"caps"`
}

func (h *Hub) onDeviceHello(c *conn, m *Message) {
	if c.role == roleViewer {
		h.sendError(c, m.ID, 403, "role mismatch")
		return
	}
	if c.claims == nil || !c.claims.AllowsRole(auth.RoleDevice) {
		h.sendError(c, m.ID, 403, "forbidden")
		return
	}
	var p deviceHelloPayload
	if len(m.Payload) > 0 {
		if err := json.Unmarshal(m.Payload, &p); err != nil {
			h.sendError(c, m.ID, 400, "bad payload")
			return
		}
	}
	if p.DeviceID == "" {
		h.sendError(c, m.ID, 400, "deviceId required")
		return
	}
	// 设备 token 绑定了 subject（签发时 --sub <deviceId>）时，禁止冒充其他设备。
	if c.claims.Sub != "" && c.claims.Sub != p.DeviceID {
		h.sendError(c, m.ID, 403, "forbidden")
		return
	}
	app := p.App
	if app == "" {
		app = "live"
	}

	// 同名设备重连：旧连接摘流并断开。
	for other := range h.conns {
		if other != c && other.role == roleDevice && other.deviceID == p.DeviceID {
			h.detachDeviceStreams(other, true)
			other.closing = true
			other.close()
		}
	}

	c.role = roleDevice
	c.deviceID = p.DeviceID
	c.app = app
	c.p2pCapable = p.Caps.P2P
	c.streams = c.streams[:0]
	c.lastSeen = time.Now()

	n := 0
	for _, s := range p.Streams {
		if s.Stream == "" || len(c.streams) >= maxDevStreams {
			continue
		}
		video, audio := s.Codecs.Video, s.Codecs.Audio
		if video == "" {
			video = "h264"
		}
		if audio == "" {
			audio = "opus"
		}
		aiCap := s.AI.Detect
		st := h.findOrCreateStreamLocked(app, s.Stream)
		if st.dev != nil && st.dev != c {
			h.detachDeviceStreams(st.dev, false)
		}
		st.dev = c
		st.devIdx = len(c.streams)
		st.video = video
		st.audio = audio
		st.aiCapable = aiCap
		if st.state != StateIdle {
			st.state = StateIdle
			st.idleDeadline = time.Time{}
			st.startDeadline = time.Time{}
		}
		st.aiSent = false
		c.streams = append(c.streams, devStream{stream: s.Stream, video: video, audio: audio, aiCapable: aiCap})
		n++
	}

	h.send(c, TypeDeviceWelcome, m.ID, "", struct {
		SessionID    string `json:"sessionId"`
		HeartbeatSec int    `json:"heartbeatSec"`
		ServerTime   int64  `json:"serverTime"`
	}{SessionID: c.sessionID, HeartbeatSec: h.opts.HeartbeatSec, ServerTime: time.Now().UnixMilli()})
	slog.Info("设备上线", "deviceId", p.DeviceID, "app", app, "streams", n, "session", c.sessionID)

	// 设备重连/重复上线：已有观看者（或开启常驻推流）的流立即恢复推流。
	for _, ds := range c.streams {
		st := h.findStreamLocked(c.app, ds.stream)
		if st != nil && st.dev == c && st.state == StateIdle &&
			h.shouldKeepPushingLocked(st) {
			h.streamSendStart(st)
		}
	}
}

// deviceFindStream 在设备连接上报的流里找流槽；stream 为空表示取第一路。
func (h *Hub) deviceFindStream(c *conn, stream string) *streamSlot {
	if c == nil || c.role != roleDevice {
		return nil
	}
	for _, ds := range c.streams {
		if stream == "" || ds.stream == stream {
			st := h.findStreamLocked(c.app, ds.stream)
			if st != nil && st.dev == c {
				return st
			}
		}
	}
	return nil
}

func (h *Hub) onStreamStarted(c *conn, m *Message) {
	stream := PayloadString(m.Payload, "stream")
	ok := PayloadBool(m.Payload, "ok", true)
	errMsg := PayloadString(m.Payload, "error")
	st := h.deviceFindStream(c, stream)
	if st == nil {
		return
	}
	st.startDeadline = time.Time{}
	st.retryAt = time.Time{}
	if ok {
		st.state = StatePushing
		st.pushSince = time.Now()
		if !h.shouldKeepPushingLocked(st) {
			st.idleDeadline = time.Now().Add(h.opts.IdleStopTimeout)
		}
		h.notifyStreamState(st, "pushing", "")
		h.emitEvent(streamEvent{pushing: true, deviceID: c.deviceID, app: st.app, stream: st.stream})
		slog.Info("流推流就绪", "app", st.app, "stream", st.stream, "device", c.deviceID)
	} else {
		st.state = StateIdle
		st.idleDeadline = time.Time{}
		if h.opts.AlwaysPush && st.dev != nil {
			st.retryAt = time.Now().Add(h.opts.PushRetryDelay)
		}
		if errMsg == "" {
			errMsg = "push_start failed"
		}
		h.notifyStreamState(st, "stopped", errMsg)
		h.emitEvent(streamEvent{pushing: false, deviceID: c.deviceID, app: st.app, stream: st.stream})
		slog.Warn("流推流启动失败", "app", st.app, "stream", st.stream, "err", errMsg)
	}
}

func (h *Hub) onStreamStopped(c *conn, m *Message) {
	stream := PayloadString(m.Payload, "stream")
	st := h.deviceFindStream(c, stream)
	if st == nil {
		return
	}
	st.state = StateIdle
	st.idleDeadline = time.Time{}
	st.startDeadline = time.Time{}
	st.aiSent = false
	h.notifyStreamState(st, "idle", "")
	slog.Info("流已停推", "app", st.app, "stream", st.stream)
	h.emitEvent(streamEvent{pushing: false, deviceID: c.deviceID, app: st.app, stream: st.stream})
	if h.countWatchersLocked(st.app, st.stream) > 0 {
		h.streamSendStart(st)
	} else if h.opts.AlwaysPush {
		st.retryAt = time.Now().Add(h.opts.PushRetryDelay)
	}
}

func (h *Hub) onAIDetect(c *conn, m *Message) {
	if !h.opts.AIDetectEnable || len(m.Payload) == 0 {
		return
	}
	obj := cloneObject(m.Payload)
	if obj == nil {
		return
	}
	stream := PayloadString(m.Payload, "stream")
	st := h.deviceFindStream(c, stream)
	if st == nil || h.countAIViewersLocked(st.app, st.stream) == 0 {
		return
	}
	obj["app"] = st.app
	obj["stream"] = st.stream
	if _, ok := obj["transport"]; !ok {
		obj["transport"] = "signaling"
	}
	raw, err := json.Marshal(obj)
	if err != nil {
		return
	}
	sent := 0
	for v := range h.conns {
		if sb := connFindSub(v, st.app, st.stream); sb != nil && sb.ai {
			h.send(v, TypeAIDetect, "", "", json.RawMessage(raw))
			sent++
		}
	}
	slog.Debug("检测事件已转发", "app", st.app, "stream", st.stream, "viewers", sent)
}

// ── 观看侧 ────────────────────────────────────────────────────────────────

func (h *Hub) onViewerHello(c *conn, m *Message) {
	if c.role == roleDevice {
		h.sendError(c, m.ID, 403, "role mismatch")
		return
	}
	if c.claims == nil || !c.claims.AllowsRole(auth.RoleViewer) {
		h.sendError(c, m.ID, 403, "forbidden")
		return
	}
	if c.role != roleViewer {
		c.role = roleViewer
	}
	c.lastSeen = time.Now()
}

func (h *Hub) onViewerList(c *conn, m *Message) {
	if c.role == roleDevice {
		h.sendError(c, m.ID, 403, "role mismatch")
		return
	}
	if c.claims == nil || !c.claims.AllowsRole(auth.RoleViewer) {
		h.sendError(c, m.ID, 403, "forbidden")
		return
	}
	c.role = roleViewer
	c.lastSeen = time.Now()
	h.send(c, TypeStreamList, "", m.ID, h.streamListPayload())
}

func (h *Hub) onViewerSubscribe(c *conn, m *Message) {
	if c.role == roleDevice {
		h.sendError(c, m.ID, 403, "role mismatch")
		return
	}
	if c.claims == nil || !c.claims.AllowsRole(auth.RoleViewer) {
		h.sendError(c, m.ID, 403, "forbidden")
		return
	}
	c.role = roleViewer
	c.lastSeen = time.Now()

	app := PayloadString(m.Payload, "app")
	stream := PayloadString(m.Payload, "stream")
	aiReq := PayloadBool(m.Payload, "aiDetect", false)
	if app == "" || stream == "" {
		h.sendError(c, m.ID, 400, "app and stream required")
		return
	}
	st := h.findStreamLocked(app, stream)
	if st == nil || st.dev == nil {
		h.sendError(c, m.ID, 404, "stream not found")
		return
	}
	before := h.countWatchersLocked(app, stream)
	key := subKey(app, stream)
	sb := c.subs[key]
	if sb == nil {
		if before >= h.opts.MaxViewersPerStream {
			h.sendError(c, m.ID, 429, "too many viewers")
			return
		}
		if len(c.subs) >= maxSubsPerViewer {
			h.sendError(c, m.ID, 429, "subscription limit reached")
			return
		}
		sb = &subEntry{app: app, stream: stream}
		c.subs[key] = sb
	}
	sb.ai = aiReq
	h.streamSyncAI(st)
	if st.state == StateIdle {
		h.streamSendStart(st)
	} else if st.state == StateStarting || st.state == StatePushing {
		st.idleDeadline = time.Time{}
	}

	whepURL := h.buildMediaURL(c, true, app, stream)
	ticket := ""
	if h.opts.WhepTicket != nil {
		if t, err := h.opts.WhepTicket(app, stream); err == nil {
			ticket = t
		} else {
			slog.Warn("WHEP 票据签发失败", "app", app, "stream", stream, "err", err)
		}
	}
	h.send(c, TypeViewerSubscribed, "", m.ID, struct {
		App      string `json:"app"`
		Stream   string `json:"stream"`
		State    string `json:"state"`
		WhepURL  string `json:"whepUrl"`
		Ticket   string `json:"ticket,omitempty"`
		AIDetect bool   `json:"aiDetect"`
		P2P      bool   `json:"p2p"`
	}{
		App: app, Stream: stream, State: st.state.String(), WhepURL: whepURL,
		Ticket: ticket, AIDetect: sb.ai, P2P: st.dev.p2pCapable,
	})
	slog.Info("观看订阅", "app", app, "stream", stream, "ai", sb.ai,
		"watchers", h.countWatchersLocked(app, stream), "session", c.sessionID)
}

func (h *Hub) onViewerUnsubscribe(c *conn, m *Message) {
	app := PayloadString(m.Payload, "app")
	stream := PayloadString(m.Payload, "stream")
	if app == "" || stream == "" {
		return
	}
	key := subKey(app, stream)
	if _, ok := c.subs[key]; !ok {
		return
	}
	delete(c.subs, key)
	h.p2pViewerLeft(c, app, stream)
	h.streamAfterViewerLeft(h.findStreamLocked(app, stream))
	slog.Info("观看退订", "app", app, "stream", stream, "session", c.sessionID)
}

func (h *Hub) onAISubscribe(c *conn, m *Message, enabledByDefault bool) {
	app := PayloadString(m.Payload, "app")
	stream := PayloadString(m.Payload, "stream")
	enabled := PayloadBool(m.Payload, "enabled", enabledByDefault)
	if app == "" || stream == "" {
		return
	}
	st := h.findStreamLocked(app, stream)
	if st == nil {
		return
	}
	if sb := c.subs[subKey(app, stream)]; sb != nil {
		sb.ai = enabled
	}
	h.streamSyncAI(st)
}

// ── 控制通道 ──────────────────────────────────────────────────────────────

func (h *Hub) onViewerControlRequest(c *conn, m *Message) {
	if c.claims == nil || !c.claims.AllowsRole(auth.RoleViewer) {
		h.sendError(c, m.ID, 403, "forbidden")
		return
	}
	c.role = roleViewer
	channel := PayloadString(m.Payload, "channel")
	if channel == "" {
		h.sendError(c, m.ID, 400, "channel required")
		return
	}
	app := PayloadString(m.Payload, "app")
	stream := PayloadString(m.Payload, "stream")
	if (app == "" || stream == "") && len(c.subs) == 1 {
		for _, sb := range c.subs {
			app, stream = sb.app, sb.stream
		}
	}
	if app == "" || stream == "" {
		h.sendError(c, m.ID, 400, "app/stream required")
		return
	}
	st := h.findStreamLocked(app, stream)
	if st == nil || st.dev == nil {
		h.sendError(c, m.ID, 404, "device offline")
		return
	}
	if len(h.pending) >= maxPendingControls {
		h.sendError(c, m.ID, 503, "too many pending controls")
		return
	}
	inner := PayloadObject(m.Payload, "payload")
	if inner == nil {
		inner = json.RawMessage("{}")
	}
	newID := newID()
	h.pending[newID] = &pendingCtrl{
		id: newID, viewer: c, origRef: m.ID, channel: channel, created: time.Now(),
	}
	h.send(st.dev, TypeControlReq, newID, "", struct {
		Channel string          `json:"channel"`
		Payload json.RawMessage `json:"payload"`
		App     string          `json:"app"`
		Stream  string          `json:"stream"`
	}{Channel: channel, Payload: inner, App: st.app, Stream: st.stream})
	slog.Debug("控制请求已转发", "channel", channel, "app", st.app, "stream", st.stream, "device", st.dev.deviceID)
}

func (h *Hub) onDeviceControlResponse(c *conn, m *Message) {
	if m.Ref == "" {
		return
	}
	p, ok := h.pending[m.Ref]
	if !ok {
		return
	}
	delete(h.pending, m.Ref)

	obj := cloneObject(m.Payload)
	if obj == nil {
		obj = map[string]any{}
	}
	if _, has := obj["channel"]; !has {
		obj["channel"] = p.channel
	}
	raw, err := json.Marshal(obj)
	if err != nil {
		raw = json.RawMessage("{}")
	}
	if p.waiter != nil {
		p.waiter <- ctrlResult{payload: raw}
		return
	}
	h.send(p.viewer, TypeControlResponse, "", p.origRef, json.RawMessage(raw))
}

func (h *Hub) onDeviceControlEvent(c *conn, m *Message) {
	if c.role != roleDevice {
		return
	}
	for v := range h.conns {
		if v.role != roleViewer {
			continue
		}
		hit := false
		for _, ds := range c.streams {
			if connFindSub(v, c.app, ds.stream) != nil {
				hit = true
				break
			}
		}
		if hit {
			h.send(v, TypeControlEvent, "", "", m.Payload)
		}
	}
}

// ── TURN 临时凭证 ─────────────────────────────────────────────────────────

// serveTurnCredentials 在锁外调用媒体引擎接口并向请求方回 turn.credentials。
func (h *Hub) serveTurnCredentials(c *conn, m *Message) {
	if c.claims == nil {
		return
	}
	user := PayloadString(m.Payload, "user")
	id := m.ID
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var (
			cred json.RawMessage
			err  error
		)
		if h.opts.TurnCredentials == nil {
			err = context.Canceled
		} else {
			cred, err = h.opts.TurnCredentials(ctx, user)
		}
		if err != nil || len(cred) == 0 {
			slog.Warn("TURN 凭证签发失败", "err", err)
			h.send(c, TypeTurnCreds, "", id, errorPayload(404, "turn not configured", id))
			return
		}
		h.send(c, TypeTurnCreds, "", id, cred)
	}()
}
