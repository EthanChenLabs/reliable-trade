// Package metrics 定义应用的 Prometheus 指标，并在独立端口提供 /metrics。
//
// 约定：
//   - 指标统一以 rt_ 为前缀；业务与依赖指标都带常量标签 version（构建版本）和 component（server / worker），
//     灰度分析按 version 区分稳定版与金丝雀版；
//   - 不使用租户 ID、用户 ID、订单号、原始 URL 等高基数标签；HTTP 路由用路由模板（如 /api/v1/orders/:order_no）；
//   - 指标在包级变量中定义，进程启动时调用 Init 注册一次；未调用 Init 时计数照常累加，只是不会被导出（测试可直接读取）。
//
// 完整清单见 docs/architecture/metrics.md。
package metrics

import (
	"database/sql"
	"net/http"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Namespace 是所有业务指标的前缀。
const Namespace = "rt"

// HTTP 指标。
var (
	HTTPRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: Namespace, Subsystem: "http", Name: "requests_total",
		Help: "HTTP 请求数，按方法、路由模板、状态码。",
	}, []string{"method", "route", "code"})

	HTTPDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: Namespace, Subsystem: "http", Name: "request_duration_seconds",
		Help:    "HTTP 请求耗时（秒），按方法、路由模板。",
		Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10},
	}, []string{"method", "route"})

	HTTPInFlight = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: Namespace, Subsystem: "http", Name: "requests_in_flight",
		Help: "正在处理的 HTTP 请求数。",
	})
)

// 业务指标。
var (
	// OrderCreate 记录下单结果。result：success（新建成功）/ replayed（幂等重放）/
	// rejected（4xx 业务拒绝，如库存不足、参数错误）/ error（5xx，含 BUSY、DB_UNAVAILABLE）。code 为错误码，成功时为空。
	OrderCreate = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: Namespace, Subsystem: "order", Name: "create_total",
		Help: "下单请求结果，按 result 与错误码。",
	}, []string{"result", "code"})

	// PaymentCallbacks 记录渠道回调处理结果。kind：payment / refund；
	// result：APPLIED / DUPLICATE / REJECTED（业务结果）、invalid（验签或报文错误）、error（内部错误或 BUSY，渠道会重投）。
	PaymentCallbacks = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: Namespace, Subsystem: "payment", Name: "callbacks_total",
		Help: "支付 / 退款回调处理结果。",
	}, []string{"kind", "result"})

	// OrderExpiryClosed 是 worker 超时关闭的订单数。
	OrderExpiryClosed = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: Namespace, Subsystem: "order_expiry", Name: "closed_total",
		Help: "超时关闭的订单数。",
	})
	// OrderExpiryFailures 是扫描或关单失败次数。
	OrderExpiryFailures = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: Namespace, Subsystem: "order_expiry", Name: "failures_total",
		Help: "超时关单扫描或关单失败次数。",
	})
	// OrderExpiryBacklog 是每轮扫描开始时已过支付截止但仍待支付的订单数。
	OrderExpiryBacklog = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: Namespace, Subsystem: "order_expiry", Name: "backlog",
		Help: "已过支付截止、尚未关闭的订单数（每轮扫描开始时更新）。",
	})

	// RefundExecutions 记录 worker 执行退款的结果。result：applied（渠道结果已入账）/ skipped（已被其他副本处理或无变化）/ error。
	RefundExecutions = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: Namespace, Subsystem: "refund", Name: "executions_total",
		Help: "worker 执行退款的结果。",
	}, []string{"result"})
)

// 依赖指标。
var (
	// DBLockConflicts 是因锁等待超时或死锁返回 503 BUSY 的请求数。
	DBLockConflicts = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: Namespace, Subsystem: "db", Name: "lock_conflicts_total",
		Help: "锁等待超时或死锁导致返回 503 BUSY 的次数，按路由模板。",
	}, []string{"route"})

	// DBUnavailable 是因数据库连接类错误（断连、拒绝连接、连接数已满、超时）返回 503 DB_UNAVAILABLE 的请求数。
	DBUnavailable = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: Namespace, Subsystem: "db", Name: "unavailable_total",
		Help: "数据库连接类错误导致返回 503 DB_UNAVAILABLE 的次数，按路由模板。",
	}, []string{"route"})

	// RedisOperations 记录使用 Redis 的业务功能结果。
	// feature：inventory_stock / auth_rate_limit；result：hit / miss / ok / fallback。
	RedisOperations = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: Namespace, Subsystem: "redis", Name: "operations_total",
		Help: "Redis 业务操作结果，按 feature 与 result。",
	}, []string{"feature", "result"})

	// RedisFallbacks 记录触发 Redis 降级的次数。
	// feature：inventory_stock / auth_rate_limit；reason：circuit_open / error。
	RedisFallbacks = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: Namespace, Subsystem: "redis", Name: "fallback_total",
		Help: "Redis 不可用或熔断打开时走本地 / MySQL 降级路径的次数。",
	}, []string{"feature", "reason"})

	// OutboxPublished 记录 Outbox 中继向 RabbitMQ 发布事件的结果。result：ok / error。
	OutboxPublished = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: Namespace, Subsystem: "outbox", Name: "published_total",
		Help: "Outbox 中继发布业务事件的结果，按 event_type 与 result。",
	}, []string{"event_type", "result"})

	// OutboxPending 记录当前待发布的 Outbox 事件积压数。
	OutboxPending = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: Namespace, Subsystem: "outbox", Name: "pending",
		Help: "当前处于 PENDING 状态等待发布的 Outbox 事件数。",
	})

	// MQConsumed 记录 RabbitMQ 业务消费者处理结果。result：applied / duplicate / retry / dlq。
	MQConsumed = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: Namespace, Subsystem: "mq", Name: "consumed_total",
		Help: "RabbitMQ 业务消息消费结果，按 consumer、event_type 与 result。",
	}, []string{"consumer", "event_type", "result"})
)

