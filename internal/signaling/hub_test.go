package signaling

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/zeroo-tech/zcloud/internal/auth"
)

const testSecret = "0123456789abcdef0123456789abcdef"

type fakeRecorder struct {
	mu      sync.Mutex
	pushing []string
	idle    []string
}

func (f *fakeRecorder) StreamPushing(deviceID, app, stream string) {
	f.mu.Lock()
	f.pushing = append(f.pushing, app+"/"+stream)
	f.mu.Unlock()
}

func (f *fakeRecorder) StreamIdle(deviceID, app, stream string) {
	f.mu.Lock()
	f.idle = append(f.idle, app+"/"+stream)
	f.mu.Unlock()
}

func (f *fakeRecorder) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.pushing), len(f.idle)
}

func baseOpts() Options {
	return Options{
		HeartbeatSec:        15,
		IdleStopTimeout:     150 * time.Millisecond,
		StartTimeout:        500 * time.Millisecond,
		ControlTimeout:      400 * time.Millisecond,
		MaxViewersPerStream: 4,
		MaxConnections:      32,
		AIDetectEnable:      true,
		MediaSecret:         "media-secret",
		PublicURL:           "http://cloud.example:8089",
		TurnCredentials: func(ctx context.Context, user string) (json.RawMessage, error) {
			return json.RawMessage(`{"username":"1700000000:u","password":"p","realm":"zeroo","ttl":3600,"expiresAt":1700003600}`), nil
		},
	}
}

func startTestServer(t *testing.T, opts Options) (*Hub, string) {
	t.Helper()
	hub := NewHub(opts)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := r.URL.Query().Get("token")
		claims, err := auth.Verify([]byte(testSecret), tok, time.Now())
		if err != nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		hub.HandleWS(w, r, claims)
	}))
	t.Cleanup(func() {
		hub.Close()
		srv.Close()
	})
	return hub, srv.URL
}

type testClient struct {
	t     *testing.T
	ws    *websocket.Conn
	msgs  chan *Message
	done  chan struct{}
	role  string
	sub   string
	token string
}

func dialClient(t *testing.T, base, role, sub string) *testClient {
	t.Helper()
	tok, err := auth.Issue([]byte(testSecret), role, sub, time.Hour, time.Now())
	if err != nil {
		t.Fatalf("issue token: %v", err)
	}
	wsURL := "ws" + strings.TrimPrefix(base, "http") + "/ws?token=" + url.QueryEscape(tok)
	ws, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	c := &testClient{t: t, ws: ws, msgs: make(chan *Message, 64), done: make(chan struct{}), role: role, sub: sub, token: tok}
	go func() {
		defer close(c.done)
		for {
			_, data, err := ws.ReadMessage()
			if err != nil {
				return
			}
			m, err := DecodeMessage(data)
			if err != nil {
				t.Errorf("decode outbound message: %v", err)
				continue
			}
			select {
			case c.msgs <- m:
			default:
				t.Errorf("client (%s/%s) message queue overflow", role, sub)
			}
		}
	}()
	t.Cleanup(func() { _ = ws.Close() })
	return c
}

func (c *testClient) send(typ, id, ref string, payload any) {
	c.t.Helper()
	data, err := EncodeMessage(typ, id, ref, payload)
	if err != nil {
		c.t.Fatalf("encode %s: %v", typ, err)
	}
	if err := c.ws.WriteMessage(websocket.TextMessage, data); err != nil {
		c.t.Fatalf("write %s: %v", typ, err)
	}
}

// next 等待下一条消息；超时失败。
func (c *testClient) next(timeout time.Duration) *Message {
	c.t.Helper()
	select {
	case m, ok := <-c.msgs:
		if !ok {
			c.t.Fatalf("%s/%s: connection closed while waiting message", c.role, c.sub)
		}
		return m
	case <-c.done:
		c.t.Fatalf("%s/%s: connection closed while waiting message", c.role, c.sub)
	case <-time.After(timeout):
		c.t.Fatalf("%s/%s: timeout waiting message", c.role, c.sub)
	}
	return nil
}

// waitType 跳过无关消息直到指定类型（最多跳 16 条）。
func (c *testClient) waitType(typ string, timeout time.Duration) *Message {
	c.t.Helper()
	deadline := time.Now().Add(timeout)
	for i := 0; i < 16; i++ {
		remain := time.Until(deadline)
		if remain <= 0 {
			c.t.Fatalf("%s/%s: timeout waiting for %s", c.role, c.sub, typ)
		}
		m := c.next(remain)
		if m.Type == typ {
			return m
		}
		c.t.Logf("%s/%s: skip %s while waiting %s", c.role, c.sub, m.Type, typ)
	}
	c.t.Fatalf("%s/%s: too many unrelated messages waiting for %s", c.role, c.sub, typ)
	return nil
}

