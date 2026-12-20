// Package cache 提供带熔断降级能力的 Redis 客户端。
//
// Redis 在本系统中只承担缓存与分布式限流，不承载交易状态（见 ADR 0002）。
// 当 Redis 不可用、超时或出现网络黑洞时：
//   - 启动不阻塞：Open 首次 Ping 失败会以 open（降级）状态返回可用客户端；
//   - 快速失败：连续失败达到阈值后打开熔断器，冷却期内操作直接返回 ErrDegraded，不等待网络超时；
//   - 自动恢复：冷却期满放行单个半开探测，或 /readyz 的 Ping 成功时自动关闭熔断器并恢复正常。
package cache

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/EthanChenLabs/reliable-trade/internal/platform/config"
)

// ErrDegraded 表示 Redis 当前处于熔断降级或未配置状态，调用方应走本地 / MySQL 降级路径。
var ErrDegraded = errors.New("cache: redis degraded")

// ErrMiss 表示缓存未命中（等同于 redis.Nil，不视为 Redis 故障）。
var ErrMiss = redis.Nil

// State 表示熔断器状态。
type State string

const (
	StateClosed   State = "closed"
	StateOpen     State = "open"
	StateHalfOpen State = "half_open"
	StateDisabled State = "disabled"
)

// fixedWindowScript 原子递增窗口计数并确保键带过期时间，返回 {count, pttl_ms}。
var fixedWindowScript = redis.NewScript(`
local n = redis.call('INCR', KEYS[1])
if n == 1 then
  redis.call('PEXPIRE', KEYS[1], ARGV[1])
end
local pttl = redis.call('PTTL', KEYS[1])
if pttl < 0 then
  redis.call('PEXPIRE', KEYS[1], ARGV[1])
  pttl = tonumber(ARGV[1])
end
return {n, pttl}
`)

// Client 是带熔断保护的 Redis 客户端。
type Client struct {
	rdb *redis.Client
	log *slog.Logger
	cfg config.RedisConfig
	now func() time.Time

	mu                  sync.Mutex
	state               State
	consecutiveFailures int
	openUntil           time.Time
	degradations        uint64
	recoveries          uint64
}

// Open 创建带熔断器的 Redis 客户端并做一次短超时探活。
// Redis 在启动阶段不可用时不会返回错误，而是以 open（降级）状态启动，待恢复后自动切回正常。
func Open(ctx context.Context, cfg config.RedisConfig, log *slog.Logger) *Client {
	cfg = withDefaults(cfg)
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	c := &Client{
		log:   log,
		cfg:   cfg,
		now:   time.Now,
		state: StateClosed,
	}
	if cfg.Addr == "" {
		c.state = StateDisabled
		log.Warn("redis addr empty, running in degraded mode")
		return c
	}

	c.rdb = redis.NewClient(&redis.Options{
		Addr:         cfg.Addr,
		Password:     cfg.Password,
		DB:           cfg.DB,
		DialTimeout:  cfg.DialTimeout,
		ReadTimeout:  cfg.ReadTimeout,
		WriteTimeout: cfg.WriteTimeout,
		// 禁用驱动内部重试，让超时边界可预测并由熔断器统一处理。
		MaxRetries: -1,
	})

	probeTimeout := max(cfg.DialTimeout+cfg.ReadTimeout, 500*time.Millisecond)
	if probeTimeout > 2*time.Second {
		probeTimeout = 2 * time.Second
	}
	pingCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	if err := c.rdb.Ping(pingCtx).Err(); err != nil {
		c.openCircuitLocked(err, "startup")
	}
	return c
}

func withDefaults(cfg config.RedisConfig) config.RedisConfig {
	def := config.Default().Redis
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = def.DialTimeout
	}
	if cfg.ReadTimeout <= 0 {
		cfg.ReadTimeout = def.ReadTimeout
	}
	if cfg.WriteTimeout <= 0 {
		cfg.WriteTimeout = def.WriteTimeout
	}
	if cfg.FailureThreshold < 1 {
		cfg.FailureThreshold = def.FailureThreshold
	}
	if cfg.Cooldown <= 0 {
		cfg.Cooldown = def.Cooldown
	}
	return cfg
}

// Close 关闭底层连接池。
func (c *Client) Close() error {
	if c == nil || c.rdb == nil {
		return nil
	}
	return c.rdb.Close()
}

// Available 返回 Redis 当前是否处于健康（未降级）状态。
func (c *Client) Available() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state == StateClosed
}

// State 返回当前熔断器状态。
func (c *Client) State() State {
	if c == nil {
		return StateDisabled
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state
}

// Degradations 返回进入降级（熔断打开）的累计次数。
func (c *Client) Degradations() uint64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.degradations
}

// Recoveries 返回从降级恢复到正常的累计次数。
func (c *Client) Recoveries() uint64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.recoveries
}

// FallbackReason 将 Redis 错误归类为低基数指标标签。
func FallbackReason(err error) string {
	if errors.Is(err, ErrDegraded) {
		return "circuit_open"
	}
	return "error"
}

// Ping 主动探测 Redis 连接（供 /readyz 使用）。
// 探测成功时若熔断器处于 open/half_open，会立即关闭熔断器并恢复服务；
// 探测失败会计入熔断器故障计数并返回错误。
func (c *Client) Ping(ctx context.Context) error {
	if c == nil || c.rdb == nil {
		return ErrDegraded
	}
	timeout := c.cfg.DialTimeout + c.cfg.ReadTimeout
	pingCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	err := c.rdb.Ping(pingCtx).Err()
	if err != nil {
		c.onFailure(err, "ping")
		return fmt.Errorf("ping redis: %w", err)
	}
	c.onSuccess("ping")
	return nil
}

