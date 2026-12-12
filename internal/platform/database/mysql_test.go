package database

import (
	"testing"
	"time"

	gomysql "github.com/go-sql-driver/mysql"

	"github.com/EthanChenLabs/reliable-trade/internal/platform/config"
)

func TestSessionDSN(t *testing.T) {
	base := "rt:rt@tcp(127.0.0.1:3306)/reliable_trade?parseTime=true&loc=UTC"
	cases := []struct {
		name     string
		dsn      string
		wait     time.Duration
		lock     time.Duration
		wantWait string
		wantLock string
	}{
		{name: "adds both", dsn: base, wait: 20 * time.Second, lock: 5 * time.Second, wantWait: "20", wantLock: "5"},
		{name: "disabled", dsn: base},
		{name: "dsn wins", dsn: base + "&wait_timeout=60", wait: 20 * time.Second, lock: 5 * time.Second, wantWait: "60", wantLock: "5"},
	}
	for _, tc := range cases {
		got, err := SessionDSN(config.MySQLConfig{DSN: tc.dsn, SessionWaitTimeout: tc.wait, LockWaitTimeout: tc.lock})
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		dc, err := gomysql.ParseDSN(got)
		if err != nil {
			t.Fatalf("%s: reparse %q: %v", tc.name, got, err)
		}
		if dc.Params["wait_timeout"] != tc.wantWait || dc.Params["innodb_lock_wait_timeout"] != tc.wantLock {
			t.Errorf("%s: params %v", tc.name, dc.Params)
		}
		if !dc.ParseTime || dc.Loc != time.UTC || dc.DBName != "reliable_trade" {
			t.Errorf("%s: lost original settings: %q", tc.name, got)
		}
	}
	if _, err := SessionDSN(config.MySQLConfig{DSN: "not a dsn"}); err == nil {
		t.Error("accepted invalid dsn")
	}
}
