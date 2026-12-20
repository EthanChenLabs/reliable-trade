// Package health 提供存活（liveness）与就绪（readiness）检查。
//
//   - GET /healthz：进程存活即 200，不检查依赖（避免依赖抖动导致 Pod 被反复重启）。
//   - GET /readyz：必须依赖全部可用且未进入停机流程返回 200（可选依赖失败时 status="degraded" 但仍 200），
//     必须依赖失败或停机时返回 503，供 readiness 探针与网关摘流。
package health

import (
	"context"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
)

// CheckFunc 检查一个依赖，返回 nil 表示可用。
type CheckFunc func(ctx context.Context) error

type checkEntry struct {
	fn       CheckFunc
	optional bool
}

// Checker 汇总多个依赖检查。
type Checker struct {
	timeout  time.Duration
	mu       sync.RWMutex
	checks   map[string]checkEntry
	draining atomic.Bool
	// unready 记录最近一次就绪检查是否失败，供 CloseWhenUnready 使用，不额外发起检查。
	unready atomic.Bool
}

// New 创建 Checker，timeout 为单次 readiness 检查的总超时。
func New(timeout time.Duration) *Checker {
	return &Checker{timeout: timeout, checks: map[string]checkEntry{}}
}

// Add 注册一个必须依赖检查；失败时 /readyz 返回 503 并触发摘流。
func (c *Checker) Add(name string, fn CheckFunc) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.checks[name] = checkEntry{fn: fn}
}

// AddOptional 注册一个可降级依赖检查（如 Redis）。
// 失败时在 checks 中标记为 "degraded"、整体 status 为 "degraded"，但 /readyz 仍返回 200，不触发摘流。
func (c *Checker) AddOptional(name string, fn CheckFunc) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.checks[name] = checkEntry{fn: fn, optional: true}
}

// SetDraining 标记进入停机流程：此后 readiness 返回 503，让流量先摘除再关闭服务。
func (c *Checker) SetDraining() { c.draining.Store(true) }

// Result 是存活与就绪检查的响应体。
type Result struct {
	Status  string            `json:"status"`
	Version string            `json:"version,omitempty"`
	Checks  map[string]string `json:"checks,omitempty"`
}

// Check 并发执行所有检查。
func (c *Checker) Check(ctx context.Context) (Result, bool) {
	if c.draining.Load() {
		return Result{Status: "draining"}, false
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	c.mu.RLock()
	names := make([]string, 0, len(c.checks))
	for n := range c.checks {
		names = append(names, n)
	}
	sort.Strings(names)
	entries := make([]checkEntry, len(names))
	for i, n := range names {
		entries[i] = c.checks[n]
	}
	c.mu.RUnlock()

	errs := make([]error, len(names))
	var wg sync.WaitGroup
	for i := range names {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = entries[i].fn(ctx)
		}(i)
	}
	wg.Wait()

	res := Result{Status: "ok", Checks: make(map[string]string, len(names))}
	ok := true
	degraded := false
	for i, n := range names {
		if errs[i] != nil {
			// 只返回失败或降级状态，不回显错误详情（可能包含地址等内部信息）；详情写日志。
			if entries[i].optional {
				degraded = true
				res.Checks[n] = "degraded"
			} else {
				ok = false
				res.Checks[n] = "fail"
			}
		} else {
			res.Checks[n] = "ok"
		}
	}
	if !ok {
		res.Status = "unavailable"
	} else if degraded {
		res.Status = "degraded"
	}
	c.unready.Store(!ok)
	return res, ok
}

// Ready 返回最近一次就绪检查的结果；进入停机流程后恒为 false。
func (c *Checker) Ready() bool { return !c.draining.Load() && !c.unready.Load() }

// CloseWhenUnready 在本实例未就绪（停机摘流中或依赖失败）时给响应加 Connection: close。
//
// readiness 失败只会让 Service 不再把新连接分给本 Pod，客户端已建立的 keep-alive 连接仍会继续发来请求。
// 让这些连接在当前响应后关闭，客户端重连时就会落到其他就绪副本上。
func (c *Checker) CloseWhenUnready() gin.HandlerFunc {
	return func(ctx *gin.Context) {
		if !c.Ready() {
			ctx.Header("Connection", "close")
		}
		ctx.Next()
	}
}

// Register 在路由上挂载 /healthz 与 /readyz。
func (c *Checker) Register(r gin.IRoutes, version string) {
	r.GET("/healthz", func(ctx *gin.Context) {
		ctx.JSON(http.StatusOK, Result{Status: "ok", Version: version})
	})
	r.GET("/readyz", func(ctx *gin.Context) {
		res, ok := c.Check(ctx.Request.Context())
		code := http.StatusOK
		if !ok {
			code = http.StatusServiceUnavailable
		}
		ctx.JSON(code, res)
	})
}
