package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDefaultIsValid(t *testing.T) {
	if err := Default().Validate(); err != nil {
		t.Fatalf("default config invalid: %v", err)
	}
}

func TestMockRefundResult(t *testing.T) {
	t.Setenv("RT_PAYMENT_MOCK_REFUND_RESULT", "FAILED")
	cfg, err := Load("")
	if err != nil || cfg.Payment.MockRefundResult != "FAILED" {
		t.Fatalf("result=%q err=%v", cfg.Payment.MockRefundResult, err)
	}
	cfg.Payment.MockRefundResult = "UNKNOWN"
	if cfg.Validate() == nil {
		t.Fatal("accepted unsupported mock result")
	}
}

func TestOrderDrillFaultConfig(t *testing.T) {
	t.Setenv("RT_APP_ENV", "test")
	t.Setenv("RT_ORDER_DRILL_FAULT_MODE", "latency")
	t.Setenv("RT_ORDER_DRILL_FAULT_PERCENT", "20")
	t.Setenv("RT_ORDER_DRILL_FAULT_DELAY", "250ms")
	cfg, err := Load("")
	want := OrderDrillFault{Mode: "latency", Percent: 20, Delay: 250 * time.Millisecond}
	if err != nil || cfg.Order.DrillFault != want {
		t.Fatalf("drill fault = %+v, err = %v", cfg.Order.DrillFault, err)
	}
	for _, tc := range []struct {
		name string
		env  string
		f    OrderDrillFault
	}{
		{"prod", "prod", want},
		{"unknown env", "staging", want},
		{"unknown mode", "test", OrderDrillFault{Mode: "unknown", Percent: 20}},
		{"zero percent", "test", OrderDrillFault{Mode: "5xx"}},
		{"over 100 percent", "test", OrderDrillFault{Mode: "amount", Percent: 101}},
		{"zero delay", "test", OrderDrillFault{Mode: "latency", Percent: 20}},
		{"unexpected delay", "test", OrderDrillFault{Mode: "5xx", Percent: 20, Delay: time.Second}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.f.validate(tc.env); err == nil {
				t.Fatal("accepted invalid drill fault")
			}
		})
	}
}

func TestLoadPrecedence(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	yml := "http:\n  addr: \":9000\"\nlog:\n  level: debug\nmysql:\n  max_open_conns: 5\n"
	if err := os.WriteFile(path, []byte(yml), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RT_LOG_LEVEL", "warn")
	t.Setenv("RT_AUTH_TOKEN_TTL", "30m")
	t.Setenv("RT_APP_SHUTDOWN_TIMEOUT", "3s")
	t.Setenv("RT_ORDER_EXPIRY_SCAN_INTERVAL", "2s")
	t.Setenv("RT_ORDER_EXPIRY_BATCH_SIZE", "7")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.HTTP.Addr != ":9000" {
		t.Errorf("file should override default: addr=%q", cfg.HTTP.Addr)
	}
	if cfg.Log.Level != "warn" {
		t.Errorf("env should override file: level=%q", cfg.Log.Level)
	}
	if cfg.Auth.TokenTTL != 30*time.Minute {
		t.Errorf("token TTL=%v", cfg.Auth.TokenTTL)
	}
	if cfg.MySQL.MaxOpenConns != 5 {
		t.Errorf("max_open_conns=%d", cfg.MySQL.MaxOpenConns)
	}
	if cfg.App.ShutdownTimeout != 3*time.Second {
		t.Errorf("shutdown_timeout=%v", cfg.App.ShutdownTimeout)
	}
	if cfg.MySQL.MaxIdleConns != Default().MySQL.MaxIdleConns {
		t.Errorf("unset fields should keep defaults")
	}
	if cfg.Order.ExpiryScanInterval != 2*time.Second || cfg.Order.ExpiryBatchSize != 7 {
		t.Errorf("order config: %+v", cfg.Order)
	}
}

func TestExpiryConfigRequiresPositiveValues(t *testing.T) {
	cfg := Default()
	cfg.Order.ExpiryBatchSize = 0
	if cfg.Validate() == nil {
		t.Error("accepted zero batch size")
	}
	cfg = Default()
	cfg.Order.ExpiryScanInterval = -time.Second
	if cfg.Validate() == nil {
		t.Error("accepted negative scan interval")
	}
}

func TestApplyEnvRejectsBadValues(t *testing.T) {
	cfg := Default()
	env := map[string]string{"RT_MYSQL_MAX_OPEN_CONNS": "lots", "RT_HTTP_READ_TIMEOUT": "soon"}
	err := applyEnv(&cfg, func(k string) (string, bool) { v, ok := env[k]; return v, ok })
	if err == nil {
		t.Fatal("expected error for invalid env values")
	}
}

func TestValidate(t *testing.T) {
	cfg := Default()
	cfg.Auth.TokenTTL = 0
	if cfg.Validate() == nil {
		t.Fatal("accepted zero token TTL")
	}
	cfg = Default()
	cfg.Log.Format = "xml"
	cfg.MySQL.DSN = ""
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected validation error")
	}
}

