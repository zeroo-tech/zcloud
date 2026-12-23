// Package httpx 组装对外唯一的 HTTP 入口：
//
//	/ws             信令 WebSocket（token 鉴权后交给 signaling.Hub）
//	/api/*          页面 REST 接口（api.Server，token 鉴权）
//	/index/api/*    媒体引擎反代（127.0.0.1 回环，token 或媒体内部密钥鉴权）
//	/zcs_server/*   fMP4 录像 HLS 文件反代（同上）
//	/               静态页面（无需鉴权，页面自己保存并携带 token）
package httpx

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zeroo-tech/zcloud/internal/api"
	"github.com/zeroo-tech/zcloud/internal/auth"
	"github.com/zeroo-tech/zcloud/internal/config"
	"github.com/zeroo-tech/zcloud/internal/signaling"
)

type ctxKey string

const claimsKey ctxKey = "claims"

// Server 汇总所有 HTTP 处理逻辑。
type Server struct {
	cfg        *config.Config
	hub        *signaling.Hub
	api        *api.Server
	secret     []byte
	mediaToken string
	proxy      *httputil.ReverseProxy
	webDir     string
}

// New 构造 HTTP 入口。
func New(cfg *config.Config, hub *signaling.Hub, apiSrv *api.Server) *Server {
	s := &Server{
		cfg:        cfg,
		hub:        hub,
		api:        apiSrv,
		secret:     []byte(cfg.Auth.Secret),
		mediaToken: auth.DeriveMediaToken([]byte(cfg.Auth.Secret)),
		webDir:     cfg.Server.WebDir,
	}
	s.proxy = s.newProxy()
	return s
}

func (s *Server) newProxy() *httputil.ReverseProxy {
	target := &url.URL{Scheme: "http", Host: config.DialAddr(s.cfg.Media.HTTPAddr)}
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = target.Host
			// 媒体引擎配置了 [api] secret 时，由网关统一补上 secret 参数
			// （反代前已做过用户鉴权，浏览器/设备无需知道该密钥）。
			if sec := s.cfg.Media.APISecret; sec != "" {
				q := pr.Out.URL.Query()
				q.Set("secret", sec)
				pr.Out.URL.RawQuery = q.Encode()
			}
		},
		FlushInterval: 100 * time.Millisecond,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			slog.Warn("媒体引擎反代失败", "path", r.URL.Path, "err", err)
			writeJSON(w, http.StatusBadGateway, map[string]any{
				"code": http.StatusBadGateway, "message": "媒体引擎不可用",
			})
		},
	}
}

// Handler 返回总入口 Handler。
func (s *Server) Handler() http.Handler {
	apiMux := http.NewServeMux()
	s.api.Register(apiMux)
	apiMux.Handle("/index/api/", s.proxy)
	apiMux.Handle("/zcs_server/", s.proxy)

	root := http.NewServeMux()
	wsPath := s.cfg.Signaling.Path
	root.HandleFunc(wsPath, s.handleWS)
	// /api/health 不鉴权：供部署健康检查与负载均衡探活（不泄露敏感信息）。
	root.Handle("/api/health", apiMux)
	root.Handle("/api/", s.requireAuth(apiMux))
	root.Handle("/index/api/", s.corsMedia(s.requireAuth(apiMux)))
	root.Handle("/zcs_server/", s.requireAuth(apiMux))
	root.Handle("/", s.staticHandler())
	return s.logRequests(root)
}

// ── 鉴权 ──────────────────────────────────────────────────────────────────

// tokenFromRequest 从 Authorization: Bearer 或 ?token= 取 token。
func tokenFromRequest(r *http.Request) string {
	if a := r.Header.Get("Authorization"); len(a) > 7 && strings.EqualFold(a[:7], "Bearer ") {
		return strings.TrimSpace(a[7:])
	}
	return r.URL.Query().Get("token")
}

// mediaSecretAllowed 允许设备用 stream.start 下发的网关推流凭据（auth.DeriveMediaToken
// 派生，与 auth.secret 绑定）代替用户 token 调 WHIP 推流，仅限 /index/api/whip*。
// 观看端（WHEP）与其余接口一律用各自的 zc1 token。
func (s *Server) mediaSecretAllowed(r *http.Request, token string) bool {
	if s.mediaToken == "" || token == "" {
		return false
	}
	if subtle.ConstantTimeCompare([]byte(token), []byte(s.mediaToken)) != 1 {
		return false
	}
	return strings.HasPrefix(r.URL.Path, "/index/api/whip")
}

