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

func TestHandlerExportsVersionLabel(t *testing.T) {
	r := newRegistry("v9.9.9", "server")
	r.RegisterMQ(fakeMQ{up: true})
	OrderCreate.WithLabelValues("success", "").Inc()
	HTTPRequests.WithLabelValues("GET", "/x", "200").Inc()

	w := httptest.NewRecorder()
	r.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body, _ := io.ReadAll(w.Body)
	out := string(body)
	for _, want := range []string{
		`rt_order_create_total{code="",component="server",result="success",version="v9.9.9"}`,
		`rt_http_requests_total{code="200",component="server",method="GET",route="/x",version="v9.9.9"}`,
		`rt_rabbitmq_connected{component="server",version="v9.9.9"} 1`,
		`rt_rabbitmq_reconnects_total{component="server",version="v9.9.9"} 3`,
		"go_goroutines ",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s", want)
		}
	}
}