func TestMetricsAddr(t *testing.T) {
	t.Setenv("RT_METRICS_ADDR", "")
	cfg, err := Load("")
	if err != nil || cfg.Metrics.Addr != "" {
		t.Fatalf("empty RT_METRICS_ADDR should disable metrics: addr=%q err=%v", cfg.Metrics.Addr, err)
	}
	cfg = Default()
	cfg.Metrics.Addr = cfg.HTTP.Addr
	if cfg.Validate() == nil {
		t.Fatal("metrics.addr equal to http.addr should be rejected")
	}
}

func TestValidateRejectsDevSecretsInProd(t *testing.T) {
	cfg := Default()
	cfg.App.Env = "prod"
	if err := cfg.Validate(); err == nil {
		t.Fatal("prod with default secrets should be rejected")
	}
	cfg.Auth.JWTSecret = "0123456789abcdef0123456789abcdef-prod"
	cfg.Payment.MockSecret = "fedcba9876543210fedcba9876543210-prod"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("prod with real secrets: %v", err)
	}
	cfg.Auth.JWTSecret = "short"
	if err := cfg.Validate(); err == nil {
		t.Fatal("short jwt secret should be rejected")
	}
}

func TestMySQLSessionTimeouts(t *testing.T) {
	cases := []struct {
		name string
		edit func(*MySQLConfig)
		ok   bool
	}{
		{"defaults", func(*MySQLConfig) {}, true},
		{"disabled", func(m *MySQLConfig) { m.SessionWaitTimeout, m.LockWaitTimeout, m.ConnMaxIdleTime = 0, 0, 5*time.Minute }, true},
		{"fractional seconds", func(m *MySQLConfig) { m.LockWaitTimeout = 1500 * time.Millisecond }, false},
		{"sub-second", func(m *MySQLConfig) { m.SessionWaitTimeout = 500 * time.Millisecond }, false},
		{"negative", func(m *MySQLConfig) { m.LockWaitTimeout = -time.Second }, false},
		{"idle time too long", func(m *MySQLConfig) { m.ConnMaxIdleTime = 15 * time.Second }, false},
		{"idle time unlimited", func(m *MySQLConfig) { m.ConnMaxIdleTime = 0 }, false},
	}
	for _, tc := range cases {
		cfg := Default()
		tc.edit(&cfg.MySQL)
		if err := cfg.Validate(); (err == nil) != tc.ok {
			t.Errorf("%s: ok=%v, err=%v", tc.name, tc.ok, err)
		}
	}
}

