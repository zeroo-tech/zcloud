package httpx

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zeroo-tech/zcloud/internal/api"
	"github.com/zeroo-tech/zcloud/internal/auth"
	"github.com/zeroo-tech/zcloud/internal/config"
	"github.com/zeroo-tech/zcloud/internal/media"
	"github.com/zeroo-tech/zcloud/internal/signaling"
)

const testSecret = "0123456789abcdef0123456789abcdef"

// upstream 模拟内嵌媒体引擎：记录收到的请求，按路径返回固定 JSON。
type upstream struct {
	srv *httptest.Server

	mu     sync.Mutex
	reqs   []*http.Request
	bodies []string
}

func newUpstream(t *testing.T) *upstream {
	t.Helper()
	u := &upstream{}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.reqs = append(u.reqs, r.Clone(r.Context()))
		u.bodies = append(u.bodies, string(b))
		u.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/index/api/storage/record/query":
			_, _ = w.Write([]byte(`{"code":0,"data":{"total":2,"segments":[` +
				`{"channel":"ch1","slot":1,"object":42,"format":3,"locator":"","start":1000,"end":4000,"size":1234},` +
				`{"channel":"ch1","slot":2,"object":43,"format":1,"locator":"","start":5000,"end":6000,"size":99}]}}`))
		default:
			_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
		}
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func (u *upstream) last() *http.Request {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.reqs) == 0 {
		return nil
	}
	return u.reqs[len(u.reqs)-1]
}

func (u *upstream) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.reqs)
}

func (u *upstream) host() string {
	return strings.TrimPrefix(u.srv.URL, "http://")
}

type testEnv struct {
	handler    http.Handler
	up         *upstream
	hub        *signaling.Hub
	mediaToken string
}

func newEnv(t *testing.T, up *upstream) *testEnv {
	t.Helper()
	webDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(webDir, "index.html"), []byte("<h1>home</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(webDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(webDir, "sub", "file.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}

	mediaToken := auth.DeriveMediaToken([]byte(testSecret))
	cfg := &config.Config{}
	cfg.Server.WebDir = webDir
	cfg.Auth.Secret = testSecret
	cfg.Media.HTTPAddr = up.host()
	cfg.Media.APISecret = "engine-secret"
	cfg.Signaling.Path = "/ws"

	hub := signaling.NewHub(signaling.Options{MediaSecret: mediaToken})
	t.Cleanup(hub.Close)

	mc := media.NewClient(cfg.Media.HTTPAddr, cfg.Media.APISecret)
	apiSrv := api.New(cfg, hub, mc, "test-version")
	srv := New(cfg, hub, apiSrv)
	return &testEnv{handler: srv.Handler(), up: up, hub: hub, mediaToken: mediaToken}
}

