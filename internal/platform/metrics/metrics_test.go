package metrics

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fakeMQ struct{ up bool }

func (f fakeMQ) Connected() bool    { return f.up }
func (f fakeMQ) Reconnects() uint64 { return 3 }

type fakeRedis struct{ up bool }

func (f fakeRedis) Available() bool      { return f.up }
func (f fakeRedis) Degradations() uint64 { return 2 }
func (f fakeRedis) Recoveries() uint64   { return 1 }

func TestHandlerExportsVersionLabel(t *testing.T) {
	r := newRegistry("v9.9.9", "server")
	r.RegisterMQ(fakeMQ{up: true})
	r.RegisterRedis(fakeRedis{up: false})
	OrderCreate.WithLabelValues("success", "").Inc()
	HTTPRequests.WithLabelValues("GET", "/x", "200").Inc()
	RedisOperations.WithLabelValues("inventory_stock", "fallback").Inc()
	RedisFallbacks.WithLabelValues("inventory_stock", "circuit_open").Inc()
	OutboxPublished.WithLabelValues("order.paid", "ok").Inc()
	OutboxPending.Set(4)
	MQConsumed.WithLabelValues("order.notifier", "order.paid", "applied").Inc()

	w := httptest.NewRecorder()
	r.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body, _ := io.ReadAll(w.Body)
	out := string(body)
	for _, want := range []string{
		`rt_order_create_total{code="",component="server",result="success",version="v9.9.9"}`,
		`rt_http_requests_total{code="200",component="server",method="GET",route="/x",version="v9.9.9"}`,
		`rt_rabbitmq_connected{component="server",version="v9.9.9"} 1`,
		`rt_rabbitmq_reconnects_total{component="server",version="v9.9.9"} 3`,
		`rt_redis_available{component="server",version="v9.9.9"} 0`,
		`rt_redis_degradations_total{component="server",version="v9.9.9"} 2`,
		`rt_redis_recoveries_total{component="server",version="v9.9.9"} 1`,
		`rt_redis_operations_total{component="server",feature="inventory_stock",result="fallback",version="v9.9.9"}`,
		`rt_redis_fallback_total{component="server",feature="inventory_stock",reason="circuit_open",version="v9.9.9"}`,
		`rt_outbox_published_total{component="server",event_type="order.paid",result="ok",version="v9.9.9"}`,
		`rt_outbox_pending{component="server",version="v9.9.9"} 4`,
		`rt_mq_consumed_total{component="server",consumer="order.notifier",event_type="order.paid",result="applied",version="v9.9.9"}`,
		"go_goroutines ",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s", want)
		}
	}
}
