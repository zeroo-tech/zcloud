package signaling

import (
	"log/slog"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/zeroo-tech/zcloud/internal/auth"
)

const (
	wsWriteWait  = 10 * time.Second
	wsPongWait   = 90 * time.Second
	wsPingPeriod = 25 * time.Second
	// sendQueueCap 每连接出站队列上限；满视为慢客户端直接断开（对应 C 版不阻塞
	// 全局锁的投递模型）。
	sendQueueCap = 256
)

// 连接角色（与 C 版 SIG_ROLE_* 对齐）。
const (
	roleNone = iota
	roleDevice
	roleViewer
)

// devStream 设备 hello 里声明的单路流。
type devStream struct {
	stream    string
	video     string
	audio     string
	aiCapable bool
}

// subEntry 观看者对某路流的订阅。
type subEntry struct {
	app    string
	stream string
	ai     bool
}

// conn 是一条信令 WebSocket 连接。除 auth 字段（构造后只读）外，其余可变字段
// 全部由 Hub.mu 保护。
type conn struct {
	hub  *Hub
	ws   *websocket.Conn
	send chan []byte
	done chan struct{}
	once sync.Once

	remote string // 对端地址（日志用）
	host   string // 握手 Host，用于 public_url 为空时推导 whip/whep 地址
	scheme string // 握手协议 http/https
	claims *auth.Claims

	// ── 以下字段由 Hub.mu 保护 ──
	sessionID    string
	role         int
	deviceID     string
	app          string
	streams      []devStream
	p2pCapable   bool
	subs         map[string]*subEntry // key: app+"\x00"+stream
	lastSeen     time.Time
	closing      bool
	slowDropSent bool
}

func newConn(h *Hub, ws *websocket.Conn) *conn {
	c := &conn{
		hub:      h,
		ws:       ws,
		send:     make(chan []byte, sendQueueCap),
		done:     make(chan struct{}),
		remote:   ws.RemoteAddr().String(),
		lastSeen: time.Now(),
		subs:     make(map[string]*subEntry),
	}
	return c
}

func subKey(app, stream string) string { return app + "\x00" + stream }

// enqueue 投递一条已编码消息；队列满时异步断开连接（不阻塞调用方/全局锁）。
func (c *conn) enqueue(data []byte) {
	select {
	case <-c.done:
	case c.send <- data:
	default:
		go c.hub.dropSlow(c)
	}
}

// close 关闭底层连接并通知写协程退出；可重复调用。
func (c *conn) close() {
	c.once.Do(func() {
		close(c.done)
		_ = c.ws.Close()
	})
}

// writePump 独占 ws 写端：出站消息 + 周期 ping。
func (c *conn) writePump() {
	ping := time.NewTicker(wsPingPeriod)
	defer func() {
		ping.Stop()
		c.close()
	}()
	for {
		select {
		case data := <-c.send:
			_ = c.ws.SetWriteDeadline(time.Now().Add(wsWriteWait))
			if err := c.ws.WriteMessage(websocket.TextMessage, data); err != nil {
				return
			}
		case <-ping.C:
			_ = c.ws.SetWriteDeadline(time.Now().Add(wsWriteWait))
			if err := c.ws.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		case <-c.done:
			return
		}
	}
}

// readPump 读循环：解析信封并交给 Hub 分发，直到连接断开。
func (c *conn) readPump() {
	c.ws.SetReadLimit(MaxFrameBytes)
	_ = c.ws.SetReadDeadline(time.Now().Add(wsPongWait))
	c.ws.SetPongHandler(func(string) error {
		return c.ws.SetReadDeadline(time.Now().Add(wsPongWait))
	})
	for {
		mt, data, err := c.ws.ReadMessage()
		if err != nil {
			return
		}
		if mt != websocket.TextMessage {
			continue
		}
		_ = c.ws.SetReadDeadline(time.Now().Add(wsPongWait))
		m, err := DecodeMessage(data)
		if err != nil {
			slog.Debug("信令帧解析失败", "remote", c.remote, "err", err)
			continue
		}
		c.hub.handleMessage(c, m)
	}
}
