package httpserver

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	gomysql "github.com/go-sql-driver/mysql"
)

func TestWriteErrorStatus(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		err        error
		status     int
		retryAfter string
	}{
		{fmt.Errorf("reserve: %w", &gomysql.MySQLError{Number: 1205, Message: "Lock wait timeout exceeded"}), http.StatusServiceUnavailable, "1"},
		{&gomysql.MySQLError{Number: 1213, Message: "Deadlock found"}, http.StatusServiceUnavailable, "1"},
		{fmt.Errorf("create: %w", gomysql.ErrInvalidConn), http.StatusServiceUnavailable, "2"},
		{&gomysql.MySQLError{Number: 1040, Message: "Too many connections"}, http.StatusServiceUnavailable, "2"},
		{ErrNotFound, http.StatusNotFound, ""},
		{errors.New("boom"), http.StatusInternalServerError, ""},
	}
	for _, tc := range cases {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
		WriteError(c, tc.err)
		if w.Code != tc.status || w.Header().Get("Retry-After") != tc.retryAfter {
			t.Errorf("%v: status %d retry-after %q", tc.err, w.Code, w.Header().Get("Retry-After"))
		}
	}
}

func TestErrorCode(t *testing.T) {
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{&gomysql.MySQLError{Number: 1213}, http.StatusServiceUnavailable, "BUSY"},
		{driver.ErrBadConn, http.StatusServiceUnavailable, "DB_UNAVAILABLE"},
		{NewError(http.StatusConflict, "OUT_OF_STOCK", "x"), http.StatusConflict, "OUT_OF_STOCK"},
		{fmt.Errorf("wrap: %w", ErrNotFound), http.StatusNotFound, "NOT_FOUND"},
		{errors.New("boom"), http.StatusInternalServerError, "INTERNAL"},
	}
	for _, tc := range cases {
		if status, code := ErrorCode(tc.err); status != tc.status || code != tc.code {
			t.Errorf("%v: got %d %s", tc.err, status, code)
		}
	}
}
