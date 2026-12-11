// Package idempotency 处理客户端幂等键（Idempotency-Key 请求头）与请求指纹。
//
// 约定（见 docs/architecture/state-machines.md 第 2 节"创建"）：
//   - 幂等键按租户唯一，持久化在业务表的唯一键上（如 orders (tenant_id, idempotency_key)），
//     不依赖 Redis 等易失存储，进程重启、发布中断后仍然有效；
//   - 同一个键、同样的请求体 → 返回第一次的结果；同一个键、不同请求体 → 422，防止客户端误用。
package idempotency

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"regexp"

	"github.com/gin-gonic/gin"

	"github.com/EthanChenLabs/reliable-trade/internal/platform/httpserver"
)

// Header 是幂等键请求头。ReplayedHeader 在返回已有结果时置为 "true"。
const (
	Header         = "Idempotency-Key"
	ReplayedHeader = "Idempotent-Replayed"
)

var validKey = regexp.MustCompile(`^[A-Za-z0-9_.:-]{8,64}$`)

// 幂等相关错误。
var (
	ErrMissingKey = httpserver.NewError(http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED",
		"Idempotency-Key header is required (8-64 chars: letters, digits, _ . : -)")
	ErrKeyReused = httpserver.NewError(http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED",
		"Idempotency-Key was already used with a different request body")
)

// Key 读取并校验请求头中的幂等键。
func Key(c *gin.Context) (string, error) {
	k := c.GetHeader(Header)
	if !validKey.MatchString(k) {
		return "", ErrMissingKey
	}
	return k, nil
}

// Fingerprint 返回规范化请求的 SHA-256（十六进制）。调用方负责先把请求规范化（排序、合并），
// 使语义相同的请求得到相同指纹。
func Fingerprint(normalized any) string {
	b, err := json.Marshal(normalized)
	if err != nil {
		panic("idempotency: fingerprint of unmarshalable value: " + err.Error())
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
