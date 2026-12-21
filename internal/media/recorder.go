package media

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/zeroo-tech/zcloud/internal/signaling"
)

// FormatFMP4 是存储模块的录制格式编码（1=ps，2=mp4，3=fmp4）。
const FormatFMP4 = 3

// Recorder 实现 signaling.RecorderHook：设备流推流上线时在媒体引擎上启动 fMP4
// 录制任务，流停止（或设备离线）时停止任务。
//
// 录制通道键（channel_key）直接取流名（设备 signaling.streams，如 main/sub），
// 录像目录为 <record.dir>/fmp4/<channel_key>/<日期>/<时分秒>/。
// Hub 的事件协程串行回调本类型，故这里可以同步做 HTTP（每次 5s 超时）。
type Recorder struct {
	client  *Client
	format  int
	mu      sync.Mutex
	pushing map[string]int // channel -> 正在推该流的流数（通常为 1）
}

// NewRecorder 构造录制管理器；format 取 FormatFMP4 等。
func NewRecorder(client *Client, format int) *Recorder {
	if format <= 0 {
		format = FormatFMP4
	}
	return &Recorder{client: client, format: format, pushing: make(map[string]int)}
}

var _ signaling.RecorderHook = (*Recorder)(nil)

// StreamPushing 某路流开始推流：该通道首个流上线时启动录制任务。
func (r *Recorder) StreamPushing(deviceID, app, stream string) {
	r.mu.Lock()
	r.pushing[stream]++
	first := r.pushing[stream] == 1
	r.mu.Unlock()
	if !first {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.client.RecordStart(ctx, stream, r.format); err != nil {
		// 任务已存在（auto_resume 恢复）也走这里，仅告警不致命。
		slog.Warn("启动云端录制失败", "channel", stream, "device", deviceID, "err", err)
		return
	}
	slog.Info("云端录制已启动", "channel", stream, "device", deviceID, "app", app)
}

// StreamIdle 某路流停推/设备离线：该通道没有推流中的流后停止录制任务。
func (r *Recorder) StreamIdle(deviceID, app, stream string) {
	r.mu.Lock()
	n := r.pushing[stream]
	if n > 1 {
		r.pushing[stream] = n - 1
		r.mu.Unlock()
		return
	}
	delete(r.pushing, stream)
	r.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.client.RecordStop(ctx, stream); err != nil {
		slog.Warn("停止云端录制失败", "channel", stream, "device", deviceID, "err", err)
		return
	}
	slog.Info("云端录制已停止", "channel", stream, "device", deviceID, "app", app)
}
