package user

import (
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/EthanChenLabs/reliable-trade/internal/platform/cache"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/httpserver"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/metrics"
)

const (
	requestsPerMinute  = 30
	maxClients         = 10000
	authRateLimitKey   = "rt:rl:auth:"
	authRateLimitFeat  = "auth_rate_limit"
	authRateLimitEvery = time.Minute
)

// rateLimit 使用单实例、固定一分钟窗口。限制记录总数，窗口结束后清除旧 IP。
type rateLimit struct {
	mu     sync.Mutex
	until  time.Time
	counts map[string]int
}

func (l *rateLimit) retryAfter(ip string, now time.Time) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !now.Before(l.until) {
		l.until = now.Add(time.Minute)
		l.counts = make(map[string]int)
	}
	n, exists := l.counts[ip]
	if n >= requestsPerMinute || (!exists && len(l.counts) >= maxClients) {
		return int((l.until.Sub(now) + time.Second - 1) / time.Second)
	}
	l.counts[ip] = n + 1
	return 0
}

func (m *Module) throttle(c *gin.Context) {
	ip := c.ClientIP()
	var seconds int
	if m.deps != nil && m.deps.Redis != nil {
		sec, err := m.deps.Redis.FixedWindowAllow(c.Request.Context(), authRateLimitKey+ip, requestsPerMinute, authRateLimitEvery)
		if err == nil {
			metrics.RedisOperations.WithLabelValues(authRateLimitFeat, "ok").Inc()
			seconds = sec
		} else {
			metrics.RedisOperations.WithLabelValues(authRateLimitFeat, "fallback").Inc()
			metrics.RedisFallbacks.WithLabelValues(authRateLimitFeat, cache.FallbackReason(err)).Inc()
			seconds = m.limit.retryAfter(ip, time.Now())
		}
	} else {
		seconds = m.limit.retryAfter(ip, time.Now())
	}
	if seconds > 0 {
		c.Header("Retry-After", strconv.Itoa(seconds))
		httpserver.WriteError(c, httpserver.NewError(http.StatusTooManyRequests, "RATE_LIMITED", "try again later"))
		return
	}
	c.Next()
}
