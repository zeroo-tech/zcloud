// Package signaling 用 Go 重写 zeroo 统一信令 v1（替代 C 版 modules/signaling）。
//
// 协议与 zeroo-media-fusion/libs/zsignal/include/zsignal/proto.h 逐字段对齐：
//
//	信封：{"v":1,"type":"...","id":"...","ref":null,"ts":<ms>,"payload":{...}}
//	传输：WebSocket 文本帧，单帧上限 256KB。
//
// 本文件只放信封、消息类型常量与通用 payload 读取工具；状态机在 hub.go，
// 设备/观看者/控制/TURN 的分发在 handlers.go、p2p.go。
package signaling

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"time"
)

// ProtocolVersion 协议版本号（信封 v 字段）。
const ProtocolVersion = 1

// MaxFrameBytes 单帧上限，与 zsig 的 ZSIG_MAX_FRAME 一致。
const MaxFrameBytes = 256 * 1024

// 消息类型常量（与 proto.h 完全一致）。
const (
	TypeDeviceHello     = "device.hello"
	TypeDeviceWelcome   = "device.welcome"
	TypeHeartbeat       = "heartbeat"
	TypeHeartbeatAck    = "heartbeat.ack"
	TypeStreamStart     = "stream.start"
	TypeStreamStop      = "stream.stop"
	TypeStreamStarted   = "stream.started"
	TypeStreamStopped   = "stream.stopped"
	TypeAIDetect        = "ai.detect"
	TypeAISubscribe     = "ai.subscribe"
	TypeAIUnsubscribe   = "ai.unsubscribe"
	TypeControlReq      = "control.request"
	TypeControlResponse = "control.response"
	TypeControlEvent    = "control.event"
	TypeTurnCreds       = "turn.credentials"

	TypeP2PRequest   = "p2p.request"
	TypeP2POffer     = "p2p.offer"
	TypeP2PAnswer    = "p2p.answer"
	TypeP2PCandidate = "p2p.candidate"
	TypeP2PStop      = "p2p.stop"
	TypeP2PClosed    = "p2p.closed"

	TypeViewerHello       = "viewer.hello"
	TypeViewerList        = "viewer.list"
	TypeStreamList        = "stream.list"
	TypeViewerSubscribe   = "viewer.subscribe"
	TypeViewerSubscribed  = "viewer.subscribed"
	TypeViewerUnsubscribe = "viewer.unsubscribe"
	TypeStreamState       = "stream.state"

	TypeError = "error"
	TypePing  = "ping"
	TypePong  = "pong"
)

// Message 是信令信封。
type Message struct {
	V       int             `json:"v"`
	Type    string          `json:"type"`
	ID      string          `json:"id,omitempty"`
	Ref     string          `json:"ref,omitempty"`
	TS      int64           `json:"ts"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// EncodeMessage 构造并编码一条出站消息。payload 可以是 nil、json.RawMessage、
// 结构体或 map；nil 时不带 payload 字段。
func EncodeMessage(typ, id, ref string, payload any) ([]byte, error) {
	m := Message{
		V:    ProtocolVersion,
		Type: typ,
		ID:   id,
		Ref:  ref,
		TS:   time.Now().UnixMilli(),
	}
	switch p := payload.(type) {
	case nil:
	case json.RawMessage:
		if len(p) > 0 {
			m.Payload = p
		}
	default:
		raw, err := json.Marshal(p)
		if err != nil {
			return nil, err
		}
		m.Payload = raw
	}
	return json.Marshal(m)
}

// DecodeMessage 解析入站帧；要求 JSON 对象且带非空 type。
func DecodeMessage(data []byte) (*Message, error) {
	if len(data) == 0 || len(data) > MaxFrameBytes {
		return nil, errors.New("帧为空或超过上限")
	}
	var m Message
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("信封解析失败: %w", err)
	}
	if m.Type == "" {
		return nil, errors.New("缺少 type 字段")
	}
	return &m, nil
}

// payloadField 取出 payload 对象中的某个字段（原始 JSON）。
func payloadField(raw json.RawMessage, key string) (json.RawMessage, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, false
	}
	v, ok := obj[key]
	if !ok || len(v) == 0 || string(v) == "null" {
		return nil, false
	}
	return v, true
}

// PayloadString 取字符串字段；不存在或类型不符返回 ""。
func PayloadString(raw json.RawMessage, key string) string {
	v, ok := payloadField(raw, key)
	if !ok {
		return ""
	}
	var s string
	if err := json.Unmarshal(v, &s); err != nil {
		return ""
	}
	return s
}

// PayloadBool 取布尔字段（兼容 0/1 数字），缺省返回 def。
func PayloadBool(raw json.RawMessage, key string, def bool) bool {
	v, ok := payloadField(raw, key)
	if !ok {
		return def
	}
	var b bool
	if err := json.Unmarshal(v, &b); err == nil {
		return b
	}
	var n float64
	if err := json.Unmarshal(v, &n); err == nil {
		return n != 0
	}
	return def
}

// PayloadObject 取嵌套对象原始 JSON；不存在或不是对象返回 nil。
func PayloadObject(raw json.RawMessage, key string) json.RawMessage {
	v, ok := payloadField(raw, key)
	if !ok {
		return nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(v, &obj); err != nil {
		return nil
	}
	return v
}

// cloneObject 拷贝一个 JSON 对象并追加/覆盖指定字符串字段（返回新的 RawMessage）。
// 输入不是对象时返回 nil。
func cloneObject(raw json.RawMessage) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil
	}
	return obj
}

// errorPayload 构造统一 error payload：{code, message, ref}。
func errorPayload(code int, message, ref string) json.RawMessage {
	p := struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Ref     string `json:"ref,omitempty"`
	}{Code: code, Message: message, Ref: ref}
	raw, _ := json.Marshal(p)
	return raw
}

var idSeq atomic.Uint64

// newID 生成进程内唯一的消息 id。
func newID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("s%s-%s", hex.EncodeToString(b[:]), formatSeq(idSeq.Add(1)))
}

func formatSeq(v uint64) string {
	const digits = "0123456789abcdefghijklmnopqrstuvwxyz"
	var buf [13]byte
	i := len(buf)
	for {
		i--
		buf[i] = digits[v%36]
		v /= 36
		if v == 0 {
			break
		}
	}
	return string(buf[i:])
}
