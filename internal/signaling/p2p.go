package signaling

import (
	"log/slog"
	"time"

	"github.com/zeroo-tech/zcloud/internal/auth"
)

// P2P 会话信令转发：设备与观看者之间按 sessionId 互换 SDP/候选，服务端不做媒体中继。
// 载荷字段与 C 版 signaling_server.c 完全一致（from/to/reason 等）。

// connBySessionLocked 按 sessionId 找连接。
func (h *Hub) connBySessionLocked(sid string) *conn {
	if sid == "" {
		return nil
	}
	for c := range h.conns {
		if c.sessionID == sid {
			return c
		}
	}
	return nil
}

// singleSubFallback 观看者只订阅了一路流时，p2p 消息可以省略 app/stream。
func singleSubFallback(c *conn, app, stream string) (string, string) {
	if (app == "" || stream == "") && len(c.subs) == 1 {
		for _, sb := range c.subs {
			app, stream = sb.app, sb.stream
		}
	}
	return app, stream
}

// onViewerP2PRequest 观看端 → 服务端 → 设备：请求建立 P2P。
func (h *Hub) onViewerP2PRequest(c *conn, m *Message) {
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
	app, stream := singleSubFallback(c, PayloadString(m.Payload, "app"), PayloadString(m.Payload, "stream"))
	if app == "" || stream == "" {
		h.sendError(c, m.ID, 400, "app/stream required")
		return
	}
	st := h.findStreamLocked(app, stream)
	if st == nil || st.dev == nil {
		h.sendError(c, m.ID, 404, "device offline")
		return
	}
	if !st.dev.p2pCapable {
		h.sendError(c, m.ID, 501, "p2p unsupported")
		return
	}
	if st.state == StateIdle {
		h.streamSendStart(st)
	} else if st.state == StateStarting || st.state == StatePushing {
		st.idleDeadline = time.Time{}
	}
	h.send(st.dev, TypeP2PRequest, "", "", struct {
		App    string `json:"app"`
		Stream string `json:"stream"`
		From   string `json:"from"`
	}{App: st.app, Stream: st.stream, From: c.sessionID})
	slog.Info("p2p.request", "app", app, "stream", stream, "viewer", c.sessionID, "dev", st.dev.sessionID)
}

// onDeviceP2POffer 设备 → 服务端 → 观看端：offer。
func (h *Hub) onDeviceP2POffer(c *conn, m *Message) {
	if c.role != roleDevice {
		return
	}
	stream := PayloadString(m.Payload, "stream")
	to := PayloadString(m.Payload, "to")
	sdp := PayloadString(m.Payload, "sdp")
	v := h.connBySessionLocked(to)
	if v == nil {
		slog.Warn("p2p.offer 目标已离线", "to", to)
		return
	}
	if sdp == "" || stream == "" {
		return
	}
	h.send(v, TypeP2POffer, "", "", struct {
		App    string `json:"app"`
		Stream string `json:"stream"`
		From   string `json:"from"`
		SDP    string `json:"sdp"`
	}{App: c.app, Stream: stream, From: c.sessionID, SDP: sdp})
	slog.Info("p2p.offer", "stream", stream, "dev", c.sessionID, "viewer", v.sessionID, "sdpLen", len(sdp))
}

// onViewerP2PAnswer 观看端 → 服务端 → 设备：answer。
func (h *Hub) onViewerP2PAnswer(c *conn, m *Message) {
	if c.role == roleDevice {
		return
	}
	app, stream := singleSubFallback(c, PayloadString(m.Payload, "app"), PayloadString(m.Payload, "stream"))
	sdp := PayloadString(m.Payload, "sdp")
	if app == "" || stream == "" || sdp == "" {
		return
	}
	st := h.findStreamLocked(app, stream)
	if st == nil || st.dev == nil {
		return
	}
	h.send(st.dev, TypeP2PAnswer, "", "", struct {
		App    string `json:"app"`
		Stream string `json:"stream"`
		From   string `json:"from"`
		SDP    string `json:"sdp"`
	}{App: app, Stream: stream, From: c.sessionID, SDP: sdp})
	slog.Info("p2p.answer", "stream", stream, "viewer", c.sessionID, "dev", st.dev.sessionID, "sdpLen", len(sdp))
}

