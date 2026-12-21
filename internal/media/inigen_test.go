package media

import (
	"strings"
	"testing"

	"github.com/zeroo-tech/zcloud/internal/config"
)

func TestBuildRuntimeINI(t *testing.T) {
	cfg := config.Default()
	cfg.Auth.Secret = "unit-test-secret-0123456789"
	cfg.Server.PublicURL = "https://cam.example.com"
	cfg.Media.PublicIP = "1.2.3.4"
	cfg.Record.Dir = "/opt/zcloud/data/record"

	raw, err := BuildRuntimeINI(&cfg)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	ini := string(raw)
	for _, want := range []string{
		"[signaling]\nenable = 0",
		"[webrtc]\nenable = 1",
		"[webrtc]\nenable = 1\n# WebRTC UDP 必须对外收流（HTTP 只绑回环），否则远端 ICE 打不通（媒体无流）。\nbind = 0.0.0.0",
		"[turn]\nenable = 1",
		"external_ip = 1.2.3.4",
		"realm = zeroo",
		"secret = ",
		"[storage]\nenable = 1",
		"dir = /opt/zcloud/data/record",
		"default_format = fmp4",
		"source = inproc",
		"http = 18090",
		"bind = 127.0.0.1",
		"[db]\nauto_resume = 1",
		"capacity_gb = 30",
		"retention_days = 3",
	} {
		if !strings.Contains(ini, want) {
			t.Errorf("generated ini missing %q\n---\n%s", want, ini)
		}
	}
}

func TestBuildRuntimeINITurnSecretRandomWhenUnset(t *testing.T) {
	cfg := config.Default()
	cfg.Auth.Secret = "unit-test-secret-0123456789"
	a, err := BuildRuntimeINI(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	b, err := BuildRuntimeINI(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	// 未配置 turn.secret 时每次生成随机值：两次生成内容应不同（secret 行不同）。
	if string(a) == string(b) {
		t.Fatalf("expected random turn secret when unset")
	}
	// 显式配置时保持稳定。
	cfg.Media.Turn.Secret = "fixed-turn-secret"
	c, _ := BuildRuntimeINI(&cfg)
	if !strings.Contains(string(c), "secret = fixed-turn-secret") {
		t.Fatalf("explicit turn secret not used")
	}
}
