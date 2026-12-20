// Package config 加载应用配置。
//
// 优先级（后者覆盖前者）：代码默认值 → YAML 配置文件 → 环境变量。
// 配置文件路径由 -config 参数或 RT_CONFIG 环境变量指定，均未指定时只使用默认值与环境变量。
// 密钥类配置（数据库密码、JWT 密钥等）应只通过环境变量注入，不写入仓库中的配置文件。
package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config 是应用的全部配置。
type Config struct {
	App      AppConfig      `yaml:"app"`
	HTTP     HTTPConfig     `yaml:"http"`
	Metrics  MetricsConfig  `yaml:"metrics"`
	Log      LogConfig      `yaml:"log"`
	MySQL    MySQLConfig    `yaml:"mysql"`
	Redis    RedisConfig    `yaml:"redis"`
	RabbitMQ RabbitMQConfig `yaml:"rabbitmq"`
	Auth     AuthConfig     `yaml:"auth"`
	Order    OrderConfig    `yaml:"order"`
	Payment  PaymentConfig  `yaml:"payment"`
	Outbox   OutboxConfig   `yaml:"outbox"`
}

type AppConfig struct {
	Name string `yaml:"name"`
	Env  string `yaml:"env"` // local / dev / test / prod
	// ShutdownTimeout 是收到 SIGTERM 后等待在途请求完成的最长时间。
	ShutdownTimeout time.Duration `yaml:"shutdown_timeout"`
	// DrainDelay 是收到 SIGTERM 后、关闭监听前的等待时间：期间 /readyz 返回 503，
	// 让负载均衡 / K8s Endpoints 先摘除本实例。本地默认 0，K8s 中建议 5s 左右。
	DrainDelay time.Duration `yaml:"drain_delay"`
}

type HTTPConfig struct {
	Addr              string        `yaml:"addr"`
	ReadHeaderTimeout time.Duration `yaml:"read_header_timeout"`
	ReadTimeout       time.Duration `yaml:"read_timeout"`
	WriteTimeout      time.Duration `yaml:"write_timeout"`
	IdleTimeout       time.Duration `yaml:"idle_timeout"`
}

// MetricsConfig 配置 server 的 /metrics 独立监听端口（不经业务入口暴露）。
// worker 不使用此项，/metrics 挂在 -health-addr 探针端口上。
type MetricsConfig struct {
	// Addr 为空表示不开启。
	Addr string `yaml:"addr"`
}

type LogConfig struct {
	Level  string `yaml:"level"`  // debug / info / warn / error
	Format string `yaml:"format"` // json / text
}

type MySQLConfig struct {
	DSN             string        `yaml:"dsn"`
	MaxOpenConns    int           `yaml:"max_open_conns"`
	MaxIdleConns    int           `yaml:"max_idle_conns"`
	ConnMaxLifetime time.Duration `yaml:"conn_max_lifetime"`
	ConnMaxIdleTime time.Duration `yaml:"conn_max_idle_time"`
	SlowThreshold   time.Duration `yaml:"slow_threshold"`
	// SessionWaitTimeout 设置会话级 wait_timeout：连接在 MySQL 侧空闲（含事务进行中）超过该时长即被服务端断开，
	// 未提交事务随之回滚、行锁释放。用于应用与 MySQL 网络中断时尽快清理遗留事务。0 表示沿用服务端设置。
	SessionWaitTimeout time.Duration `yaml:"session_wait_timeout"`
	// LockWaitTimeout 设置会话级 innodb_lock_wait_timeout，让等锁的请求尽早失败重试，而不是堆积 50 秒。0 表示沿用服务端设置。
	LockWaitTimeout time.Duration `yaml:"lock_wait_timeout"`
}

type RedisConfig struct {
	Addr     string `yaml:"addr"`
	Password string `yaml:"password"`
	DB       int    `yaml:"db"`
	// DialTimeout / ReadTimeout / WriteTimeout 控制单次 Redis 操作上限，避免网络黑洞拖慢交易请求。
	DialTimeout  time.Duration `yaml:"dial_timeout"`
	ReadTimeout  time.Duration `yaml:"read_timeout"`
	WriteTimeout time.Duration `yaml:"write_timeout"`
	// FailureThreshold 是连续失败多少次后打开熔断器进入降级态。
	FailureThreshold int `yaml:"failure_threshold"`
	// Cooldown 是熔断打开后的快速失败窗口；到期后放行单个半开探测请求检查恢复。
	Cooldown time.Duration `yaml:"cooldown"`
	// StockCacheTTL 是库存只读查询（GET /api/v1/inventories/:sku）的缓存有效期；0 表示关闭缓存。
	StockCacheTTL time.Duration `yaml:"stock_cache_ttl"`
}

