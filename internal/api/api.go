// Package api 提供页面用的 REST 接口（/api/*），与旧路径 /index/api/signaling/* 兼容接口。
// 鉴权由外层 httpx 中间件完成，进入这里时调用方已通过 token 校验。
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/zeroo-tech/zcloud/internal/config"
	"github.com/zeroo-tech/zcloud/internal/media"
	"github.com/zeroo-tech/zcloud/internal/signaling"
)

const (
	// maxQueryRangeMs 录像查询最大时间跨度（31 天）。
	maxQueryRangeMs = 31 * 24 * 3600 * 1000
	// controlTimeoutHTTP HTTP 控制接口等待设备应答的上限。
	controlTimeoutHTTP = 32 * time.Second
)

// Server 是 /api/* 的处理器集合。
type Server struct {
	cfg     *config.Config
	hub     *signaling.Hub
	media   *media.Client
	version string
	started time.Time
}

// New 构造 API 处理器；version 仅用于 /api/health 展示。
func New(cfg *config.Config, hub *signaling.Hub, mc *media.Client, version string) *Server {
	return &Server{cfg: cfg, hub: hub, media: mc, version: version, started: time.Now()}
}

// Register 把路由挂到 mux。
func (s *Server) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/health", s.handleHealth)
	mux.HandleFunc("GET /api/streams", s.handleStreams)
	mux.HandleFunc("GET /api/records", s.handleRecords)
	mux.HandleFunc("GET /api/records/{id}/playlist", s.handleRecordPlaylist)
	mux.HandleFunc("POST /api/control", s.handleControl)
	mux.HandleFunc("GET /api/turn", s.handleTurn)
	// 兼容旧信令服务的查询路径，返回 Go Hub 的统计/流表。
	mux.HandleFunc("GET /index/api/signaling/stats", s.handleSignalingStats)
	mux.HandleFunc("GET /index/api/signaling/streams", s.handleSignalingStreams)
}

// ── JSON 响应工具 ─────────────────────────────────────────────────────────

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeOK(w http.ResponseWriter, data any) {
	writeJSON(w, http.StatusOK, map[string]any{"code": 0, "data": data})
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"code": status, "message": msg})
}

// ── /api/health ───────────────────────────────────────────────────────────

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	mediaOK := true
	mediaErr := ""
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.media.Health(ctx); err != nil {
		mediaOK = false
		mediaErr = err.Error()
	}
	writeOK(w, map[string]any{
		"ok":        mediaOK,
		"version":   s.version,
		"uptimeMs":  time.Since(s.started).Milliseconds(),
		"signaling": s.hub.Snapshot(),
		"media": map[string]any{
			"ok":       mediaOK,
			"error":    mediaErr,
			"httpAddr": s.cfg.Media.HTTPAddr,
		},
	})
}

// ── /api/streams ──────────────────────────────────────────────────────────

type streamItem struct {
	signaling.StreamInfo
	Online bool `json:"online"`
}

func (s *Server) handleStreams(w http.ResponseWriter, r *http.Request) {
	list := s.hub.Streams()
	online := map[string]bool{}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if got, err := s.media.MediaOnline(ctx); err == nil {
		online = got
	} else {
		slog.Debug("查询媒体在线列表失败", "err", err)
	}
	out := make([]streamItem, 0, len(list))
	for _, it := range list {
		out = append(out, streamItem{StreamInfo: it, Online: online[it.App+"/"+it.Stream]})
	}
	writeOK(w, map[string]any{"streams": out})
}

// ── /api/records ──────────────────────────────────────────────────────────

type recordItem struct {
	ID          int64  `json:"id"`
	Channel     string `json:"channel"`
	Format      int    `json:"format"`
	FormatName  string `json:"formatName"`
	StartMs     int64  `json:"startMs"`
	EndMs       int64  `json:"endMs"`
	DurationMs  int64  `json:"durationMs"`
	Bytes       int64  `json:"bytes"`
	Playable    bool   `json:"playable"`
	PlaylistURL string `json:"playlistUrl,omitempty"`
}

func formatName(format int) string {
	switch format {
	case 1:
		return "ps"
	case 2:
		return "mp4"
	case 3:
		return "fmp4"
	default:
		return fmt.Sprintf("fmt%d", format)
	}
}