// expectNone 断言在 d 内没有收到指定类型消息。
func (c *testClient) expectNone(typ string, d time.Duration) {
	c.t.Helper()
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		select {
		case m := <-c.msgs:
			if m.Type == typ {
				c.t.Fatalf("%s/%s: unexpected message %s: %s", c.role, c.sub, m.Type, string(m.Payload))
			}
		case <-timer.C:
			return
		}
	}
}

func mustString(t *testing.T, raw json.RawMessage, key string) string {
	t.Helper()
	v := PayloadString(raw, key)
	if v == "" {
		t.Fatalf("payload missing string %q: %s", key, string(raw))
	}
	return v
}

// helloDevice 设备上线并消费 welcome，返回 sessionId。
func helloDevice(t *testing.T, c *testClient, deviceID string, p2p bool) string {
	t.Helper()
	streams := []map[string]any{{
		"stream": "main",
		"codecs": map[string]any{"video": "h264", "audio": "opus"},
		"ai":     map[string]any{"detect": true},
	}}
	c.send(TypeDeviceHello, "h1", "", map[string]any{
		"deviceId": deviceID, "app": "live", "streams": streams,
		"caps": map[string]any{"p2p": p2p, "whip": true},
	})
	w := c.waitType(TypeDeviceWelcome, time.Second)
	sid := mustString(t, w.Payload, "sessionId")
	if !strings.HasPrefix(sid, "sess-") {
		t.Fatalf("unexpected sessionId %q", sid)
	}
	return sid
}

// subscribeViewer 观看者列表 + 订阅 main，返回 viewer.subscribed 消息。
func subscribeViewer(t *testing.T, v *testClient, ai bool) *Message {
	t.Helper()
	v.send(TypeViewerHello, "vh", "", map[string]any{})
	v.send(TypeViewerSubscribe, "s1", "", map[string]any{"app": "live", "stream": "main", "aiDetect": ai})
	return v.waitType(TypeViewerSubscribed, time.Second)
}

