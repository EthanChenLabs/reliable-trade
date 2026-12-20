// Package inventory 是 inventory 业务模块。
//
// 商品与库存：查询、预扣、确认、释放；库存预占状态机见 docs/architecture/state-machines.md 第 4 节。
// 其他模块通过 Service 在自己的事务中调用预扣 / 确认 / 释放，不直接访问本模块的表。
package inventory

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/EthanChenLabs/reliable-trade/internal/app"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/cache"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/httpserver"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/metrics"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/tenant"
)

const stockCacheFeature = "inventory_stock"

// Module 实现 app.Module。
type Module struct {
	deps *app.Deps
	svc  *Service
}

// New 创建模块。
func New(deps *app.Deps) *Module { return &Module{deps: deps, svc: NewService()} }

// Name 返回模块名。
func (m *Module) Name() string { return "inventory" }

// Service 返回供其他模块使用的服务。
func (m *Module) Service() *Service { return m.svc }

// RegisterRoutes 注册本模块路由。
func (m *Module) RegisterRoutes(rg *gin.RouterGroup) {
	g := rg.Group("/inventories", m.deps.Auth.Middleware())
	g.GET("/:sku", m.getStock)
}

func (m *Module) getStock(c *gin.Context) {
	ctx := c.Request.Context()
	sku := c.Param("sku")
	ttl := m.deps.Config.Redis.StockCacheTTL

	var cacheKey string
	useCache := m.deps.Redis != nil && ttl > 0
	if useCache {
		if tid, err := tenant.MustID(ctx); err == nil {
			cacheKey = fmt.Sprintf("rt:inv:stock:t%d:%s", tid, sku)
		} else {
			useCache = false
		}
	}

	writeBack := false
	if useCache {
		raw, err := m.deps.Redis.Get(ctx, cacheKey)
		switch {
		case err == nil:
			var cached StockView
			if uErr := json.Unmarshal([]byte(raw), &cached); uErr == nil {
				metrics.RedisOperations.WithLabelValues(stockCacheFeature, "hit").Inc()
				c.JSON(http.StatusOK, cached)
				return
			}
			// 缓存内容损坏时降级回源 MySQL 并覆盖坏值。
			metrics.RedisOperations.WithLabelValues(stockCacheFeature, "fallback").Inc()
			metrics.RedisFallbacks.WithLabelValues(stockCacheFeature, "error").Inc()
			writeBack = true
		case errors.Is(err, cache.ErrMiss):
			metrics.RedisOperations.WithLabelValues(stockCacheFeature, "miss").Inc()
			writeBack = true
		default:
			metrics.RedisOperations.WithLabelValues(stockCacheFeature, "fallback").Inc()
			metrics.RedisFallbacks.WithLabelValues(stockCacheFeature, cache.FallbackReason(err)).Inc()
		}
	}

	v, err := m.svc.Stock(ctx, m.deps.DB, sku)
	if errors.Is(err, ErrNotFound) {
		httpserver.WriteError(c, httpserver.ErrNotFound)
		return
	}
	if err != nil {
		httpserver.WriteError(c, err)
		return
	}
	if writeBack {
		if b, mErr := json.Marshal(v); mErr == nil {
			_ = m.deps.Redis.Set(ctx, cacheKey, string(b), ttl)
		}
	}
	c.JSON(http.StatusOK, v)
}
