package signaling

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/zeroo-tech/zcloud/internal/auth"
)

func deviceClaims(sub string) *auth.Claims {
	return &auth.Claims{Role: auth.RoleDevice, Sub: sub, Iat: time.Now().Unix()}
}

// 防重放：同一 msg.id 在窗口内只放行一次；空 id 不判断；窗口过期后可再次通过。
func TestReplayWindow(t *testing.T) {
	c := &conn{replay: make(map[string]time.Time)}
	now := time.Unix(1700000000, 0)
	if c.isReplay("", now) {
		t.Fatalf("empty id must never be treated as replay")
	}
	if c.isReplay("m-1", now) {
		t.Fatalf("first occurrence must pass")
	}
	if !c.isReplay("m-1", now.Add(59*time.Second)) {
		t.Fatalf("duplicate within window must be dropped")
	}
	if c.isReplay("m-1", now.Add(wsReplayWindow+time.Second)) {
		t.Fatalf("same id after window must pass again")
	}
	if c.isReplay("m-2", now) {
		t.Fatalf("different id must pass")
	}
}

// 入站限流：突发额度用完后丢包，按时间恢复。
func TestMessageRateLimit(t *testing.T) {
	c := &conn{rateTokens: wsMsgBurst, rateLast: time.Unix(1700000000, 0)}
	now := time.Unix(1700000000, 0)
	for i := 0; i < wsMsgBurst; i++ {
		if !c.allowRate(now) {
			t.Fatalf("burst message %d should pass", i)
		}
	}
	if c.allowRate(now) {
		t.Fatalf("over burst must be dropped")
	}
	// 1 秒后恢复 32 条额度。
	later := now.Add(time.Second)
	if !c.allowRate(later) {
		t.Fatalf("token should refill after 1s")
	}
}

// Origin 白名单：配置域名放行，其他域名拒绝；无 Origin（设备）放行。
func TestOriginWhitelist(t *testing.T) {
	hub := NewHub(Options{AllowedOrigins: []string{"cam.example.com", "*.lan"}})
	t.Cleanup(hub.Close)
	cases := []struct {
		origin string
		want   bool
	}{
		{"", true},
		{"http://cam.example.com", true},
		{"https://cam.example.com", true},
		{"https://evil.example.com", false},
		{"http://board.lan:8080", true},
		{"https://evil.lanx", false},
	}
	for _, tc := range cases {
		if got := hub.originAllowed(tc.origin); got != tc.want {
			t.Errorf("origin %q: got %v want %v", tc.origin, got, tc.want)
		}
	}
}

// Origin 不在白名单时握手被拒（HTTP 403），在白名单内可建连。
func TestOriginWhitelistHandshake(t *testing.T) {
	hub := NewHub(Options{AllowedOrigins: []string{"cam.example.com"}})
	t.Cleanup(hub.Close)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hub.HandleWS(w, r, deviceClaims("d1"))
	}))
	t.Cleanup(srv.Close)
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	dial := func(origin string) (*websocket.Conn, int, error) {
		h := http.Header{}
		if origin != "" {
			h.Set("Origin", origin)
		}
		ws, resp, err := websocket.DefaultDialer.Dial(wsURL, h)
		code := 0
		if resp != nil {
			code = resp.StatusCode
		}
		return ws, code, err
	}

	ws, _, err := dial("http://cam.example.com")
	if err != nil {
		t.Fatalf("allowed origin should connect: %v", err)
	}
	_ = ws.Close()

	_, code, err := dial("http://evil.example.com")
	if err == nil || code != http.StatusForbidden {
		t.Fatalf("denied origin: err=%v code=%d, want 403", err, code)
	}
}

// Host 白名单：伪造握手 Host 时媒体地址回落到白名单首项；白名单内原样使用。
func TestBuildMediaURLHostWhitelist(t *testing.T) {
	hub := NewHub(Options{AllowedHosts: []string{"cam.example.com:8089"}})
	t.Cleanup(hub.Close)

	evil := &conn{host: "evil.example.com:8089", scheme: "http"}
	if got := hub.buildMediaURL(evil, true, "live", "main"); !strings.HasPrefix(got, "http://cam.example.com:8089/") {
		t.Fatalf("forged host should fall back: %s", got)
	}
	good := &conn{host: "cam.example.com:8089", scheme: "http"}
	if got := hub.buildMediaURL(good, true, "live", "main"); !strings.HasPrefix(got, "http://cam.example.com:8089/") {
		t.Fatalf("allowed host should pass: %s", got)
	}
}