func TestDeviceViewerOnDemandFlow(t *testing.T) {
	opts := baseOpts()
	rec := &fakeRecorder{}
	opts.Recorder = rec
	_, base := startTestServer(t, opts)

	dev := dialClient(t, base, auth.RoleDevice, "door-1")
	helloDevice(t, dev, "door-1", false)

	viewer := dialClient(t, base, auth.RoleViewer, "alice")
	viewer.send(TypeViewerList, "l1", "", map[string]any{})
	list := viewer.waitType(TypeStreamList, time.Second)
	if list.Ref != "l1" {
		t.Fatalf("stream.list ref = %q, want l1", list.Ref)
	}
	if !strings.Contains(string(list.Payload), `"state":"idle"`) {
		t.Fatalf("stream.list payload: %s", list.Payload)
	}

	sub := subscribeViewer(t, viewer, false)
	if sub.Ref != "s1" {
		t.Fatalf("viewer.subscribed ref = %q, want s1", sub.Ref)
	}
	whep := mustString(t, sub.Payload, "whepUrl")
	if whep != "http://cloud.example:8089/index/api/whep?app=live&stream=main" {
		t.Fatalf("whepUrl = %q", whep)
	}
	// 网关推流凭据只下发设备，不给观看端（观看端 WHEP 用自己的 zc1 token）。
	if PayloadString(sub.Payload, "token") != "" {
		t.Fatalf("viewer.subscribed should not carry media token: %s", sub.Payload)
	}
	if mustString(t, sub.Payload, "state") != "starting" {
		t.Fatalf("viewer.subscribed state = %q, want starting", mustString(t, sub.Payload, "state"))
	}

	start := dev.waitType(TypeStreamStart, time.Second)
	if g := PayloadString(start.Payload, "stream"); g != "main" {
		t.Fatalf("stream.start stream = %q", g)
	}
	whip := mustString(t, start.Payload, "whipUrl")
	if whip != "http://cloud.example:8089/index/api/whip?app=live&stream=main" {
		t.Fatalf("whipUrl = %q", whip)
	}
	if tok := PayloadString(start.Payload, "token"); tok != "media-secret" {
		t.Fatalf("stream.start token = %q, want media-secret", tok)
	}
	if PayloadBool(start.Payload, "aiDetect", true) {
		t.Fatalf("aiDetect should be false without AI subscriber")
	}

	dev.send(TypeStreamStarted, "ss", "", map[string]any{"stream": "main", "ok": true})
	st := viewer.waitType(TypeStreamState, time.Second)
	if PayloadString(st.Payload, "state") != "pushing" {
		t.Fatalf("stream.state = %s", st.Payload)
	}

	// 开启 AI 订阅：设备应收到 ai.subscribe enabled=true。
	viewer.send(TypeAISubscribe, "a1", "", map[string]any{"app": "live", "stream": "main", "enabled": true})
	aiSub := dev.waitType(TypeAISubscribe, time.Second)
	if !PayloadBool(aiSub.Payload, "enabled", false) {
		t.Fatalf("ai.subscribe enabled should be true: %s", aiSub.Payload)
	}
	// 设备上报检测框：观看者应收到补充了 app/stream/transport 的 ai.detect。
	dev.send(TypeAIDetect, "", "", map[string]any{
		"stream": "main", "pts_ms": 1234, "w": 1920, "h": 1080,
		"objs": []map[string]any{{"cls": 0, "s": 0.9, "x": 0.1, "y": 0.2, "bw": 0.3, "bh": 0.4}},
	})
	det := viewer.waitType(TypeAIDetect, time.Second)
	if PayloadString(det.Payload, "transport") != "signaling" ||
		PayloadString(det.Payload, "app") != "live" || PayloadString(det.Payload, "stream") != "main" {
		t.Fatalf("ai.detect payload: %s", det.Payload)
	}

	// 控制通道往返：观看者 ref 原样带回，channel 注入到设备应答。
	viewer.send(TypeControlReq, "c1", "", map[string]any{
		"app": "live", "stream": "main", "channel": "ptz",
		"payload": map[string]any{"dir": "up"},
	})
	creq := dev.waitType(TypeControlReq, time.Second)
	newID := creq.ID
	if newID == "" || PayloadString(creq.Payload, "channel") != "ptz" {
		t.Fatalf("control.request: id=%q payload=%s", newID, creq.Payload)
	}
	inner := PayloadObject(creq.Payload, "payload")
	if PayloadString(inner, "dir") != "up" {
		t.Fatalf("control.request inner payload: %s", inner)
	}
	dev.send(TypeControlResponse, "", newID, map[string]any{"ok": true})
	cresp := viewer.waitType(TypeControlResponse, time.Second)
	if cresp.Ref != "c1" {
		t.Fatalf("control.response ref = %q, want c1", cresp.Ref)
	}
	if PayloadString(cresp.Payload, "channel") != "ptz" || !PayloadBool(cresp.Payload, "ok", false) {
		t.Fatalf("control.response payload: %s", cresp.Payload)
	}

	// 退订：watchers 归零 → 空闲超时 → 设备收到 stream.stop。
	viewer.send(TypeViewerUnsubscribe, "u1", "", map[string]any{"app": "live", "stream": "main"})
	stop := dev.waitType(TypeStreamStop, 2*time.Second)
	if PayloadString(stop.Payload, "stream") != "main" {
		t.Fatalf("stream.stop payload: %s", stop.Payload)
	}
	dev.send(TypeStreamStopped, "st", "", map[string]any{"stream": "main", "ok": true})

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		p, i := rec.counts()
		if p == 1 && i >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if p, i := rec.counts(); p != 1 || i < 1 {
		t.Fatalf("recorder hook pushing=%d idle=%d, want pushing=1 idle>=1", p, i)
	}
}

func TestControlTimeout(t *testing.T) {
	_, base := startTestServer(t, baseOpts())
	dev := dialClient(t, base, auth.RoleDevice, "door-1")
	helloDevice(t, dev, "door-1", false)
	viewer := dialClient(t, base, auth.RoleViewer, "alice")
	subscribeViewer(t, viewer, false)
	dev.waitType(TypeStreamStart, time.Second)
	dev.send(TypeStreamStarted, "", "", map[string]any{"stream": "main", "ok": true})
	viewer.waitType(TypeStreamState, time.Second)

	viewer.send(TypeControlReq, "c9", "", map[string]any{"channel": "ptz", "payload": map[string]any{}})
	dev.waitType(TypeControlReq, time.Second)
	errMsg := viewer.waitType(TypeError, 2*time.Second)
	if errMsg.Ref != "c9" {
		t.Fatalf("error ref = %q, want c9", errMsg.Ref)
	}
	if !strings.Contains(string(errMsg.Payload), `"code":504`) {
		t.Fatalf("error payload: %s", errMsg.Payload)
	}
}

