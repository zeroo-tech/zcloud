package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const minimalTOML = `
[server]
listen = "0.0.0.0:80"
public_url = "https://cam.example.com"

[auth]
secret = "unit-test-secret-0123456789"

[media]
public_ip = "1.2.3.4"

[record]
dir = "/tmp/zcloud-record"
capacity_gb = 30
retention_days = 3
`

func writeTemp(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "zcloud.toml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadAppliesDefaults(t *testing.T) {
	cfg, err := Load(writeTemp(t, minimalTOML))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Signaling.Path != "/ws" || cfg.Signaling.HeartbeatSec != 15 {
		t.Fatalf("signaling defaults not applied: %+v", cfg.Signaling)
	}
	if !cfg.Media.Enabled || cfg.Media.HTTPAddr != "0.0.0.0:8080" {
		t.Fatalf("media defaults not applied: %+v", cfg.Media)
	}
	if !cfg.Media.Turn.Enable || cfg.Media.Turn.Port != 3478 {
		t.Fatalf("turn defaults not applied: %+v", cfg.Media.Turn)
	}
	if cfg.MediaPublicIP() != "1.2.3.4" {
		t.Fatalf("MediaPublicIP = %q", cfg.MediaPublicIP())
	}
	if cfg.PublicHost() != "cam.example.com" {
		t.Fatalf("PublicHost = %q", cfg.PublicHost())
	}
}

func TestLoadRejectsUnknownKey(t *testing.T) {
	_, err := Load(writeTemp(t, minimalTOML+"\n[server]\nliste = \":1\"\n"))
	if err == nil {
		t.Fatalf("expected unknown key error")
	}
}

func TestValidateRejectsWeakSecret(t *testing.T) {
	_, err := Load(writeTemp(t, strings.Replace(minimalTOML, "unit-test-secret-0123456789", "short", 1)))
	if err == nil || !strings.Contains(err.Error(), "auth.secret") {
		t.Fatalf("expected auth.secret error, got %v", err)
	}
}

func TestValidateRejectsBadFormat(t *testing.T) {
	bad := strings.Replace(minimalTOML, "capacity_gb = 30", "capacity_gb = 30\ndefault_format = \"avi\"", 1)
	_, err := Load(writeTemp(t, bad))
	if err == nil || !strings.Contains(err.Error(), "default_format") {
		t.Fatalf("expected default_format error, got %v", err)
	}
}

func TestDialAddrNormalizesWildcard(t *testing.T) {
	cases := map[string]string{
		"0.0.0.0:8080":   "127.0.0.1:8080",
		":8080":          "127.0.0.1:8080",
		"[::]:8080":      "127.0.0.1:8080",
		"127.0.0.1:8080": "127.0.0.1:8080",
		"10.0.0.5:8080":  "10.0.0.5:8080",
	}
	for in, want := range cases {
		if got := DialAddr(in); got != want {
			t.Errorf("DialAddr(%q) = %q, want %q", in, got, want)
		}
	}
}
