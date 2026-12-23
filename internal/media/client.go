// Package media 封装 zcloud 与内嵌媒体引擎（zmedia-fusion 子进程）的交互：
// 子进程守护（proc.go）、运行时配置生成（inigen.go）、本地 HTTP 客户端（client.go）、
// 云端录制自动启停（recorder.go）。
package media

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/zeroo-tech/zcloud/internal/config"
)

// Client 访问媒体引擎本地 HTTP API（仅回环）。
type Client struct {
	base   string
	secret string // 媒体引擎 [api] secret；为空时引擎只接受回环请求
	hc     *http.Client
}

// NewClient 以 addr（如 0.0.0.0:8080）构造本地客户端；通配监听地址自动归一为 127.0.0.1。
// secret 对应 zcloud.toml 的 media.api_secret（为空表示引擎未开 secret）。
func NewClient(addr, secret string) *Client {
	addr = config.DialAddr(addr)
	if !strings.HasPrefix(addr, "http://") && !strings.HasPrefix(addr, "https://") {
		addr = "http://" + addr
	}
	return &Client{
		base:   strings.TrimRight(addr, "/"),
		secret: secret,
		hc:     &http.Client{Timeout: 8 * time.Second},
	}
}

type apiResp struct {
	Code int             `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

func (c *Client) getRaw(ctx context.Context, path string, q url.Values) ([]byte, error) {
	u := c.base + path
	if c.secret != "" {
		nq := make(url.Values, len(q)+1)
		for k, v := range q {
			nq[k] = v
		}
		nq.Set("secret", c.secret)
		q = nq
	}
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("媒体引擎请求失败 %s: %w", path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("媒体引擎 %s 返回 HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return body, nil
}

// getData 调用媒体引擎 API，校验 code==0 并返回 data 字段原始 JSON。
func (c *Client) getData(ctx context.Context, path string, q url.Values) (json.RawMessage, error) {
	body, err := c.getRaw(ctx, path, q)
	if err != nil {
		return nil, err
	}
	var r apiResp
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("媒体引擎 %s 响应非 JSON: %w", path, err)
	}
	if r.Code != 0 {
		return nil, fmt.Errorf("媒体引擎 %s 返回错误 code=%d msg=%s", path, r.Code, r.Msg)
	}
	return r.Data, nil
}

// Health 探测媒体引擎是否可服务。
func (c *Client) Health(ctx context.Context) error {
	_, err := c.getRaw(ctx, "/index/api/system/health", nil)
	return err
}

// TurnCredentials 签发 TURN 临时凭证，返回 data 对象原样 JSON
// （{username,password,realm,ttl,expiresAt}）。
func (c *Client) TurnCredentials(ctx context.Context, user string, ttlSec int) (json.RawMessage, error) {
	q := url.Values{}
	if user != "" {
		q.Set("user", user)
	}
	if ttlSec > 0 {
		q.Set("ttl", strconv.Itoa(ttlSec))
	}
	return c.getData(ctx, "/index/api/turn/credentials", q)
}

// RecordStart 在媒体引擎上为 channel 启动录制（format: 3=fmp4）。
func (c *Client) RecordStart(ctx context.Context, channel string, format int) error {
	q := url.Values{"channel": {channel}}
	if format > 0 {
		q.Set("format", strconv.Itoa(format))
	}
	_, err := c.getData(ctx, "/index/api/storage/record/start", q)
	return err
}

// RecordStop 停止 channel 的录制任务。
func (c *Client) RecordStop(ctx context.Context, channel string) error {
	_, err := c.getData(ctx, "/index/api/storage/record/stop", url.Values{"channel": {channel}})
	return err
}

// Segment 是录像库里的一段（对应存储模块 DB 的一个对象）。
type Segment struct {
	Channel string `json:"channel"`
	Slot    uint32 `json:"slot"`
	Object  int64  `json:"object"`
	Format  int    `json:"format"`
	Locator string `json:"locator"`
	Start   int64  `json:"start"`
	End     int64  `json:"end"`
	Size    int64  `json:"size"`
}

// RecordQuery 查询 [fromMs, toMs] 内的录像分段；channel 空表示全部通道。
func (c *Client) RecordQuery(ctx context.Context, channel string, fromMs, toMs int64) ([]Segment, error) {
	q := url.Values{"start": {strconv.FormatInt(fromMs, 10)}, "end": {strconv.FormatInt(toMs, 10)}}
	if channel != "" {
		q.Set("channel", channel)
	}
	data, err := c.getData(ctx, "/index/api/storage/record/query", q)
	if err != nil {
		return nil, err
	}
	var out struct {
		Total    int       `json:"total"`
		Segments []Segment `json:"segments"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("解析录像查询结果失败: %w", err)
	}
	return out.Segments, nil
}

// MediaOnline 返回媒体引擎当前在线源集合，key 为 "app/stream"。
func (c *Client) MediaOnline(ctx context.Context) (map[string]bool, error) {
	data, err := c.getData(ctx, "/index/api/media/list", nil)
	if err != nil {
		return nil, err
	}
	var items []struct {
		App    string `json:"app"`
		Stream string `json:"stream"`
	}
	if err := json.Unmarshal(data, &items); err != nil {
		return nil, fmt.Errorf("解析 media/list 失败: %w", err)
	}
	set := make(map[string]bool, len(items))
	for _, it := range items {
		set[it.App+"/"+it.Stream] = true
	}
	return set, nil
}