func TestP2PForwarding(t *testing.T) {
	_, base := startTestServer(t, baseOpts())
	dev := dialClient(t, base, auth.RoleDevice, "door-1")
	devSID := helloDevice(t, dev, "door-1", true)
	viewer := dialClient(t, base, auth.RoleViewer, "alice")
	subscribeViewer(t, viewer, false)
	dev.waitType(TypeStreamStart, time.Second)

	viewer.send(TypeP2PRequest, "r1", "", map[string]any{"app": "live", "stream": "main"})
	req := dev.waitType(TypeP2PRequest, time.Second)
	viewerSID := PayloadString(req.Payload, "from")
	if viewerSID == "" || PayloadString(req.Payload, "stream") != "main" {
		t.Fatalf("p2p.request payload: %s", req.Payload)
	}

	dev.send(TypeP2POffer, "", "", map[string]any{"stream": "main", "to": viewerSID, "sdp": "v=0-offer"})
	offer := viewer.waitType(TypeP2POffer, time.Second)
	if PayloadString(offer.Payload, "from") != devSID || PayloadString(offer.Payload, "sdp") != "v=0-offer" {
		t.Fatalf("p2p.offer payload: %s", offer.Payload)
	}

	viewer.send(TypeP2PAnswer, "", "", map[string]any{"app": "live", "stream": "main", "sdp": "v=0-answer"})
	ans := dev.waitType(TypeP2PAnswer, time.Second)
	if PayloadString(ans.Payload, "from") != viewerSID || PayloadString(ans.Payload, "sdp") != "v=0-answer" {
		t.Fatalf("p2p.answer payload: %s", ans.Payload)
	}

	dev.send(TypeP2PCandidate, "", "", map[string]any{"stream": "main", "to": viewerSID, "candidate": "cand-dev"})
	cand := viewer.waitType(TypeP2PCandidate, time.Second)
	if PayloadString(cand.Payload, "candidate") != "cand-dev" {
		t.Fatalf("p2p.candidate(dev) payload: %s", cand.Payload)
	}
	viewer.send(TypeP2PCandidate, "", "", map[string]any{"app": "live", "stream": "main", "candidate": "cand-view"})
	cand2 := dev.waitType(TypeP2PCandidate, time.Second)
	if PayloadString(cand2.Payload, "candidate") != "cand-view" {
		t.Fatalf("p2p.candidate(viewer) payload: %s", cand2.Payload)
	}

	dev.send(TypeP2PClosed, "", "", map[string]any{"stream": "main", "to": viewerSID, "reason": "bye"})
	closed := viewer.waitType(TypeP2PClosed, time.Second)
	if PayloadString(closed.Payload, "reason") != "bye" {
		t.Fatalf("p2p.closed payload: %s", closed.Payload)
	}

	viewer.send(TypeP2PStop, "", "", map[string]any{"app": "live", "stream": "main"})
	stop := dev.waitType(TypeP2PStop, time.Second)
	if PayloadString(stop.Payload, "from") != viewerSID {
		t.Fatalf("p2p.stop payload: %s", stop.Payload)
	}
}

func TestTurnCredentials(t *testing.T) {
	_, base := startTestServer(t, baseOpts())
	v := dialClient(t, base, auth.RoleViewer, "alice")
	v.send(TypeTurnCreds, "t1", "", map[string]any{"user": "alice"})
	resp := v.waitType(TypeTurnCreds, time.Second)
	if resp.Ref != "t1" {
		t.Fatalf("turn.credentials ref = %q", resp.Ref)
	}
	if mustString(t, resp.Payload, "username") == "" || mustString(t, resp.Payload, "password") == "" {
		t.Fatalf("turn.credentials payload: %s", resp.Payload)
	}
}

func TestRoleAndSubjectBinding(t *testing.T) {
	_, base := startTestServer(t, baseOpts())

	// viewer token 冒充设备 → 403 forbidden。
	v := dialClient(t, base, auth.RoleViewer, "alice")
	v.send(TypeDeviceHello, "h1", "", map[string]any{"deviceId": "door-1"})
	e := v.waitType(TypeError, time.Second)
	if !strings.Contains(string(e.Payload), `"code":403`) {
		t.Fatalf("expected 403, got %s", e.Payload)
	}

	// 绑定 door-1 的设备 token 冒充 door-2 → 403。
	d := dialClient(t, base, auth.RoleDevice, "door-1")
	d.send(TypeDeviceHello, "h2", "", map[string]any{"deviceId": "door-2"})
	e = d.waitType(TypeError, time.Second)
	if !strings.Contains(string(e.Payload), `"code":403`) {
		t.Fatalf("expected 403 for deviceId mismatch, got %s", e.Payload)
	}
}