// Get 读取字符串缓存。未命中返回 ("", ErrMiss) 且不计为故障。
func (c *Client) Get(ctx context.Context, key string) (string, error) {
	if err := c.beforeCall(); err != nil {
		return "", err
	}
	opCtx, cancel := context.WithTimeout(ctx, c.cfg.DialTimeout+c.cfg.ReadTimeout)
	defer cancel()
	val, err := c.rdb.Get(opCtx, key).Result()
	if errors.Is(err, redis.Nil) {
		c.onSuccess("get")
		return "", ErrMiss
	}
	if err != nil {
		c.onFailure(err, "get")
		return "", err
	}
	c.onSuccess("get")
	return val, nil
}

// Set 写入字符串缓存。
func (c *Client) Set(ctx context.Context, key, value string, ttl time.Duration) error {
	if err := c.beforeCall(); err != nil {
		return err
	}
	opCtx, cancel := context.WithTimeout(ctx, c.cfg.DialTimeout+c.cfg.WriteTimeout)
	defer cancel()
	if err := c.rdb.Set(opCtx, key, value, ttl).Err(); err != nil {
		c.onFailure(err, "set")
		return err
	}
	c.onSuccess("set")
	return nil
}

// Del 删除一个或多个缓存键。
func (c *Client) Del(ctx context.Context, keys ...string) error {
	if len(keys) == 0 {
		return nil
	}
	if err := c.beforeCall(); err != nil {
		return err
	}
	opCtx, cancel := context.WithTimeout(ctx, c.cfg.DialTimeout+c.cfg.WriteTimeout)
	defer cancel()
	if err := c.rdb.Del(opCtx, keys...).Err(); err != nil {
		c.onFailure(err, "del")
		return err
	}
	c.onSuccess("del")
	return nil
}

// FixedWindowAllow 使用固定时间窗口在 Redis 上执行限流计数。
// 允许通过时返回 (0, nil)；超限时返回需要等待的秒数（至少 1）与 nil；
// Redis 不可用或处于降级态时返回 (0, err)，调用方应降级到本地限流器。
func (c *Client) FixedWindowAllow(ctx context.Context, key string, limit int, window time.Duration) (int, error) {
	if err := c.beforeCall(); err != nil {
		return 0, err
	}
	opCtx, cancel := context.WithTimeout(ctx, c.cfg.DialTimeout+c.cfg.WriteTimeout)
	defer cancel()
	res, err := fixedWindowScript.Run(opCtx, c.rdb, []string{key}, window.Milliseconds()).Int64Slice()
	if err != nil {
		c.onFailure(err, "rate_limit")
		return 0, err
	}
	if len(res) != 2 {
		err := fmt.Errorf("unexpected rate limit script reply: %v", res)
		c.onFailure(err, "rate_limit")
		return 0, err
	}
	c.onSuccess("rate_limit")
	count, pttlMs := res[0], res[1]
	if count > int64(limit) {
		sec := int((pttlMs + 999) / 1000)
		if sec < 1 {
			sec = 1
		}
		return sec, nil
	}
	return 0, nil
}

func (c *Client) beforeCall() error {
	if c == nil || c.rdb == nil {
		return ErrDegraded
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch c.state {
	case StateClosed:
		return nil
	case StateOpen:
		if c.now().Before(c.openUntil) {
			return ErrDegraded
		}
		// 冷却期已过，放行单个探测请求；并发中的其他请求继续快速失败，避免惊群压垮刚恢复的 Redis。
		c.state = StateHalfOpen
		return nil
	case StateHalfOpen, StateDisabled:
		return ErrDegraded
	default:
		return ErrDegraded
	}
}

func (c *Client) onSuccess(op string) {
	c.mu.Lock()
	prev := c.state
	c.consecutiveFailures = 0
	if prev == StateOpen || prev == StateHalfOpen {
		c.state = StateClosed
		c.openUntil = time.Time{}
		c.recoveries++
		recs := c.recoveries
		c.mu.Unlock()
		c.log.Info("redis circuit closed, recovered from degraded mode",
			"op", op, "recoveries", recs)
		return
	}
	c.mu.Unlock()
}

func (c *Client) onFailure(err error, op string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state == StateDisabled {
		return
	}
	switch c.state {
	case StateClosed:
		c.consecutiveFailures++
		if c.consecutiveFailures >= c.cfg.FailureThreshold {
			c.openCircuitLocked(err, op)
		}
	case StateHalfOpen:
		// 半开探测失败，重新进入冷却期，不重复累计 degradations。
		c.state = StateOpen
		c.openUntil = c.now().Add(c.cfg.Cooldown)
		c.log.Warn("redis half-open probe failed, keeping degraded mode",
			"op", op, "cooldown", c.cfg.Cooldown.String(), "error", err)
	case StateOpen:
		// Ping 等主动探测在 open 态失败时刷新冷却截止时间。
		if op != "ping" {
			c.openUntil = c.now().Add(c.cfg.Cooldown)
		}
	}
}

func (c *Client) openCircuitLocked(err error, op string) {
	c.state = StateOpen
	c.consecutiveFailures = 0
	c.openUntil = c.now().Add(c.cfg.Cooldown)
	c.degradations++
	c.log.Warn("redis circuit opened, entering degraded mode",
		"op", op, "cooldown", c.cfg.Cooldown.String(), "degradations", c.degradations, "error", err)
}