func viewerToken(t *testing.T) string {
	t.Helper()
	tok, err := auth.Issue([]byte(testSecret), auth.RoleViewer, "alice", time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func do(h http.Handler, method, target, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// ── 鉴权：/api/health 免鉴权，其余 /api/* 必须有效 token ───────────────────

func TestHealthIsPublicAndOthersRequireToken(t *testing.T) {
	env := newEnv(t, newUpstream(t))

	rec := do(env.handler, http.MethodGet, "/api/health", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("health without token: got %d, want 200", rec.Code)
	}
	var body struct {
		Code int `json:"code"`
		Data struct {
			OK        bool   `json:"ok"`
			Version   string `json:"version"`
			Signaling any    `json:"signaling"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("health body not JSON: %v", err)
	}
	if body.Code != 0 || !body.Data.OK || body.Data.Version != "test-version" {
		t.Fatalf("health body unexpected: %s", rec.Body.String())
	}
	// health 绕过鉴权：带坏 token 也应 200。
	if rec := do(env.handler, http.MethodGet, "/api/health", "garbage"); rec.Code != http.StatusOK {
		t.Fatalf("health with bad token: got %d, want 200", rec.Code)
	}

	cases := []struct {
		name  string
		token string
	}{
		{"no token", ""},
		{"garbage token", "not-a-token"},
		{"wrong signature", func() string {
			tok, _ := auth.Issue([]byte("another-secret-0123456789abcdef"), auth.RoleViewer, "x", time.Hour, time.Now())
			return tok
		}()},
		{"expired", func() string {
			// 签发于 2 小时前、有效期 1 小时 → 已过期。
			tok, _ := auth.Issue([]byte(testSecret), auth.RoleViewer, "x", time.Hour, time.Now().Add(-2*time.Hour))
			return tok
		}()},
	}
	for _, c := range cases {
		rec := do(env.handler, http.MethodGet, "/api/streams", c.token)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: got %d, want 401", c.name, rec.Code)
		}
	}
	if env.up.count() != 2 {
		// 只有两次 health 的内部探测打到媒体引擎，被拒的请求不能透传
		t.Errorf("upstream requests = %d, want 2 (health only)", env.up.count())
	}

	// 有效 viewer token：header 与 ?token= 两种携带方式都可以。
	tok := viewerToken(t)
	if rec := do(env.handler, http.MethodGet, "/api/streams", tok); rec.Code != http.StatusOK {
		t.Errorf("streams with viewer token: got %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	if rec := do(env.handler, http.MethodGet, "/api/streams?token="+url.QueryEscape(tok), ""); rec.Code != http.StatusOK {
		t.Errorf("streams with query token: got %d, want 200", rec.Code)
	}
}

// ── 网关推流凭据只对 /index/api/whip* 放行 ───────────────────────────────

func TestMediaTokenOnlyAllowedOnWhip(t *testing.T) {
	env := newEnv(t, newUpstream(t))

	// 设备侧 WHIP 推流：media token 放行。
	rec := do(env.handler, http.MethodGet, "/index/api/whip?app=a&stream=b", env.mediaToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("whip with media token: got %d, want 200 (%s)", rec.Code, rec.Body.String())
	}

	denied := []struct {
		path  string
		token string
	}{
		{"/index/api/whep?app=a&stream=b", env.mediaToken}, // 观看端必须用自己的 zc1 token
		{"/api/streams", env.mediaToken},
		{"/zcs_server/hls/1/index.m3u8", env.mediaToken},
		{"/index/api/whip?app=a&stream=b", ""},
		{"/index/api/whip?app=a&stream=b", "zmg1.wrong"},
	}
	for _, c := range denied {
		rec := do(env.handler, http.MethodGet, c.path, c.token)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s with token %q: got %d, want 401", c.path, c.token, rec.Code)
		}
	}
}

// ── 反代：路径原样转发并统一补媒体引擎 secret ──────────────────────────────

func TestProxyForwardsPathAndInjectsSecret(t *testing.T) {
	up := newUpstream(t)
	env := newEnv(t, up)
	tok := viewerToken(t)

	rec := do(env.handler, http.MethodGet, "/index/api/media/list?foo=bar", tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("proxy media list: got %d (%s)", rec.Code, rec.Body.String())
	}
	got := up.last()
	if got == nil {
		t.Fatal("upstream received no request")
	}
	if got.URL.Path != "/index/api/media/list" {
		t.Errorf("forwarded path = %q, want /index/api/media/list", got.URL.Path)
	}
	if got.URL.Query().Get("secret") != "engine-secret" {
		t.Errorf("secret not injected: query=%q", got.URL.RawQuery)
	}
	if got.URL.Query().Get("foo") != "bar" {
		t.Errorf("original query lost: %q", got.URL.RawQuery)
	}
	if got.Host != up.host() {
		t.Errorf("forwarded Host = %q, want %q", got.Host, up.host())
	}

	rec = do(env.handler, http.MethodGet, "/zcs_server/hls/5/index.m3u8", tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("proxy hls file: got %d (%s)", rec.Code, rec.Body.String())
	}
	if got := up.last(); got == nil || got.URL.Path != "/zcs_server/hls/5/index.m3u8" {
		t.Errorf("hls path not forwarded intact")
	}
}

func TestProxyReturns502WhenMediaDown(t *testing.T) {
	dead := newUpstream(t)
	deadHost := dead.host()
	dead.srv.Close()

	up := newUpstream(t)
	env := newEnv(t, up)
	cfg := &config.Config{}
	cfg.Auth.Secret = testSecret
	cfg.Media.HTTPAddr = deadHost
	cfg.Signaling.Path = "/ws"
	mc := media.NewClient(deadHost, "")
	apiSrv := api.New(cfg, env.hub, mc, "test-version")
	srv := New(cfg, env.hub, apiSrv)

	rec := do(srv.Handler(), http.MethodGet, "/index/api/media/list", viewerToken(t))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("media down: got %d, want 502", rec.Code)
	}
	var body struct {
		Code int `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Code != http.StatusBadGateway {
		t.Errorf("502 body unexpected: %s", rec.Body.String())
	}
}

// ── /index/api/* 跨域：板子本地预览页（不同源）POST WHEP 需要 CORS ──────────

func TestMediaCorsForCrossOriginWhep(t *testing.T) {
	up := newUpstream(t)
	env := newEnv(t, up)
	tok := viewerToken(t)

	// 预检：无 token 也放行，只回 CORS 头，不落到媒体引擎。
	req := httptest.NewRequest(http.MethodOptions, "/index/api/whep?app=live&stream=main", nil)
	req.Header.Set("Origin", "http://192.168.1.12")
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Headers", "content-type")
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("preflight: got %d, want 204", rec.Code)
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Errorf("preflight allow-origin = %q", rec.Header().Get("Access-Control-Allow-Origin"))
	}
	if !strings.Contains(rec.Header().Get("Access-Control-Allow-Methods"), "POST") {
		t.Errorf("preflight allow-methods = %q", rec.Header().Get("Access-Control-Allow-Methods"))
	}
	if rec.Header().Get("Access-Control-Allow-Headers") != "content-type" {
		t.Errorf("preflight allow-headers = %q", rec.Header().Get("Access-Control-Allow-Headers"))
	}
	if up.count() != 0 {
		t.Errorf("preflight should not reach media engine, got %d reqs", up.count())
	}

	// 正式请求带 token：透传到引擎，响应带 CORS 头并暴露 Location。
	rec = do(env.handler, http.MethodPost,
		"/index/api/whep?app=live&stream=main&token="+url.QueryEscape(tok), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("whep post: got %d, want 200", rec.Code)
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Errorf("whep allow-origin = %q", rec.Header().Get("Access-Control-Allow-Origin"))
	}
	if !strings.Contains(rec.Header().Get("Access-Control-Expose-Headers"), "Location") {
		t.Errorf("whep expose-headers = %q", rec.Header().Get("Access-Control-Expose-Headers"))
	}
	if up.count() != 1 {
		t.Errorf("whep should reach media engine once, got %d", up.count())
	}

	// 无 token 的正式请求仍然 401（CORS 不放宽鉴权）。
	rec = do(env.handler, http.MethodPost, "/index/api/whep?app=live&stream=main", "")
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("whep without token: got %d, want 401", rec.Code)
	}
}

// ── WHEP 短时票据：绑定 app/stream，作用域外一律 401 ───────────────────────

func TestScopedWhepTicket(t *testing.T) {
	up := newUpstream(t)
	env := newEnv(t, up)
	ticket, err := auth.IssueScoped([]byte(testSecret), auth.RoleViewer, "whep",
		"whep:live/main", 10*time.Minute, time.Now())
	if err != nil {
		t.Fatalf("issue scoped: %v", err)
	}

	// 作用域内放行，且不落到非 WHEP 路径。
	rec := do(env.handler, http.MethodPost, "/index/api/whep?app=live&stream=main", ticket)
	if rec.Code != http.StatusOK {
		t.Fatalf("scoped ticket on whep: got %d, want 200", rec.Code)
	}

	// 资源路径（WHEP 会话 DELETE）带 app/stream 查询参数放行（页面停播时用）。
	rec = do(env.handler, http.MethodDelete,
		"/index/api/whep/whep1?app=live&stream=main", ticket)
	if rec.Code == http.StatusUnauthorized {
		t.Fatalf("scoped ticket on whep delete with app/stream: got 401, want passthrough")
	}

	// 同一票据换 stream 访问 → 401。
	rec = do(env.handler, http.MethodPost, "/index/api/whep?app=live&stream=sub", ticket)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("scoped ticket wrong stream: got %d, want 401", rec.Code)
	}

	// 票据不能用于其他接口。
	rec = do(env.handler, http.MethodGet, "/api/records?channel=live%2Fmain", ticket)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("scoped ticket on /api: got %d, want 401", rec.Code)
	}

	// 过渡期：无 scope 的 viewer token 仍可播放。
	rec = do(env.handler, http.MethodPost, "/index/api/whep?app=live&stream=main", viewerToken(t))
	if rec.Code != http.StatusOK {
		t.Fatalf("plain viewer token: got %d, want 200", rec.Code)
	}
}

// ── /api/records 契约：参数校验与返回字段形状（页面直接依赖） ────────────────

func TestRecordsContract(t *testing.T) {
	env := newEnv(t, newUpstream(t))
	tok := viewerToken(t)

	for _, target := range []string{
		"/api/records?date=not-a-date",
		"/api/records?start=10&end=5",
		"/api/records?channel=../etc",
		"/api/records?start=1&end=" + "9999999999999",
	} {
		if rec := do(env.handler, http.MethodGet, target, tok); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d, want 400", target, rec.Code)
		}
	}

	rec := do(env.handler, http.MethodGet, "/api/records?date=2026-12-21&channel=ch1", tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("records query: got %d (%s)", rec.Code, rec.Body.String())
	}
	var body struct {
		Code int `json:"code"`
		Data struct {
			Total int `json:"total"`
			Items []struct {
				ID          int64  `json:"id"`
				FormatName  string `json:"formatName"`
				DurationMs  int64  `json:"durationMs"`
				Playable    bool   `json:"playable"`
				PlaylistURL string `json:"playlistUrl"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("records body not JSON: %v", err)
	}
	if body.Code != 0 || body.Data.Total != 2 || len(body.Data.Items) != 2 {
		t.Fatalf("records body unexpected: %s", rec.Body.String())
	}
	fmp4, ps := body.Data.Items[0], body.Data.Items[1]
	if fmp4.ID != 42 || fmp4.FormatName != "fmp4" || fmp4.DurationMs != 3000 || !fmp4.Playable ||
		fmp4.PlaylistURL != "/zcs_server/hls/42/index.m3u8" {
		t.Errorf("fmp4 item unexpected: %+v", fmp4)
	}
	if ps.ID != 43 || ps.FormatName != "ps" || ps.DurationMs != 1000 || ps.Playable ||
		ps.PlaylistURL != "" {
		t.Errorf("ps item unexpected: %+v", ps)
	}

	if rec := do(env.handler, http.MethodGet, "/api/records/42/playlist", tok); rec.Code != http.StatusOK {
		t.Errorf("playlist: got %d", rec.Code)
	}
	if rec := do(env.handler, http.MethodGet, "/api/records/abc/playlist", tok); rec.Code != http.StatusBadRequest {
		t.Errorf("playlist bad id: got %d, want 400", rec.Code)
	}
}

func TestControlErrors(t *testing.T) {
	env := newEnv(t, newUpstream(t))
	tok := viewerToken(t)

	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/control", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		env.handler.ServeHTTP(rec, req)
		return rec
	}
	if rec := post("{bad json"); rec.Code != http.StatusBadRequest {
		t.Errorf("control bad json: got %d, want 400", rec.Code)
	}
	if rec := post(`{"app":"live","stream":"ch1"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("control missing channel: got %d, want 400", rec.Code)
	}
	// 没有设备推流 → 设备离线 404。
	if rec := post(`{"app":"live","stream":"ch1","channel":"cam1","payload":{}}`); rec.Code != http.StatusNotFound {
		t.Errorf("control offline device: got %d, want 404 (%s)", rec.Code, rec.Body.String())
	}
}

// ── 静态页面：禁止目录列表，只接受 GET/HEAD ────────────────────────────────

func TestStaticHandler(t *testing.T) {
	env := newEnv(t, newUpstream(t))

	if rec := do(env.handler, http.MethodGet, "/", ""); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), "home") {
		t.Errorf("GET /: got %d", rec.Code)
	}
	if rec := do(env.handler, http.MethodGet, "/", ""); rec.Header().Get("Cache-Control") != "no-cache" {
		t.Errorf("missing no-cache header")
	}
	if rec := do(env.handler, http.MethodGet, "/sub/file.txt", ""); rec.Code != http.StatusOK {
		t.Errorf("GET static file: got %d", rec.Code)
	}
	if rec := do(env.handler, http.MethodGet, "/sub/", ""); rec.Code != http.StatusNotFound {
		t.Errorf("directory listing must be 404, got %d", rec.Code)
	}
	if rec := do(env.handler, http.MethodGet, "/sub", ""); rec.Code != http.StatusNotFound {
		t.Errorf("directory path must be 404, got %d", rec.Code)
	}
	if rec := do(env.handler, http.MethodGet, "/missing.html", ""); rec.Code != http.StatusNotFound {
		t.Errorf("missing file must be 404, got %d", rec.Code)
	}
	// POST 到 "/" 必须 405。
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("x"))
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /: got %d, want 405", rec.Code)
	}
	// 路径穿越不能读到 webDir 之外的文件。
	req = httptest.NewRequest(http.MethodGet, "/../../../../etc/passwd", nil)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code == http.StatusOK && strings.Contains(rec.Body.String(), "root:") {
		t.Errorf("path traversal leaked /etc/passwd")
	}
}
