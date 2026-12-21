// Package auth 实现 zcloud 的 HMAC 签名 token。
//
// token 形式：zc1.<payload>.<signature>
//
//	payload   = base64url(无填充) of JSON {"role":"viewer","sub":"alice","iat":...,"exp":...}
//	signature = base64url(无填充) of HMAC-SHA256(secret, "zc1."+payload)
//
// 角色：device（设备端，WS 信令与 WHIP 推流）、viewer（观看端/页面）、admin（两者皆可）。
// exp=0 表示永不过期（仅 CLI 显式签发长期设备 token 时使用）。
package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// RoleDevice 设备端。
	RoleDevice = "device"
	// RoleViewer 观看端（浏览器页面）。
	RoleViewer = "viewer"
	// RoleAdmin 管理/调试，拥有 device 与 viewer 的全部权限。
	RoleAdmin = "admin"

	prefix = "zc1."
)

// 校验错误（调用方据此返回 401/403）。
var (
	ErrMalformed = errors.New("token 格式非法")
	ErrSignature = errors.New("token 签名不匹配")
	ErrExpired   = errors.New("token 已过期")
	ErrRole      = errors.New("token 角色不允许")
	ErrTTL       = errors.New("token 必须有有效期")
)

// Claims 是 token 载荷。
type Claims struct {
	Role  string `json:"role"`
	Sub   string `json:"sub,omitempty"`
	Scope string `json:"scope,omitempty"` // 短时票据的作用域，如 whep:live/main
	Iat   int64  `json:"iat"`
	Exp   int64  `json:"exp"` // unix 秒；0=永不过期
}

// ValidRole 判断角色名是否合法。
func ValidRole(role string) bool {
	return role == RoleDevice || role == RoleViewer || role == RoleAdmin
}

// Issue 签发 token。ttl<=0 且 allowForever 时 exp=0（永不过期）。
//
// 策略（安全设计 M1）：viewer token 必须有有效期——浏览器/人员持有的凭证一旦
// 泄露要能自然过期；device/admin 允许 exp=0（设备无法自动续期，需配合轮换 secret
// 吊销；admin 仅限运维受控环境，CLI 会提示）。
func Issue(secret []byte, role, sub string, ttl time.Duration, now time.Time) (string, error) {
	if len(secret) == 0 {
		return "", errors.New("签发密钥为空")
	}
	if !ValidRole(role) {
		return "", fmt.Errorf("%w: %q", ErrRole, role)
	}
	if role == RoleViewer && ttl <= 0 {
		return "", fmt.Errorf("%w：viewer token 需指定 --ttl（如 24h）", ErrTTL)
	}
	c := Claims{Role: role, Sub: sub, Iat: now.Unix()}
	if ttl > 0 {
		c.Exp = now.Add(ttl).Unix()
	}
	return encode(secret, c)
}

// IssueScoped 签发带作用域的短时票据，用于把播放权限收窄到单路流，例如
// scope = "whep:live/main"。票据与普通 token 同格式，有效期必须给定。
func IssueScoped(secret []byte, role, sub, scope string, ttl time.Duration,
	now time.Time) (string, error) {
	if len(secret) == 0 {
		return "", errors.New("签发密钥为空")
	}
	if !ValidRole(role) {
		return "", fmt.Errorf("%w: %q", ErrRole, role)
	}
	if ttl <= 0 {
		return "", ErrTTL
	}
	c := Claims{Role: role, Sub: sub, Scope: scope, Iat: now.Unix(),
		Exp: now.Add(ttl).Unix()}
	return encode(secret, c)
}

func encode(secret []byte, c Claims) (string, error) {
	raw, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	body := base64.RawURLEncoding.EncodeToString(raw)
	return prefix + body + "." + sign(secret, prefix+body), nil
}

// Verify 校验 token 并返回载荷。不检查角色是否适合当前场景（由调用方判定）。
func Verify(secret []byte, token string, now time.Time) (*Claims, error) {
	if !strings.HasPrefix(token, prefix) {
		return nil, ErrMalformed
	}
	rest := token[len(prefix):]
	dot := strings.LastIndexByte(rest, '.')
	if dot <= 0 || dot == len(rest)-1 {
		return nil, ErrMalformed
	}
	body, sig := rest[:dot], rest[dot+1:]
	want := sign(secret, prefix+body)
	if !hmac.Equal([]byte(sig), []byte(want)) {
		return nil, ErrSignature
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return nil, ErrMalformed
	}
	var c Claims
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, ErrMalformed
	}
	if !ValidRole(c.Role) {
		return nil, ErrRole
	}
	if c.Role == RoleViewer && c.Exp == 0 {
		/* 旧版 CLI 可签发永不过期的 viewer token；策略收紧后一律拒绝，
		 * 让持有人重新按 TTL 签发（安全设计 M1）。 */
		return nil, ErrTTL
	}
	if c.Exp != 0 && now.Unix() >= c.Exp {
		return nil, ErrExpired
	}
	return &c, nil
}

// AllowsRole 判断 token 角色是否允许扮演 need 角色。
func (c *Claims) AllowsRole(need string) bool {
	if c.Role == RoleAdmin {
		return true
	}
	return c.Role == need
}

func sign(secret []byte, data string) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(data))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// DeriveMediaToken 由 auth.secret 派生网关内部推流凭据（形如 "zmg1.<hex>"）。
//
// signaling 通过 stream.start.token 下发给设备，设备 WHIP 推流时以
// Authorization: Bearer 原样回带；HTTP 入口仅对 /index/api/whip* 放行。
// 不单独配置、不落盘：轮换 auth.secret 即全部失效（设备重连时自动换新）。
func DeriveMediaToken(secret []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("zcloud/media-gateway/v1"))
	return "zmg1." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
