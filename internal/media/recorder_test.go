package media

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeEngine 模拟媒体引擎的录制启停接口，记录调用顺序。
type fakeEngine struct {
	srv *httptest.Server

	mu    sync.Mutex
	calls []string // "start:<channel>:<format>" / "stop:<channel>"
	fail  bool
}

func newFakeEngine(t *testing.T) *fakeEngine {
	t.Helper()
	f := &fakeEngine{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		fail := f.fail
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"code":500,"msg":"engine busy"}`))
			return
		}
		switch r.URL.Path {
		case "/index/api/storage/record/start":
			ch := r.URL.Query().Get("channel")
			format := r.URL.Query().Get("format")
			f.mu.Lock()
			f.calls = append(f.calls, "start:"+ch+":"+format)
			f.mu.Unlock()
			_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
		case "/index/api/storage/record/stop":
			ch := r.URL.Query().Get("channel")
			f.mu.Lock()
			f.calls = append(f.calls, "stop:"+ch)
			f.mu.Unlock()
			_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeEngine) got() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeEngine) setFail(v bool) {
	f.mu.Lock()
	f.fail = v
	f.mu.Unlock()
}

func TestRecorderStartsAndStopsPerChannel(t *testing.T) {
	engine := newFakeEngine(t)
	client := NewClient(strings.TrimPrefix(engine.srv.URL, "http://"), "")
	rec := NewRecorder(client, FormatFMP4)

	// 同一通道两路流先后上线：录制任务只启动一次；第二路下线不减计数。
	rec.StreamPushing("dev1", "live", "main")
	rec.StreamPushing("dev1", "live", "main")
	rec.StreamIdle("dev1", "live", "main")

	want := []string{"start:main:3"}
	if got := engine.got(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("after 2 pushing + 1 idle: got %v, want %v", got, want)
	}

	// 最后一路流下线才停止录制。
	rec.StreamIdle("dev1", "live", "main")
	want = append(want, "stop:main")
	if got := engine.got(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("after final idle: got %v, want %v", got, want)
	}

	// 再次上线重新启动；不同通道互不影响。
	rec.StreamPushing("dev1", "live", "main")
	rec.StreamPushing("dev1", "live", "sub")
	rec.StreamIdle("dev1", "live", "sub")
	want = append(want, "start:main:3", "start:sub:3", "stop:sub")
	if got := engine.got(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("multi-channel: got %v, want %v", got, want)
	}
	// 回收 main，避免影响后续断言顺序。
	rec.StreamIdle("dev1", "live", "main")
}

func TestRecorderStartFailureStillTracksAndStops(t *testing.T) {
	engine := newFakeEngine(t)
	client := NewClient(strings.TrimPrefix(engine.srv.URL, "http://"), "")
	rec := NewRecorder(client, 0) // format<=0 回落 fMP4

	engine.setFail(true)
	rec.StreamPushing("dev1", "live", "main") // 启动失败：只告警
	engine.setFail(false)

	// 失败后计数仍然保留，下线时会尝试停止（引擎侧幂等）。
	rec.StreamIdle("dev1", "live", "main")
	got := engine.got()
	want := []string{"stop:main"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("after start failure + idle: got %v, want %v", got, want)
	}

	// 恢复后再次上线使用默认格式 3（fMP4）。
	rec.StreamPushing("dev1", "live", "main")
	got = engine.got()
	want = append(want, "start:main:3")
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("after recovery: got %v, want %v", got, want)
	}
}
