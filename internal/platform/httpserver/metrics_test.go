package httpserver

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	gomysql "github.com/go-sql-driver/mysql"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/EthanChenLabs/reliable-trade/internal/platform/metrics"
)

func TestMetricsUseRouteTemplate(t *testing.T) {
	r := newTestEngine()
	r.GET("/orders/:order_no", func(c *gin.Context) { c.Status(http.StatusOK) })
	r.POST("/busy", func(c *gin.Context) { WriteError(c, &gomysql.MySQLError{Number: 1205}) })
	r.POST("/dbdown", func(c *gin.Context) { WriteError(c, gomysql.ErrInvalidConn) })
	r.GET("/healthz", func(c *gin.Context) { c.Status(http.StatusOK) })

	before := func(method, route, code string) float64 {
		return testutil.ToFloat64(metrics.HTTPRequests.WithLabelValues(method, route, code))
	}
	order0 := before("GET", "/orders/:order_no", "200")
	unmatched0 := before("other", "unmatched", "404")
	panic0 := before("GET", "/panic", "500")
	busy0 := before("POST", "/busy", "503")
	dbdown0 := before("POST", "/dbdown", "503")
	unavailable0 := testutil.ToFloat64(metrics.DBUnavailable.WithLabelValues("/dbdown"))
	conflicts0 := testutil.ToFloat64(metrics.DBLockConflicts.WithLabelValues("/busy"))

	for _, p := range []string{"/orders/A1", "/orders/B2"} {
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, p, nil))
	}
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("PROPFIND", "/random/path/123", nil))
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/panic", nil))
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/busy", nil))
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/dbdown", nil))

	if got := before("GET", "/orders/:order_no", "200") - order0; got != 2 {
		t.Errorf("route template count = %v, want 2", got)
	}
	if got := before("other", "unmatched", "404") - unmatched0; got != 1 {
		t.Errorf("unmatched count = %v, want 1", got)
	}
	if got := before("GET", "/panic", "500") - panic0; got != 1 {
		t.Errorf("panic count = %v, want 1", got)
	}
	if got := before("POST", "/busy", "503") - busy0; got != 1 {
		t.Errorf("busy count = %v, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.DBLockConflicts.WithLabelValues("/busy")) - conflicts0; got != 1 {
		t.Errorf("lock conflict count = %v, want 1", got)
	}
	if got := before("POST", "/dbdown", "503") - dbdown0; got != 1 {
		t.Errorf("dbdown count = %v, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.DBUnavailable.WithLabelValues("/dbdown")) - unavailable0; got != 1 {
		t.Errorf("db unavailable count = %v, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.DBLockConflicts.WithLabelValues("/dbdown")); got != 0 {
		t.Errorf("db unavailable counted as lock conflict: %v", got)
	}

	// 探针不计入：series 数不因 /healthz 增加。
	probes1 := testutil.CollectAndCount(metrics.HTTPRequests)
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if testutil.CollectAndCount(metrics.HTTPRequests) != probes1 {
		t.Error("/healthz should not be counted")
	}
	if got := testutil.ToFloat64(metrics.HTTPInFlight); got != 0 {
		t.Errorf("in-flight = %v, want 0", got)
	}
}