var all = []prometheus.Collector{
	HTTPRequests, HTTPDuration, HTTPInFlight,
	OrderCreate, PaymentCallbacks, OrderExpiryClosed, OrderExpiryFailures, OrderExpiryBacklog, RefundExecutions,
	DBLockConflicts, DBUnavailable, RedisOperations, RedisFallbacks,
	OutboxPublished, OutboxPending, MQConsumed,
}

// MQState 是 RabbitMQ 连接状态的来源（*mq.Conn 实现）。
type MQState interface {
	Connected() bool
	Reconnects() uint64
}

// RedisState 是 Redis 熔断与降级状态的来源（*cache.Client 实现）。
type RedisState interface {
	Available() bool
	Degradations() uint64
	Recoveries() uint64
}

// Registry 包含进程的全部指标。
type Registry struct {
	reg *prometheus.Registry
	wr  prometheus.Registerer
}

var (
	initOnce sync.Once
	global   *Registry
)

// Init 创建并返回进程级注册表，注册全部业务指标、Go 运行时与进程指标。重复调用返回同一实例。
func Init(version, component string) *Registry {
	initOnce.Do(func() {
		global = newRegistry(version, component)
	})
	return global
}

func newRegistry(version, component string) *Registry {
	reg := prometheus.NewRegistry()
	wr := prometheus.WrapRegistererWith(prometheus.Labels{"version": version, "component": component}, reg)
	wr.MustRegister(all...)
	// Go 运行时指标自带 version 标签（go_info 的 Go 版本），不做包装。
	reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	return &Registry{reg: reg, wr: wr}
}

// RegisterDB 导出连接池指标（go_sql_*，带 db_name 标签）。
func (r *Registry) RegisterDB(name string, db *sql.DB) {
	r.wr.MustRegister(collectors.NewDBStatsCollector(db, name))
}

// RegisterMQ 导出 RabbitMQ 连接状态与重连次数。
func (r *Registry) RegisterMQ(s MQState) {
	r.wr.MustRegister(
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Namespace: Namespace, Subsystem: "rabbitmq", Name: "connected",
			Help: "RabbitMQ 连接是否可用（1 可用，0 断线重连中）。",
		}, func() float64 {
			if s.Connected() {
				return 1
			}
			return 0
		}),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Namespace: Namespace, Subsystem: "rabbitmq", Name: "reconnects_total",
			Help: "RabbitMQ 断线后重连成功的次数。",
		}, func() float64 { return float64(s.Reconnects()) }),
	)
}

// RegisterRedis 导出 Redis 可用状态、熔断降级次数与恢复次数。
func (r *Registry) RegisterRedis(s RedisState) {
	r.wr.MustRegister(
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Namespace: Namespace, Subsystem: "redis", Name: "available",
			Help: "Redis 当前是否可用（1 正常，0 处于降级态）。",
		}, func() float64 {
			if s.Available() {
				return 1
			}
			return 0
		}),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Namespace: Namespace, Subsystem: "redis", Name: "degradations_total",
			Help: "Redis 熔断器打开进入降级态的次数。",
		}, func() float64 { return float64(s.Degradations()) }),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Namespace: Namespace, Subsystem: "redis", Name: "recoveries_total",
			Help: "Redis 从降级态恢复到正常的次数。",
		}, func() float64 { return float64(s.Recoveries()) }),
	)
}

// Handler 返回 /metrics 处理器。
func (r *Registry) Handler() http.Handler {
	return promhttp.HandlerFor(r.reg, promhttp.HandlerOpts{Registry: r.reg})
}

// Gatherer 返回底层注册表（测试用）。
func (r *Registry) Gatherer() prometheus.Gatherer { return r.reg }