func TestDuplicateDeviceKick(t *testing.T) {
	_, base := startTestServer(t, baseOpts())
	viewer := dialClient(t, base, auth.RoleViewer, "alice")

	dev1 := dialClient(t, base, auth.RoleDevice, "door-1")
	helloDevice(t, dev1, "door-1", false)
	subscribeViewer(t, viewer, false)
	dev1.waitType(TypeStreamStart, time.Second)
	dev1.send(TypeStreamStarted, "", "", map[string]any{"stream": "main", "ok": true})
	viewer.waitType(TypeStreamState, time.Second)

	dev2 := dialClient(t, base, auth.RoleDevice, "door-1")
	helloDevice(t, dev2, "door-1", false)

	st := viewer.waitType(TypeStreamState, time.Second)
	if PayloadString(st.Payload, "state") != "stopped" ||
		PayloadString(st.Payload, "error") != "device offline" {
		t.Fatalf("stream after kick: %s", st.Payload)
	}
	// 新连接应收到按需推流恢复指令（仍有观看者）。
	start := dev2.waitType(TypeStreamStart, time.Second)
	if PayloadString(start.Payload, "stream") != "main" {
		t.Fatalf("restart stream.start: %s", start.Payload)
	}
	select {
	case <-dev1.done:
	case <-time.After(time.Second):
		t.Fatalf("old device connection should be closed")
	}
}

func TestStartTimeout(t *testing.T) {
	_, base := startTestServer(t, baseOpts())
	dev := dialClient(t, base, auth.RoleDevice, "door-1")
	helloDevice(t, dev, "door-1", false)
	viewer := dialClient(t, base, auth.RoleViewer, "alice")
	subscribeViewer(t, viewer, false)
	dev.waitType(TypeStreamStart, time.Second)
	// 设备不回复 stream.started：start_timeout 后观看者收到 stream.state stopped。
	st := viewer.waitType(TypeStreamState, 2*time.Second)
	if PayloadString(st.Payload, "state") != "stopped" ||
		PayloadString(st.Payload, "error") != "start timeout" {
		t.Fatalf("stream.state after start timeout: %s", st.Payload)
	}
}

func TestAlwaysPushWithoutViewers(t *testing.T) {
	opts := baseOpts()
	opts.AlwaysPush = true
	opts.PushRetryDelay = 80 * time.Millisecond
	rec := &fakeRecorder{}
	opts.Recorder = rec
	_, base := startTestServer(t, opts)

	dev := dialClient(t, base, auth.RoleDevice, "door-1")
	helloDevice(t, dev, "door-1", false)

	// 无观看者：设备上线即收到 stream.start（reason=record），带推流凭据。
	start := dev.waitType(TypeStreamStart, time.Second)
	if r := PayloadString(start.Payload, "reason"); r != "record" {
		t.Fatalf("stream.start reason = %q, want record", r)
	}
	if tok := PayloadString(start.Payload, "token"); tok != "media-secret" {
		t.Fatalf("stream.start token = %q, want media-secret", tok)
	}
	dev.send(TypeStreamStarted, "", "", map[string]any{"stream": "main", "ok": true})
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if p, _ := rec.counts(); p == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if p, _ := rec.counts(); p != 1 {
		t.Fatalf("recorder pushing = %d, want 1", p)
	}

	// 超过空闲停推超时也不应收到 stream.stop（常驻推流）。
	dev.expectNone(TypeStreamStop, 3*opts.IdleStopTimeout)

	// 设备主动停推（设备侧异常）→ 退避后自动重新下发 stream.start。
	dev.send(TypeStreamStopped, "ss1", "", map[string]any{"stream": "main", "ok": true})
	again := dev.waitType(TypeStreamStart, time.Second)
	if PayloadString(again.Payload, "stream") != "main" {
		t.Fatalf("retry stream.start payload: %s", again.Payload)
	}
	dev.send(TypeStreamStarted, "", "", map[string]any{"stream": "main", "ok": true})

	// 观看者订阅/退订不影响推流：退订后设备不收到 stream.stop。
	viewer := dialClient(t, base, auth.RoleViewer, "alice")
	subscribeViewer(t, viewer, false)
	viewer.send(TypeViewerUnsubscribe, "u1", "", map[string]any{"app": "live", "stream": "main"})
	dev.expectNone(TypeStreamStop, 3*opts.IdleStopTimeout)
	if p, _ := rec.counts(); p != 2 {
		t.Fatalf("recorder pushing = %d, want 2", p)
	}
}
