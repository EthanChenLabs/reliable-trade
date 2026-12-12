package user

import (
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/EthanChenLabs/reliable-trade/internal/platform/httpserver"
)

const (
	requestsPerMinute = 30
	maxClients        = 10000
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
	if seconds := m.limit.retryAfter(c.ClientIP(), time.Now()); seconds > 0 {
		c.Header("Retry-After", strconv.Itoa(seconds))
		httpserver.WriteError(c, httpserver.NewError(http.StatusTooManyRequests, "RATE_LIMITED", "try again later"))
		return
	}
	c.Next()
}