// parseRecordRange 解析 ?date=YYYY-MM-DD 或 ?start=&end=（毫秒时间戳）。
func parseRecordRange(r *http.Request, now time.Time) (int64, int64, error) {
	q := r.URL.Query()
	if d := q.Get("date"); d != "" {
		t, err := time.ParseInLocation("2006-01-02", d, time.Local)
		if err != nil {
			return 0, 0, fmt.Errorf("date 格式应为 YYYY-MM-DD")
		}
		return t.UnixMilli(), t.Add(24 * time.Hour).UnixMilli(), nil
	}
	end := now.UnixMilli()
	start := end - 24*3600*1000
	if v := q.Get("end"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			return 0, 0, fmt.Errorf("end 非法")
		}
		end = n
		start = end - 24*3600*1000
	}
	if v := q.Get("start"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			return 0, 0, fmt.Errorf("start 非法")
		}
		start = n
	}
	if start > end {
		return 0, 0, fmt.Errorf("start 不能大于 end")
	}
	if end-start > maxQueryRangeMs {
		return 0, 0, fmt.Errorf("查询跨度不能超过 31 天")
	}
	return start, end, nil
}

func validChannel(c string) bool {
	if c == "" {
		return true
	}
	if len(c) > 64 {
		return false
	}
	for _, r := range c {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			r == '_' || r == '-' || r == '.') {
			return false
		}
	}
	return true
}

func (s *Server) handleRecords(w http.ResponseWriter, r *http.Request) {
	channel := r.URL.Query().Get("channel")
	if !validChannel(channel) {
		writeErr(w, http.StatusBadRequest, "channel 含非法字符")
		return
	}
	start, end, err := parseRecordRange(r, time.Now())
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	segs, err := s.media.RecordQuery(ctx, channel, start, end)
	if err != nil {
		slog.Warn("录像查询失败", "err", err)
		writeErr(w, http.StatusBadGateway, "录像查询失败: "+err.Error())
		return
	}
	items := make([]recordItem, 0, len(segs))
	for _, seg := range segs {
		item := recordItem{
			ID:         seg.Object,
			Channel:    seg.Channel,
			Format:     seg.Format,
			FormatName: formatName(seg.Format),
			StartMs:    seg.Start,
			EndMs:      seg.End,
			DurationMs: seg.End - seg.Start,
			Bytes:      seg.Size,
			Playable:   seg.Format == 3,
		}
		if item.Playable {
			item.PlaylistURL = fmt.Sprintf("/zcs_server/hls/%d/index.m3u8", seg.Object)
		}
		items = append(items, item)
	}
	writeOK(w, map[string]any{
		"channel": channel,
		"startMs": start,
		"endMs":   end,
		"total":   len(items),
		"items":   items,
	})
}

func (s *Server) handleRecordPlaylist(w http.ResponseWriter, r *http.Request) {
	idStr := r.PathValue("id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "录像 id 非法")
		return
	}
	writeOK(w, map[string]any{
		"id":          id,
		"url":         fmt.Sprintf("/zcs_server/hls/%d/index.m3u8", id),
		"contentType": "application/vnd.apple.mpegurl",
	})
}

// ── /api/control ──────────────────────────────────────────────────────────

func (s *Server) handleControl(w http.ResponseWriter, r *http.Request) {
	var req struct {
		App     string          `json:"app"`
		Stream  string          `json:"stream"`
		Channel string          `json:"channel"`
		Payload json.RawMessage `json:"payload"`
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "读取请求体失败")
		return
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	if req.Channel == "" {
		writeErr(w, http.StatusBadRequest, "channel 必填")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), controlTimeoutHTTP)
	defer cancel()
	resp, err := s.hub.Control(ctx, req.App, req.Stream, req.Channel, req.Payload)
	if err != nil {
		switch {
		case errors.Is(err, signaling.ErrBadRequest):
			writeErr(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, signaling.ErrDeviceOffline):
			writeErr(w, http.StatusNotFound, err.Error())
		case errors.Is(err, signaling.ErrTooManyPending):
			writeErr(w, http.StatusServiceUnavailable, err.Error())
		case errors.Is(err, context.DeadlineExceeded):
			writeErr(w, http.StatusGatewayTimeout, "设备应答超时")
		default:
			writeErr(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	writeOK(w, resp)
}

// ── /api/turn ─────────────────────────────────────────────────────────────

func (s *Server) handleTurn(w http.ResponseWriter, r *http.Request) {
	user := r.URL.Query().Get("user")
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	data, err := s.media.TurnCredentials(ctx, user, 0)
	if err != nil {
		slog.Warn("TURN 凭证签发失败", "err", err)
		writeErr(w, http.StatusNotFound, "turn not configured: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"code": 0, "data": data})
}

// ── /index/api/signaling/stats|streams ────────────────────────────────────

func (s *Server) handleSignalingStats(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(s.hub.StatsJSON())
}

func (s *Server) handleSignalingStreams(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(s.hub.StreamsJSON())
}