type RabbitMQConfig struct {
	URL string `yaml:"url"`
	// ReconnectMin / ReconnectMax 是断线重连的指数退避下限与上限（带抖动）。
	ReconnectMin time.Duration `yaml:"reconnect_min"`
	ReconnectMax time.Duration `yaml:"reconnect_max"`
}

type AuthConfig struct {
	// JWTSecret 是 HS256 签名密钥，只应通过 RT_AUTH_JWT_SECRET 注入。
	JWTSecret string        `yaml:"jwt_secret"`
	TokenTTL  time.Duration `yaml:"token_ttl"`
}

type OrderConfig struct {
	// PayTimeout 是下单后的支付截止时长（orders.expires_at = created_at + PayTimeout）。
	PayTimeout         time.Duration   `yaml:"pay_timeout"`
	ExpiryScanInterval time.Duration   `yaml:"expiry_scan_interval"`
	ExpiryBatchSize    int             `yaml:"expiry_batch_size"`
	DrillFault         OrderDrillFault `yaml:"drill_fault"`
}

// OrderDrillFault 按请求比例模拟新下单故障，零值表示关闭。
type OrderDrillFault struct {
	Mode    string        `yaml:"mode"` // 5xx / amount / latency
	Percent int           `yaml:"percent"`
	Delay   time.Duration `yaml:"delay"`
}

type PaymentConfig struct {
	// MockSecret 是模拟支付渠道回调的 HMAC-SHA256 签名密钥，只应通过 RT_PAYMENT_MOCK_SECRET 注入。
	MockSecret       string `yaml:"mock_secret"`
	MockRefundResult string `yaml:"mock_refund_result"`
}

// OutboxConfig 配置 Outbox 中继发布与 RabbitMQ 业务消费者参数。
type OutboxConfig struct {
	PollInterval       time.Duration `yaml:"poll_interval"`
	BatchSize          int           `yaml:"batch_size"`
	LeaseDuration      time.Duration `yaml:"lease_duration"`
	PublishTimeout     time.Duration `yaml:"publish_timeout"`
	ConsumerMaxRetries int           `yaml:"consumer_max_retries"`
	ConsumerRetryDelay time.Duration `yaml:"consumer_retry_delay"`
	ConsumerPrefetch   int           `yaml:"consumer_prefetch"`
}

// 本地开发用的默认密钥。Validate 在 prod 环境拒绝它们。
const (
	DevJWTSecret  = "local-dev-jwt-secret-change-me-0000"
	DevMockSecret = "local-dev-mock-pay-secret-change-me"
)

// Default 返回本地开发可直接使用的默认配置（与 deploy/compose 对应）。
func Default() Config {
	return Config{
		App: AppConfig{Name: "reliable-trade", Env: "local", ShutdownTimeout: 20 * time.Second},
		HTTP: HTTPConfig{
			Addr:              ":8080",
			ReadHeaderTimeout: 5 * time.Second,
			ReadTimeout:       15 * time.Second,
			WriteTimeout:      15 * time.Second,
			IdleTimeout:       60 * time.Second,
		},
		Metrics: MetricsConfig{Addr: ":9090"},
		Log:     LogConfig{Level: "info", Format: "json"},
		MySQL: MySQLConfig{
			DSN:                "rt:rt@tcp(127.0.0.1:3306)/reliable_trade?parseTime=true&loc=UTC&charset=utf8mb4&collation=utf8mb4_0900_ai_ci",
			MaxOpenConns:       20,
			MaxIdleConns:       10,
			ConnMaxLifetime:    30 * time.Minute,
			ConnMaxIdleTime:    8 * time.Second,
			SlowThreshold:      200 * time.Millisecond,
			SessionWaitTimeout: 20 * time.Second,
			LockWaitTimeout:    5 * time.Second,
		},
		Redis: RedisConfig{
			Addr:             "127.0.0.1:6379",
			DialTimeout:      500 * time.Millisecond,
			ReadTimeout:      200 * time.Millisecond,
			WriteTimeout:     200 * time.Millisecond,
			FailureThreshold: 3,
			Cooldown:         10 * time.Second,
			StockCacheTTL:    5 * time.Second,
		},
		RabbitMQ: RabbitMQConfig{URL: "amqp://rt:rt@127.0.0.1:5672/", ReconnectMin: 500 * time.Millisecond, ReconnectMax: 30 * time.Second},
		Auth:     AuthConfig{JWTSecret: DevJWTSecret, TokenTTL: time.Hour},
		Order:    OrderConfig{PayTimeout: 15 * time.Minute, ExpiryScanInterval: 10 * time.Second, ExpiryBatchSize: 100},
		Payment:  PaymentConfig{MockSecret: DevMockSecret, MockRefundResult: "SUCCESS"},
		Outbox: OutboxConfig{
			PollInterval:       500 * time.Millisecond,
			BatchSize:          50,
			LeaseDuration:      30 * time.Second,
			PublishTimeout:     5 * time.Second,
			ConsumerMaxRetries: 3,
			ConsumerRetryDelay: time.Second,
			ConsumerPrefetch:   10,
		},
	}
}

