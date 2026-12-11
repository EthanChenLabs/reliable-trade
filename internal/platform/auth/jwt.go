// Package auth 实现 JWT（HS256）签发与校验，以及把租户、用户写入 context 的鉴权中间件。
//
// 规则见 ADR 0001：tenant_id 只来自已校验的 JWT（claim "tid"），请求参数、请求体与 Header
// 中的租户字段一律忽略。登录接口属于 user 模块，尚未实现；本地联调用 `go run ./cmd/devtool token` 签发令牌。
package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Claims 是本系统使用的 JWT 声明。
type Claims struct {
	Subject   string `json:"sub"` // 用户 ID（十进制字符串）
	TenantID  uint64 `json:"tid"`
	IssuedAt  int64  `json:"iat,omitempty"`
	ExpiresAt int64  `json:"exp"`
}

// UserID 把 sub 解析为用户 ID。
func (c Claims) UserID() (uint64, error) {
	id, err := strconv.ParseUint(c.Subject, 10, 64)
	if err != nil || id == 0 {
		return 0, errors.New("auth: invalid sub")
	}
	return id, nil
}

// ErrInvalidToken 表示令牌格式、签名或有效期不合法。具体原因只写日志，不返回给客户端。
var ErrInvalidToken = errors.New("auth: invalid token")

// Verifier 用一个 HS256 密钥签发和校验令牌。
type Verifier struct {
	secret []byte
	now    func() time.Time
	leeway time.Duration
}

// NewHS256 创建 Verifier。密钥至少 32 字节。
func NewHS256(secret string) (*Verifier, error) {
	if len(secret) < 32 {
		return nil, errors.New("auth: secret must be at least 32 bytes")
	}
	return &Verifier{secret: []byte(secret), now: time.Now, leeway: 30 * time.Second}, nil
}

var (
	b64        = base64.RawURLEncoding
	hs256Head  = b64.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	errExpired = fmt.Errorf("%w: expired", ErrInvalidToken)
)

// Sign 签发令牌。
func (v *Verifier) Sign(c Claims) (string, error) {
	payload, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	signing := hs256Head + "." + b64.EncodeToString(payload)
	return signing + "." + b64.EncodeToString(v.mac(signing)), nil
}

// Verify 校验签名、算法与有效期，返回声明。只接受 HS256，拒绝 alg=none 等其他算法。
func (v *Verifier) Verify(token string) (Claims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return Claims{}, fmt.Errorf("%w: malformed", ErrInvalidToken)
	}
	var head struct {
		Alg string `json:"alg"`
	}
	hb, err := b64.DecodeString(parts[0])
	if err != nil || json.Unmarshal(hb, &head) != nil || head.Alg != "HS256" {
		return Claims{}, fmt.Errorf("%w: unsupported header", ErrInvalidToken)
	}
	sig, err := b64.DecodeString(parts[2])
	if err != nil || !hmac.Equal(sig, v.mac(parts[0]+"."+parts[1])) {
		return Claims{}, fmt.Errorf("%w: bad signature", ErrInvalidToken)
	}
	pb, err := b64.DecodeString(parts[1])
	if err != nil {
		return Claims{}, fmt.Errorf("%w: bad payload", ErrInvalidToken)
	}
	var c Claims
	if err := json.Unmarshal(pb, &c); err != nil {
		return Claims{}, fmt.Errorf("%w: bad payload", ErrInvalidToken)
	}
	if c.ExpiresAt == 0 || v.now().Add(-v.leeway).Unix() >= c.ExpiresAt {
		return Claims{}, errExpired
	}
	if c.TenantID == 0 {
		return Claims{}, fmt.Errorf("%w: missing tid", ErrInvalidToken)
	}
	if _, err := c.UserID(); err != nil {
		return Claims{}, fmt.Errorf("%w: missing sub", ErrInvalidToken)
	}
	return c, nil
}

func (v *Verifier) mac(s string) []byte {
	h := hmac.New(sha256.New, v.secret)
	h.Write([]byte(s))
	return h.Sum(nil)
}