func TestRedisDegradationConfig(t *testing.T) {
	t.Setenv("RT_REDIS_DIAL_TIMEOUT", "300ms")
	t.Setenv("RT_REDIS_READ_TIMEOUT", "150ms")
	t.Setenv("RT_REDIS_WRITE_TIMEOUT", "180ms")
	t.Setenv("RT_REDIS_FAILURE_THRESHOLD", "5")
	t.Setenv("RT_REDIS_COOLDOWN", "15s")
	t.Setenv("RT_REDIS_STOCK_CACHE_TTL", "3s")

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	r := cfg.Redis
	if r.DialTimeout != 300*time.Millisecond || r.ReadTimeout != 150*time.Millisecond ||
		r.WriteTimeout != 180*time.Millisecond || r.FailureThreshold != 5 ||
		r.Cooldown != 15*time.Second || r.StockCacheTTL != 3*time.Second {
		t.Fatalf("unexpected redis config: %+v", r)
	}

	cases := []struct {
		name string
		edit func(*RedisConfig)
		ok   bool
	}{
		{"defaults", func(*RedisConfig) {}, true},
		{"cache disabled", func(r *RedisConfig) { r.StockCacheTTL = 0 }, true},
		{"zero dial timeout", func(r *RedisConfig) { r.DialTimeout = 0 }, false},
		{"zero read timeout", func(r *RedisConfig) { r.ReadTimeout = 0 }, false},
		{"zero write timeout", func(r *RedisConfig) { r.WriteTimeout = 0 }, false},
		{"zero failure threshold", func(r *RedisConfig) { r.FailureThreshold = 0 }, false},
		{"zero cooldown", func(r *RedisConfig) { r.Cooldown = 0 }, false},
		{"negative cache ttl", func(r *RedisConfig) { r.StockCacheTTL = -time.Second }, false},
	}
	for _, tc := range cases {
		c := Default()
		tc.edit(&c.Redis)
		if err := c.Validate(); (err == nil) != tc.ok {
			t.Errorf("%s: ok=%v, err=%v", tc.name, tc.ok, err)
		}
	}
}

func TestOutboxConfig(t *testing.T) {
	t.Setenv("RT_OUTBOX_POLL_INTERVAL", "250ms")
	t.Setenv("RT_OUTBOX_BATCH_SIZE", "25")
	t.Setenv("RT_OUTBOX_LEASE_DURATION", "15s")
	t.Setenv("RT_OUTBOX_PUBLISH_TIMEOUT", "3s")
	t.Setenv("RT_OUTBOX_CONSUMER_MAX_RETRIES", "4")
	t.Setenv("RT_OUTBOX_CONSUMER_RETRY_DELAY", "500ms")
	t.Setenv("RT_OUTBOX_CONSUMER_PREFETCH", "8")

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	o := cfg.Outbox
	if o.PollInterval != 250*time.Millisecond || o.BatchSize != 25 || o.LeaseDuration != 15*time.Second ||
		o.PublishTimeout != 3*time.Second || o.ConsumerMaxRetries != 4 ||
		o.ConsumerRetryDelay != 500*time.Millisecond || o.ConsumerPrefetch != 8 {
		t.Fatalf("unexpected outbox config: %+v", o)
	}

	cases := []struct {
		name string
		edit func(*OutboxConfig)
		ok   bool
	}{
		{"defaults", func(*OutboxConfig) {}, true},
		{"zero retries allowed", func(o *OutboxConfig) { o.ConsumerMaxRetries = 0 }, true},
		{"zero poll", func(o *OutboxConfig) { o.PollInterval = 0 }, false},
		{"zero batch", func(o *OutboxConfig) { o.BatchSize = 0 }, false},
		{"zero lease", func(o *OutboxConfig) { o.LeaseDuration = 0 }, false},
		{"zero publish timeout", func(o *OutboxConfig) { o.PublishTimeout = 0 }, false},
		{"negative retries", func(o *OutboxConfig) { o.ConsumerMaxRetries = -1 }, false},
		{"zero retry delay", func(o *OutboxConfig) { o.ConsumerRetryDelay = 0 }, false},
		{"zero prefetch", func(o *OutboxConfig) { o.ConsumerPrefetch = 0 }, false},
	}
	for _, tc := range cases {
		c := Default()
		tc.edit(&c.Outbox)
		if err := c.Validate(); (err == nil) != tc.ok {
			t.Errorf("%s: ok=%v, err=%v", tc.name, tc.ok, err)
		}
	}
}