// Load 依次应用默认值、配置文件（path 为空则跳过）与环境变量，并校验结果。
func Load(path string) (Config, error) {
	cfg := Default()
	if path == "" {
		path = os.Getenv("RT_CONFIG")
	}
	if path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return Config{}, fmt.Errorf("read config file: %w", err)
		}
		if err := yaml.Unmarshal(b, &cfg); err != nil {
			return Config{}, fmt.Errorf("parse config file %s: %w", path, err)
		}
	}
	if err := applyEnv(&cfg, os.LookupEnv); err != nil {
		return Config{}, err
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate 检查配置是否可用。
func (c Config) Validate() error {
	var errs []error
	if c.HTTP.Addr == "" {
		errs = append(errs, errors.New("http.addr is required"))
	}
	if c.Metrics.Addr != "" && c.Metrics.Addr == c.HTTP.Addr {
		errs = append(errs, errors.New("metrics.addr must differ from http.addr"))
	}
	if c.MySQL.DSN == "" {
		errs = append(errs, errors.New("mysql.dsn is required"))
	}
	errs = append(errs, c.MySQL.validateTimeouts()...)
	switch strings.ToLower(c.Log.Format) {
	case "json", "text":
	default:
		errs = append(errs, fmt.Errorf("log.format must be json or text, got %q", c.Log.Format))
	}
	if c.App.DrainDelay < 0 {
		errs = append(errs, errors.New("app.drain_delay must not be negative"))
	}
	if c.App.ShutdownTimeout <= 0 {
		errs = append(errs, errors.New("app.shutdown_timeout must be positive"))
	}
	if len(c.Auth.JWTSecret) < 32 {
		errs = append(errs, errors.New("auth.jwt_secret must be at least 32 bytes"))
	}
	if c.Auth.TokenTTL < time.Second {
		errs = append(errs, errors.New("auth.token_ttl must be at least 1s"))
	}
	if len(c.Payment.MockSecret) < 32 {
		errs = append(errs, errors.New("payment.mock_secret must be at least 32 bytes"))
	}
	if c.Payment.MockRefundResult != "SUCCESS" && c.Payment.MockRefundResult != "FAILED" {
		errs = append(errs, errors.New("payment.mock_refund_result must be SUCCESS or FAILED"))
	}
	if strings.EqualFold(c.App.Env, "prod") {
		if c.Auth.JWTSecret == DevJWTSecret {
			errs = append(errs, errors.New("auth.jwt_secret must not use the local default in prod"))
		}
		if c.Payment.MockSecret == DevMockSecret {
			errs = append(errs, errors.New("payment.mock_secret must not use the local default in prod"))
		}
	}
	if c.Redis.DialTimeout <= 0 {
		errs = append(errs, errors.New("redis.dial_timeout must be positive"))
	}
	if c.Redis.ReadTimeout <= 0 {
		errs = append(errs, errors.New("redis.read_timeout must be positive"))
	}
	if c.Redis.WriteTimeout <= 0 {
		errs = append(errs, errors.New("redis.write_timeout must be positive"))
	}
	if c.Redis.FailureThreshold < 1 {
		errs = append(errs, errors.New("redis.failure_threshold must be at least 1"))
	}
	if c.Redis.Cooldown <= 0 {
		errs = append(errs, errors.New("redis.cooldown must be positive"))
	}
	if c.Redis.StockCacheTTL < 0 {
		errs = append(errs, errors.New("redis.stock_cache_ttl must not be negative"))
	}
	if c.RabbitMQ.ReconnectMin <= 0 || c.RabbitMQ.ReconnectMax < c.RabbitMQ.ReconnectMin {
		errs = append(errs, errors.New("rabbitmq.reconnect_min must be positive and not greater than rabbitmq.reconnect_max"))
	}
	if c.Order.PayTimeout <= 0 {
		errs = append(errs, errors.New("order.pay_timeout must be positive"))
	}
	if c.Order.ExpiryScanInterval <= 0 {
		errs = append(errs, errors.New("order.expiry_scan_interval must be positive"))
	}
	if c.Order.ExpiryBatchSize <= 0 {
		errs = append(errs, errors.New("order.expiry_batch_size must be positive"))
	}
	if c.Outbox.PollInterval <= 0 {
		errs = append(errs, errors.New("outbox.poll_interval must be positive"))
	}
	if c.Outbox.BatchSize <= 0 {
		errs = append(errs, errors.New("outbox.batch_size must be positive"))
	}
	if c.Outbox.LeaseDuration <= 0 {
		errs = append(errs, errors.New("outbox.lease_duration must be positive"))
	}
	if c.Outbox.PublishTimeout <= 0 {
		errs = append(errs, errors.New("outbox.publish_timeout must be positive"))
	}
	if c.Outbox.ConsumerMaxRetries < 0 {
		errs = append(errs, errors.New("outbox.consumer_max_retries must not be negative"))
	}
	if c.Outbox.ConsumerRetryDelay <= 0 {
		errs = append(errs, errors.New("outbox.consumer_retry_delay must be positive"))
	}
	if c.Outbox.ConsumerPrefetch <= 0 {
		errs = append(errs, errors.New("outbox.consumer_prefetch must be positive"))
	}
	errs = append(errs, c.Order.DrillFault.validate(c.App.Env))
	return errors.Join(errs...)
}

func (f OrderDrillFault) validate(env string) error {
	if f == (OrderDrillFault{}) {
		return nil
	}
	switch env {
	case "local", "dev", "test":
	default:
		return errors.New("order.drill_fault is only available in local, dev or test")
	}
	if f.Percent < 1 || f.Percent > 100 {
		return errors.New("order.drill_fault.percent must be between 1 and 100")
	}
	switch f.Mode {
	case "5xx", "amount":
		if f.Delay != 0 {
			return errors.New("order.drill_fault.delay is only used in latency mode")
		}
	case "latency":
		if f.Delay <= 0 {
			return errors.New("order.drill_fault.delay must be positive in latency mode")
		}
	default:
		return errors.New("order.drill_fault.mode must be 5xx, amount or latency")
	}
	return nil
}

type lookupFunc func(string) (string, bool)

// applyEnv 用 RT_ 前缀的环境变量覆盖配置。显式列出每一项，便于 grep 和审计。
func applyEnv(c *Config, lookup lookupFunc) error {
	var errs []error
	str := func(key string, dst *string) {
		if v, ok := lookup(key); ok {
			*dst = v
		}
	}
	num := func(key string, dst *int) {
		if v, ok := lookup(key); ok {
			n, err := strconv.Atoi(v)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", key, err))
				return
			}
			*dst = n
		}
	}
	dur := func(key string, dst *time.Duration) {
		if v, ok := lookup(key); ok {
			d, err := time.ParseDuration(v)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", key, err))
				return
			}
			*dst = d
		}
	}

	str("RT_APP_NAME", &c.App.Name)
	str("RT_APP_ENV", &c.App.Env)
	dur("RT_APP_SHUTDOWN_TIMEOUT", &c.App.ShutdownTimeout)
	dur("RT_APP_DRAIN_DELAY", &c.App.DrainDelay)

	str("RT_HTTP_ADDR", &c.HTTP.Addr)
	dur("RT_HTTP_READ_HEADER_TIMEOUT", &c.HTTP.ReadHeaderTimeout)
	dur("RT_HTTP_READ_TIMEOUT", &c.HTTP.ReadTimeout)
	dur("RT_HTTP_WRITE_TIMEOUT", &c.HTTP.WriteTimeout)
	dur("RT_HTTP_IDLE_TIMEOUT", &c.HTTP.IdleTimeout)

	str("RT_METRICS_ADDR", &c.Metrics.Addr)

	str("RT_LOG_LEVEL", &c.Log.Level)
	str("RT_LOG_FORMAT", &c.Log.Format)

	str("RT_MYSQL_DSN", &c.MySQL.DSN)
	num("RT_MYSQL_MAX_OPEN_CONNS", &c.MySQL.MaxOpenConns)
	num("RT_MYSQL_MAX_IDLE_CONNS", &c.MySQL.MaxIdleConns)
	dur("RT_MYSQL_CONN_MAX_LIFETIME", &c.MySQL.ConnMaxLifetime)
	dur("RT_MYSQL_CONN_MAX_IDLE_TIME", &c.MySQL.ConnMaxIdleTime)
	dur("RT_MYSQL_SLOW_THRESHOLD", &c.MySQL.SlowThreshold)
	dur("RT_MYSQL_SESSION_WAIT_TIMEOUT", &c.MySQL.SessionWaitTimeout)
	dur("RT_MYSQL_LOCK_WAIT_TIMEOUT", &c.MySQL.LockWaitTimeout)

	str("RT_REDIS_ADDR", &c.Redis.Addr)
	str("RT_REDIS_PASSWORD", &c.Redis.Password)
	num("RT_REDIS_DB", &c.Redis.DB)
	dur("RT_REDIS_DIAL_TIMEOUT", &c.Redis.DialTimeout)
	dur("RT_REDIS_READ_TIMEOUT", &c.Redis.ReadTimeout)
	dur("RT_REDIS_WRITE_TIMEOUT", &c.Redis.WriteTimeout)
	num("RT_REDIS_FAILURE_THRESHOLD", &c.Redis.FailureThreshold)
	dur("RT_REDIS_COOLDOWN", &c.Redis.Cooldown)
	dur("RT_REDIS_STOCK_CACHE_TTL", &c.Redis.StockCacheTTL)

	str("RT_RABBITMQ_URL", &c.RabbitMQ.URL)
	dur("RT_RABBITMQ_RECONNECT_MIN", &c.RabbitMQ.ReconnectMin)
	dur("RT_RABBITMQ_RECONNECT_MAX", &c.RabbitMQ.ReconnectMax)

	str("RT_AUTH_JWT_SECRET", &c.Auth.JWTSecret)
	dur("RT_AUTH_TOKEN_TTL", &c.Auth.TokenTTL)
	dur("RT_ORDER_PAY_TIMEOUT", &c.Order.PayTimeout)
	dur("RT_ORDER_EXPIRY_SCAN_INTERVAL", &c.Order.ExpiryScanInterval)
	num("RT_ORDER_EXPIRY_BATCH_SIZE", &c.Order.ExpiryBatchSize)
	str("RT_ORDER_DRILL_FAULT_MODE", &c.Order.DrillFault.Mode)
	num("RT_ORDER_DRILL_FAULT_PERCENT", &c.Order.DrillFault.Percent)
	dur("RT_ORDER_DRILL_FAULT_DELAY", &c.Order.DrillFault.Delay)
	str("RT_PAYMENT_MOCK_SECRET", &c.Payment.MockSecret)
	str("RT_PAYMENT_MOCK_REFUND_RESULT", &c.Payment.MockRefundResult)

	dur("RT_OUTBOX_POLL_INTERVAL", &c.Outbox.PollInterval)
	num("RT_OUTBOX_BATCH_SIZE", &c.Outbox.BatchSize)
	dur("RT_OUTBOX_LEASE_DURATION", &c.Outbox.LeaseDuration)
	dur("RT_OUTBOX_PUBLISH_TIMEOUT", &c.Outbox.PublishTimeout)
	num("RT_OUTBOX_CONSUMER_MAX_RETRIES", &c.Outbox.ConsumerMaxRetries)
	dur("RT_OUTBOX_CONSUMER_RETRY_DELAY", &c.Outbox.ConsumerRetryDelay)
	num("RT_OUTBOX_CONSUMER_PREFETCH", &c.Outbox.ConsumerPrefetch)

	return errors.Join(errs...)
}

func (m MySQLConfig) validateTimeouts() []error {
	var errs []error
	wholeSeconds := func(name string, d time.Duration) {
		if d < 0 || (d > 0 && (d < time.Second || d%time.Second != 0)) {
			errs = append(errs, fmt.Errorf("mysql.%s must be 0 or a whole number of seconds, got %s", name, d))
		}
	}
	wholeSeconds("session_wait_timeout", m.SessionWaitTimeout)
	wholeSeconds("lock_wait_timeout", m.LockWaitTimeout)
	// 服务端会断开空闲超过 wait_timeout 的连接。连接池的空闲回收按 conn_max_idle_time 周期运行，
	// 最坏情况下连接实际空闲接近两倍 conn_max_idle_time，因此要求它不超过 wait_timeout 的一半，
	// 避免从池里取到已被服务端断开的连接。
	if m.SessionWaitTimeout > 0 && (m.ConnMaxIdleTime <= 0 || 2*m.ConnMaxIdleTime > m.SessionWaitTimeout) {
		errs = append(errs, fmt.Errorf("mysql.conn_max_idle_time (%s) must be positive and at most half of mysql.session_wait_timeout (%s)",
			m.ConnMaxIdleTime, m.SessionWaitTimeout))
	}
	return errs
}
