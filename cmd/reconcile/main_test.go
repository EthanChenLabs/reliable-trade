package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/EthanChenLabs/reliable-trade/internal/reconcile"
)

func TestParseFlagsWindow(t *testing.T) {
	_, o, err := parseFlags([]string{"-from", "2026-12-10T00:00:00+08:00", "-to", "2026-12-11T00:00:00Z", "-tenant", "7", "-dry-run"})
	if err != nil {
		t.Fatal(err)
	}
	if !o.From.Equal(time.Date(2026, 12, 9, 16, 0, 0, 0, time.UTC)) || !o.To.Equal(time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("window %s – %s", o.From, o.To)
	}
	if o.TenantID != 7 || !o.DryRun || o.From.Location() != time.UTC {
		t.Errorf("opts %+v", o)
	}

	_, o, err = parseFlags([]string{"-since", "2h", "-to", "2026-12-11T10:00:00Z"})
	if err != nil || !o.From.Equal(time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)) {
		t.Errorf("since: %v %s", err, o.From)
	}

	for _, bad := range [][]string{
		{"-from", "2026-12-11T00:00:00Z", "-to", "2026-12-10T00:00:00Z"},
		{"-from", "yesterday"},
		{"-format", "xml"},
	} {
		if _, _, err := parseFlags(bad); err == nil {
			t.Errorf("%v: expected error", bad)
		}
	}
}

func TestExitCodeAndOutput(t *testing.T) {
	warn := reconcile.Issue{TenantID: 1, Type: reconcile.TypeLatePayment, Severity: reconcile.SeverityWarn, RefNo: "P1", Detail: map[string]any{"refund_no": "R1"}}
	errIssue := reconcile.Issue{TenantID: 1, Type: reconcile.TypeStockReservedDrift, Severity: reconcile.SeverityError, RefNo: "SKU-A", Detail: map[string]any{}}

	if c := exitCode(reconcile.Report{}, true); c != 0 {
		t.Errorf("clean: %d", c)
	}
	if c := exitCode(reconcile.Report{Issues: []reconcile.Issue{warn}}, false); c != 0 {
		t.Errorf("warn non-strict: %d", c)
	}
	if c := exitCode(reconcile.Report{Issues: []reconcile.Issue{warn}}, true); c != exitIssues {
		t.Errorf("warn strict: %d", c)
	}
	if c := exitCode(reconcile.Report{Issues: []reconcile.Issue{errIssue}}, false); c != exitIssues {
		t.Errorf("error: %d", c)
	}

	rep := reconcile.Report{RunID: 3, Tenants: 1, OrdersChecked: 2, Issues: []reconcile.Issue{errIssue, warn},
		From: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC), To: time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)}
	var buf bytes.Buffer
	if err := write(&buf, "text", rep); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"run_id=3", "ERROR 1，WARN 1", "STOCK_RESERVED_DRIFT", `"refund_no":"R1"`} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("text output missing %q:\n%s", want, buf.String())
		}
	}
	buf.Reset()
	if err := write(&buf, "json", rep); err != nil {
		t.Fatal(err)
	}
	var back reconcile.Report
	if err := json.Unmarshal(buf.Bytes(), &back); err != nil || len(back.Issues) != 2 || back.RunID != 3 {
		t.Errorf("json round trip: %v %+v", err, back)
	}
}