// corsMedia 给 /index/api/* 补跨域头。设备本地管理页（板子 IP）看实时画面时，
// 浏览器从板子页面跨域 POST /index/api/whep，需要 CORS 预检与 Location 暴露；
// 鉴权照旧由内层 requireAuth 负责（OPTIONS 预检不携带凭据，直接放行）。
func (s *Server) corsMedia(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Access-Control-Expose-Headers", "Location")
		if r.Method == http.MethodOptions {
			h.Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
			if reqH := r.Header.Get("Access-Control-Request-Headers"); reqH != "" {
				h.Set("Access-Control-Allow-Headers", reqH)
			}
			h.Set("Access-Control-Max-Age", "600")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// scopedAllowed 校验带作用域的短时票据：scope 形如 whep:<app>/<stream>，
// 只对 /index/api/whep 放行，且必须与该请求的 app/stream 查询参数一致。
func scopedAllowed(claims *auth.Claims, r *http.Request) bool {
	if claims.Scope == "" {
		return true
	}
	if !strings.HasPrefix(r.URL.Path, "/index/api/whep") {
		return false
	}
	q := r.URL.Query()
	app, stream := q.Get("app"), q.Get("stream")
	if app == "" || stream == "" {
		return false
	}
	return claims.Scope == "whep:"+app+"/"+stream
}

func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := tokenFromRequest(r)
		var claims *auth.Claims
		if s.mediaSecretAllowed(r, token) {
			claims = &auth.Claims{Role: auth.RoleDevice, Sub: "media"}
		} else {
			c, err := auth.Verify(s.secret, token, time.Now())
			if err != nil {
				slog.Warn("鉴权拒绝", "path", r.URL.Path, "remote", r.RemoteAddr, "err", err)
				writeJSON(w, http.StatusUnauthorized, map[string]any{
					"code": http.StatusUnauthorized, "message": "unauthorized: " + err.Error(),
				})
				return
			}
			if !scopedAllowed(c, r) {
				slog.Warn("票据作用域不符", "path", r.URL.Path, "scope", c.Scope,
					"remote", r.RemoteAddr)
				writeJSON(w, http.StatusUnauthorized, map[string]any{
					"code": http.StatusUnauthorized, "message": "unauthorized: scope mismatch",
				})
				return
			}
			claims = c
		}
		ctx := context.WithValue(r.Context(), claimsKey, claims)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	token := tokenFromRequest(r)
	claims, err := auth.Verify(s.secret, token, time.Now())
	if err != nil {
		slog.Warn("WS 握手鉴权拒绝", "remote", r.RemoteAddr, "err", err)
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"code": http.StatusUnauthorized, "message": "unauthorized: " + err.Error(),
		})
		return
	}
	s.hub.HandleWS(w, r, claims)
}

// ── 静态页面 ──────────────────────────────────────────────────────────────

func (s *Server) staticHandler() http.Handler {
	fs := http.FileServer(http.Dir(s.webDir))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		// 禁止目录列表：只有根路径 "/" 允许映射到 index.html。
		if strings.HasSuffix(r.URL.Path, "/") && r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Path != "/" {
			clean := filepath.Clean("/" + r.URL.Path)
			full := filepath.Join(s.webDir, filepath.FromSlash(clean))
			if st, err := os.Stat(full); err == nil && st.IsDir() {
				http.NotFound(w, r)
				return
			}
		}
		// 页面资源更新频繁，禁用强缓存，避免升级后浏览器用旧 JS。
		w.Header().Set("Cache-Control", "no-cache")
		fs.ServeHTTP(w, r)
	})
}

// ── 日志中间件 ────────────────────────────────────────────────────────────

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(p)
}

// Unwrap 让 http.ResponseController（Flush/Hijack）能取到底层连接。
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Hijack 透传给底层连接：WebSocket 升级依赖它。
func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("底层 ResponseWriter 不支持 Hijack")
	}
	conn, rw, err := h.Hijack()
	if err == nil {
		w.status = http.StatusSwitchingProtocols
	}
	return conn, rw, err
}

func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r)
		if sw.status == 0 {
			sw.status = http.StatusOK
		}
		// 静态资源与健康检查降级为 debug，减少日志噪声。
		if strings.HasPrefix(r.URL.Path, "/api/health") || (!strings.HasPrefix(r.URL.Path, "/api/") &&
			!strings.HasPrefix(r.URL.Path, "/index/api/") && !strings.HasPrefix(r.URL.Path, "/zcs_server/") &&
			r.URL.Path != s.cfg.Signaling.Path) {
			slog.Debug("http", "method", r.Method, "path", r.URL.Path, "status", sw.status,
				"ms", time.Since(start).Milliseconds(), "remote", r.RemoteAddr)
			return
		}
		slog.Info("http", "method", r.Method, "path", r.URL.Path, "status", sw.status,
			"ms", time.Since(start).Milliseconds(), "remote", r.RemoteAddr)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