// onViewerP2PCandidate 候选转发：观看端 → 设备。
func (h *Hub) onViewerP2PCandidate(c *conn, m *Message) {
	if c.role == roleDevice {
		return
	}
	cand := PayloadString(m.Payload, "candidate")
	if cand == "" {
		return
	}
	app, stream := singleSubFallback(c, PayloadString(m.Payload, "app"), PayloadString(m.Payload, "stream"))
	if app == "" || stream == "" {
		return
	}
	st := h.findStreamLocked(app, stream)
	if st == nil || st.dev == nil {
		return
	}
	h.send(st.dev, TypeP2PCandidate, "", "", struct {
		App       string `json:"app"`
		Stream    string `json:"stream"`
		From      string `json:"from"`
		Candidate string `json:"candidate"`
	}{App: app, Stream: stream, From: c.sessionID, Candidate: cand})
}

// onDeviceP2PCandidate 候选转发：设备 → 观看端。
func (h *Hub) onDeviceP2PCandidate(c *conn, m *Message) {
	if c.role != roleDevice {
		return
	}
	stream := PayloadString(m.Payload, "stream")
	to := PayloadString(m.Payload, "to")
	cand := PayloadString(m.Payload, "candidate")
	if stream == "" || cand == "" {
		return
	}
	v := h.connBySessionLocked(to)
	if v == nil {
		return
	}
	h.send(v, TypeP2PCandidate, "", "", struct {
		App       string `json:"app"`
		Stream    string `json:"stream"`
		From      string `json:"from"`
		Candidate string `json:"candidate"`
	}{App: c.app, Stream: stream, From: c.sessionID, Candidate: cand})
}

// onViewerP2PStop 观看端主动停止 P2P → 通知设备。
func (h *Hub) onViewerP2PStop(c *conn, m *Message) {
	if c.role == roleDevice {
		return
	}
	app, stream := singleSubFallback(c, PayloadString(m.Payload, "app"), PayloadString(m.Payload, "stream"))
	if app == "" || stream == "" {
		return
	}
	st := h.findStreamLocked(app, stream)
	if st == nil || st.dev == nil {
		return
	}
	h.send(st.dev, TypeP2PStop, "", "", struct {
		App    string `json:"app"`
		Stream string `json:"stream"`
		From   string `json:"from"`
	}{App: app, Stream: stream, From: c.sessionID})
	slog.Info("p2p.stop", "stream", stream, "viewer", c.sessionID, "dev", st.dev.sessionID)
}

// onDeviceP2PClosed 设备关闭 P2P → 通知观看端。
func (h *Hub) onDeviceP2PClosed(c *conn, m *Message) {
	if c.role != roleDevice {
		return
	}
	stream := PayloadString(m.Payload, "stream")
	to := PayloadString(m.Payload, "to")
	reason := PayloadString(m.Payload, "reason")
	if reason == "" {
		reason = "closed"
	}
	if stream == "" {
		return
	}
	v := h.connBySessionLocked(to)
	if v == nil {
		return
	}
	h.send(v, TypeP2PClosed, "", "", struct {
		App    string `json:"app"`
		Stream string `json:"stream"`
		From   string `json:"from"`
		Reason string `json:"reason"`
	}{App: c.app, Stream: stream, From: c.sessionID, Reason: reason})
	slog.Info("p2p.closed", "stream", stream, "dev", c.sessionID, "viewer", v.sessionID, "reason", reason)
}

// p2pViewerLeft 观看者退订/断开：通知设备结束对该观看者的 P2P 会话。
func (h *Hub) p2pViewerLeft(viewer *conn, app, stream string) {
	st := h.findStreamLocked(app, stream)
	if st == nil || st.dev == nil {
		return
	}
	h.send(st.dev, TypeP2PStop, "", "", struct {
		App    string `json:"app"`
		Stream string `json:"stream"`
		From   string `json:"from"`
	}{App: app, Stream: stream, From: viewer.sessionID})
}

// p2pNotifyDeviceOffline 设备下线：向订阅其流的观看者推送 p2p.closed。
func (h *Hub) p2pNotifyDeviceOffline(dev *conn) {
	for v := range h.conns {
		if v == dev || v.role != roleViewer {
			continue
		}
		for _, sb := range v.subs {
			if sb.app != dev.app {
				continue
			}
			match := false
			for _, ds := range dev.streams {
				if ds.stream == sb.stream {
					match = true
					break
				}
			}
			if match {
				h.send(v, TypeP2PClosed, "", "", struct {
					App    string `json:"app"`
					Stream string `json:"stream"`
					From   string `json:"from"`
					Reason string `json:"reason"`
				}{App: sb.app, Stream: sb.stream, From: dev.sessionID, Reason: "device offline"})
			}
		}
	}
}
