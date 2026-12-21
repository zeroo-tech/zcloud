package media

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// Supervisor 守护 zmedia-fusion 子进程：异常退出自动重启（指数退避，稳定运行后重置）。
type Supervisor struct {
	bin    string
	config string
	log    string

	mu      sync.Mutex
	cmd     *exec.Cmd
	running bool
	started bool
	stopCh  chan struct{}
	doneCh  chan struct{}
}

// NewSupervisor 构造守护器。bin 为 zmedia-fusion 路径，config 为生成的
// runtime_zms.ini，log 为子进程日志文件。
func NewSupervisor(bin, config, logPath string) *Supervisor {
	// 子进程 cwd 是 bin 所在目录，这里统一转成绝对路径，避免相对路径解析歧义。
	if abs, err := filepath.Abs(bin); err == nil {
		bin = abs
	}
	if abs, err := filepath.Abs(config); err == nil {
		config = abs
	}
	if logPath != "" {
		if abs, err := filepath.Abs(logPath); err == nil {
			logPath = abs
		}
	}
	return &Supervisor{
		bin:    bin,
		config: config,
		log:    logPath,
		stopCh: make(chan struct{}),
		doneCh: make(chan struct{}),
	}
}

// Start 启动守护循环（非阻塞）。
func (s *Supervisor) Start() {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return
	}
	s.started = true
	s.mu.Unlock()
	go s.loop()
}

// Stop 优雅停止子进程并等待守护循环退出。
func (s *Supervisor) Stop() {
	s.mu.Lock()
	if !s.started {
		s.mu.Unlock()
		return
	}
	select {
	case <-s.stopCh:
	default:
		close(s.stopCh)
	}
	cmd := s.cmd
	s.mu.Unlock()

	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		select {
		case <-s.doneCh:
		case <-timer.C:
			slog.Warn("媒体子进程未在 5s 内退出，强制结束", "pid", cmd.Process.Pid)
			_ = cmd.Process.Kill()
			<-s.doneCh
		}
		return
	}
	<-s.doneCh
}

// Running 返回子进程当前是否存活。
func (s *Supervisor) Running() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running
}

func (s *Supervisor) stopped() bool {
	select {
	case <-s.stopCh:
		return true
	default:
		return false
	}
}

func (s *Supervisor) loop() {
	defer close(s.doneCh)
	backoff := time.Second
	for {
		if s.stopped() {
			return
		}
		runStart := time.Now()
		err := s.runOnce()
		if s.stopped() {
			return
		}
		if runStart.Add(time.Minute).Before(time.Now()) {
			backoff = time.Second // 稳定运行过，重置退避
		}
		slog.Warn("媒体子进程退出，准备重启", "err", err, "backoff", backoff.String())
		select {
		case <-s.stopCh:
			return
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

// runOnce 拉起一次子进程并阻塞到其退出。
func (s *Supervisor) runOnce() error {
	binDir := filepath.Dir(s.bin)
	if s.log != "" {
		if err := os.MkdirAll(filepath.Dir(s.log), 0o755); err != nil {
			return fmt.Errorf("创建日志目录失败: %w", err)
		}
	}
	logf, err := os.OpenFile(s.log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("打开子进程日志失败: %w", err)
	}
	defer logf.Close()

	cmd := exec.Command(s.bin, "--config", s.config, "--log", s.log)
	// 与既有部署脚本一致：工作目录在 bin 所在目录，LD_LIBRARY_PATH 指向同目录取 .so，
	// 模块按 <exe>/modules 自动加载。
	cmd.Dir = binDir
	// zmedia-fusion 自己写 --log 文件；stdout 丢弃避免重复行，stderr 兜底接住
	// 启动期错误（配置解析失败等走 stderr）。
	cmd.Stdout = io.Discard
	cmd.Stderr = logf
	ldPath := binDir
	if old := os.Getenv("LD_LIBRARY_PATH"); old != "" {
		ldPath += ":" + old
	}
	cmd.Env = replaceEnv(os.Environ(), "LD_LIBRARY_PATH", ldPath)

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动媒体子进程失败: %w", err)
	}
	s.mu.Lock()
	s.cmd = cmd
	s.running = true
	s.mu.Unlock()
	slog.Info("媒体子进程已启动", "pid", cmd.Process.Pid, "bin", s.bin)

	err = cmd.Wait()
	s.mu.Lock()
	s.running = false
	s.cmd = nil
	s.mu.Unlock()
	return err
}

// replaceEnv 返回把 key 替换为 value 后的环境变量副本。
func replaceEnv(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if len(kv) >= len(prefix) && kv[:len(prefix)] == prefix {
			continue
		}
		out = append(out, kv)
	}
	return append(out, prefix+value)
}

// WaitReady 轮询媒体引擎健康接口直到就绪或超时（启动后调用）。
func WaitReady(ctx context.Context, client *Client, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if err := client.Health(ctx); err == nil {
			return nil
		} else if time.Now().After(deadline) {
			return fmt.Errorf("等待媒体引擎就绪超时（%s）: %w", timeout, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
}
