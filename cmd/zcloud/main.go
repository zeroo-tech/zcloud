// zcloud：zeroo 云端一体服务（Go 信令 + 页面 + 内嵌媒体引擎守护 + 云端录制回放）。
//
// 用法：
//
//	zcloud serve -c conf/zcloud.toml      启动服务（默认子命令）
//	zcloud token -c ... --role viewer ... 签发 HMAC token
//	zcloud check -c ...                   校验配置并打印生成的媒体引擎 ini
//	zcloud version
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/zeroo-tech/zcloud/internal/api"
	"github.com/zeroo-tech/zcloud/internal/auth"
	"github.com/zeroo-tech/zcloud/internal/config"
	"github.com/zeroo-tech/zcloud/internal/httpx"
	"github.com/zeroo-tech/zcloud/internal/media"
	"github.com/zeroo-tech/zcloud/internal/signaling"
)

// version 由构建脚本通过 -ldflags "-X main.version=..." 注入。
var version = "dev"

func main() {
	args := os.Args[1:]
	cmd := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd = args[0]
		args = args[1:]
	}
	var err error
	switch cmd {
	case "serve":
		err = runServe(args)
	case "token":
		err = runToken(args)
	case "check":
		err = runCheck(args)
	case "version":
		fmt.Println("zcloud", version)
	default:
		err = fmt.Errorf("未知子命令 %q（支持 serve|token|check|version）", cmd)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "zcloud:", err)
		os.Exit(1)
	}
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	cfgPath := fs.String("c", "./conf/zcloud.toml", "配置文件路径")
	_ = fs.Parse(args)

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	cleanupLog, err := setupLogger(cfg)
	if err != nil {
		return err
	}
	defer cleanupLog()

	slog.Info("zcloud 启动", "version", version, "config", *cfgPath, "listen", cfg.Server.Listen)

	mc := media.NewClient(cfg.Media.HTTPAddr, cfg.Media.APISecret)
	var sup *media.Supervisor
	if cfg.Media.Enabled {
		if err := media.WriteRuntimeINI(cfg); err != nil {
			return fmt.Errorf("生成媒体引擎配置失败: %w", err)
		}
		slog.Info("媒体引擎运行时配置已生成", "path", cfg.Media.Config)
		sup = media.NewSupervisor(cfg.Media.Bin, cfg.Media.Config, cfg.Media.LogFile)
		sup.Start()
		readyCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		if err := media.WaitReady(readyCtx, mc, 15*time.Second); err != nil {
			// 引擎可能仍在启动，不阻塞信令/页面；健康接口会持续反映状态。
			slog.Warn("媒体引擎尚未就绪（继续启动页面与信令）", "err", err)
		} else {
			slog.Info("媒体引擎就绪", "httpAddr", cfg.Media.HTTPAddr)
		}
		cancel()
	}

	hubOpts := signaling.Options{
		HeartbeatSec:        cfg.Signaling.HeartbeatSec,
		IdleStopTimeout:     time.Duration(cfg.Signaling.IdleStopTimeoutSec) * time.Second,
		StartTimeout:        time.Duration(cfg.Signaling.StartTimeoutSec) * time.Second,
		ControlTimeout:      time.Duration(cfg.Signaling.ControlTimeoutSec) * time.Second,
		MaxViewersPerStream: cfg.Signaling.MaxViewersPerStream,
		MaxConnections:      cfg.Signaling.MaxConnections,
		AIDetectEnable:      cfg.Signaling.AIDetectEnable,
		AllowedOrigins:      cfg.Signaling.AllowedOrigins,
		AllowedHosts:        cfg.Signaling.AllowedHosts,
		MaxConnsPerIP:       cfg.Signaling.MaxConnsPerIP,
		MediaSecret:         auth.DeriveMediaToken([]byte(cfg.Auth.Secret)),
		AlwaysPush:          cfg.Record.Auto && cfg.Record.AlwaysOn,
		PublicURL:           cfg.Server.PublicURL,
		TurnCredentials: func(ctx context.Context, user string) (raw json.RawMessage, err error) {
			return mc.TurnCredentials(ctx, user, 0)
		},
		WhepTicket: func(app, stream string) (string, error) {
			return auth.IssueScoped([]byte(cfg.Auth.Secret), auth.RoleViewer, "whep",
				"whep:"+app+"/"+stream, 10*time.Minute, time.Now())
		},
	}
	if cfg.Record.Auto {
		hubOpts.Recorder = media.NewRecorder(mc, media.FormatFMP4)
	}
	hub := signaling.NewHub(hubOpts)

	apiSrv := api.New(cfg, hub, mc, version)
	httpSrv := &http.Server{
		Addr:              cfg.Server.Listen,
		Handler:           httpx.New(cfg, hub, apiSrv).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		if cfg.Server.TLSCert != "" {
			slog.Info("监听 HTTPS", "addr", cfg.Server.Listen)
			errCh <- httpSrv.ListenAndServeTLS(cfg.Server.TLSCert, cfg.Server.TLSKey)
		} else {
			slog.Info("监听 HTTP", "addr", cfg.Server.Listen)
			errCh <- httpSrv.ListenAndServe()
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	select {
	case sig := <-sigCh:
		slog.Info("收到退出信号，优雅停止", "signal", sig.String())
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			shutdown(hub, sup, nil)
			return fmt.Errorf("HTTP 服务异常退出: %w", err)
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	shutdown(hub, sup, func() {
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			slog.Warn("HTTP 优雅停止超时", "err", err)
		}
	})
	slog.Info("zcloud 已退出")
	return nil
}

// shutdown 按依赖顺序停止：HTTP 入口 → 信令（先通知录制停流）→ 媒体子进程。
func shutdown(hub *signaling.Hub, sup *media.Supervisor, stopHTTP func()) {
	if stopHTTP != nil {
		stopHTTP()
	}
	if hub != nil {
		hub.Close()
	}
	if sup != nil {
		sup.Stop()
	}
}

func runToken(args []string) error {
	fs := flag.NewFlagSet("token", flag.ExitOnError)
	cfgPath := fs.String("c", "./conf/zcloud.toml", "配置文件路径")
	role := fs.String("role", auth.RoleViewer, "角色：device|viewer|admin")
	sub := fs.String("sub", "", "主体：设备 token 填 deviceId；观看 token 可填用户名")
	ttlStr := fs.String("ttl", "", "有效期（如 24h、720h；never 表示永不过期；空=用配置 token_ttl）")
	_ = fs.Parse(args)

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	ttlText := *ttlStr
	if ttlText == "" {
		ttlText = cfg.Auth.TokenTTL
	}
	var ttl time.Duration
	if strings.EqualFold(ttlText, "never") || ttlText == "0" {
		ttl = 0
	} else {
		ttl, err = time.ParseDuration(ttlText)
		if err != nil || ttl < 0 {
			return fmt.Errorf("ttl 非法: %q", ttlText)
		}
	}
	tok, err := auth.Issue([]byte(cfg.Auth.Secret), *role, *sub, ttl, time.Now())
	if err != nil {
		return err
	}
	if ttl == 0 && *role != auth.RoleDevice {
		fmt.Fprintln(os.Stderr, "注意：签发了永不过期的 token，仅限受控运维环境；泄露后只能轮换 auth.secret 吊销")
	}
	fmt.Println(tok)
	return nil
}

func runCheck(args []string) error {
	fs := flag.NewFlagSet("check", flag.ExitOnError)
	cfgPath := fs.String("c", "./conf/zcloud.toml", "配置文件路径")
	_ = fs.Parse(args)

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	ini, err := media.BuildRuntimeINI(cfg)
	if err != nil {
		return err
	}
	fmt.Println("配置校验通过。生成的媒体引擎运行时配置如下（实际运行时写入 media.config）：")
	fmt.Println("----------------------------------------------------------------------")
	fmt.Print(string(ini))
	return nil
}

func setupLogger(cfg *config.Config) (func(), error) {
	level := slog.LevelInfo
	switch cfg.Log.Level {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	var w io.Writer = os.Stderr
	cleanup := func() {}
	if cfg.Log.File != "" {
		if err := os.MkdirAll(dirOf(cfg.Log.File), 0o755); err != nil {
			return nil, fmt.Errorf("创建日志目录失败: %w", err)
		}
		f, err := os.OpenFile(cfg.Log.File, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return nil, fmt.Errorf("打开日志文件失败: %w", err)
		}
		w = io.MultiWriter(os.Stderr, f)
		cleanup = func() { _ = f.Close() }
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: level})))
	return cleanup, nil
}

func dirOf(path string) string {
	i := strings.LastIndexByte(path, '/')
	if i <= 0 {
		return "."
	}
	return path[:i]
}
