package auth

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestIssueVerifyRoundTrip(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789")
	now := time.Unix(1700000000, 0)
	tok, err := Issue(secret, RoleDevice, "door-1", time.Hour, now)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if !strings.HasPrefix(tok, "zc1.") {
		t.Fatalf("token prefix: %q", tok)
	}
	c, err := Verify(secret, tok, now.Add(30*time.Minute))
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if c.Role != RoleDevice || c.Sub != "door-1" {
		t.Fatalf("claims = %+v", c)
	}
	if !c.AllowsRole(RoleDevice) {
		t.Fatalf("device token should allow device role")
	}
	if c.AllowsRole(RoleViewer) {
		t.Fatalf("device token must not allow viewer role")
	}
}

func TestVerifyExpiredAndTampered(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789")
	now := time.Unix(1700000000, 0)
	tok, _ := Issue(secret, RoleViewer, "", time.Minute, now)
	if _, err := Verify(secret, tok, now.Add(2*time.Minute)); err != ErrExpired {
		t.Fatalf("want ErrExpired, got %v", err)
	}
	if _, err := Verify([]byte("another-secret-another-secret"), tok, now); err != ErrSignature {
		t.Fatalf("want ErrSignature, got %v", err)
	}
	if _, err := Verify(secret, tok+"x", now); err != ErrMalformed && err != ErrSignature {
		t.Fatalf("want malformed/signature, got %v", err)
	}
	if _, err := Verify(secret, "garbage", now); err != ErrMalformed {
		t.Fatalf("want ErrMalformed, got %v", err)
	}
}

func TestAdminTokenAllowsAllRoles(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789")
	now := time.Unix(1700000000, 0)
	tok, err := Issue(secret, RoleAdmin, "", 0, now) // 0 = 永不过期
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	c, err := Verify(secret, tok, now.Add(100*365*24*time.Hour))
	if err != nil {
		t.Fatalf("verify forever token: %v", err)
	}
	if !c.AllowsRole(RoleDevice) || !c.AllowsRole(RoleViewer) {
		t.Fatalf("admin should allow all roles")
	}
}

func TestIssueRejectsBadRole(t *testing.T) {
	if _, err := Issue([]byte("x"), "root", "", time.Hour, time.Now()); !errors.Is(err, ErrRole) {
		t.Fatalf("want ErrRole, got %v", err)
	}
	if _, err := Issue(nil, RoleViewer, "", time.Hour, time.Now()); err == nil {
		t.Fatalf("empty secret should fail")
	}
}

func TestDeriveMediaToken(t *testing.T) {
	a := DeriveMediaToken([]byte("secret-a"))
	b := DeriveMediaToken([]byte("secret-a"))
	c := DeriveMediaToken([]byte("secret-b"))
	if !strings.HasPrefix(a, "zmg1.") {
		t.Fatalf("media token prefix: %q", a)
	}
	if a != b {
		t.Fatalf("derive must be deterministic")
	}
	if a == c {
		t.Fatalf("different auth.secret must yield different media token")
	}
}
