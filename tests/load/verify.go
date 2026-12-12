package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	_ "github.com/go-sql-driver/mysql"
)

const auditQuery = `
SELECT o.idempotency_key, o.order_no, o.status,
       (SELECT COUNT(*) FROM order_status_logs l WHERE l.tenant_id=o.tenant_id AND l.order_id=o.id AND l.event='CREATE'),
       (SELECT COUNT(*) FROM order_status_logs l WHERE l.tenant_id=o.tenant_id AND l.order_id=o.id AND l.event='PAY_SUCCEEDED'),
       (SELECT COUNT(*) FROM order_status_logs l WHERE l.tenant_id=o.tenant_id AND l.order_id=o.id AND l.event='CANCEL'),
       (SELECT COUNT(*) FROM payments p WHERE p.tenant_id=o.tenant_id AND p.order_id=o.id),
       (SELECT COUNT(*) FROM payments p WHERE p.tenant_id=o.tenant_id AND p.order_id=o.id AND p.status='SUCCEEDED'
           AND p.channel='MOCK' AND p.channel_txn_id=o.idempotency_key AND p.amount=o.total_amount AND p.currency=o.currency),
       (SELECT COALESCE(MAX(p.payment_no), '') FROM payments p WHERE p.tenant_id=o.tenant_id AND p.order_id=o.id),
       (SELECT COUNT(*) FROM payment_callbacks c WHERE c.tenant_id=o.tenant_id AND c.channel='MOCK'
           AND c.kind='PAYMENT' AND c.channel_txn_id=o.idempotency_key AND c.result='APPLIED'
           AND c.ref_no=(SELECT MAX(p.payment_no) FROM payments p WHERE p.tenant_id=o.tenant_id AND p.order_id=o.id))
FROM orders o
WHERE o.tenant_id=? AND o.idempotency_key LIKE ?`

type storedTrade struct {
	Key, OrderNo, Status, PaymentNo              string
	Created, Paid, Cancelled                     int
	Payments, MatchingPayments, AppliedCallbacks int
}

func mismatches(expected trade, actual storedTrade) []string {
	var problems []string
	if expected.OrderNo != actual.OrderNo || expected.Want != actual.Status || actual.Created != 1 {
		problems = append(problems, "order number, final status, or CREATE event differs")
	}
	switch expected.Want {
	case "PAID":
		if expected.PaymentNo == "" || expected.PaymentNo != actual.PaymentNo || actual.Paid != 1 ||
			actual.Cancelled != 0 || actual.Payments != 1 || actual.MatchingPayments != 1 || actual.AppliedCallbacks != 1 {
			problems = append(problems, "expected one matching payment, applied callback and PAY_SUCCEEDED event")
		}
	case "CANCELLED":
		if actual.Cancelled != 1 || actual.Paid != 0 || actual.Payments != 0 || actual.AppliedCallbacks != 0 {
			problems = append(problems, "expected one CANCEL event and no payment")
		}
	default:
		problems = append(problems, "invalid expected terminal state")
	}
	return problems
}

func verify(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	file := fs.String("journal", "", "journal produced by run")
	runID := fs.String("run-id", "", "run ID used by run")
	tenantID := fs.Uint64("tenant-id", 0, "fixture tenant database ID")
	if err := fs.Parse(args); err != nil {
		return err
	}
	dsn := os.Getenv("RT_MYSQL_DSN")
	if fs.NArg() != 0 || !runPattern.MatchString(*runID) || *tenantID == 0 || *file == "" || dsn == "" {
		return errors.New("set RT_MYSQL_DSN and specify -journal, -run-id, -tenant-id")
	}
	expected, err := readJournal(*file)
	if err != nil {
		return err
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, auditQuery, *tenantID, *runID+"-%")
	if err != nil {
		return err
	}
	defer rows.Close()

	actual := make(map[string]storedTrade)
	var problems []string
	for rows.Next() {
		var tr storedTrade
		if err := rows.Scan(&tr.Key, &tr.OrderNo, &tr.Status, &tr.Created, &tr.Paid, &tr.Cancelled,
			&tr.Payments, &tr.MatchingPayments, &tr.PaymentNo, &tr.AppliedCallbacks); err != nil {
			return err
		}
		if _, present := actual[tr.Key]; present {
			problems = append(problems, tr.Key+": multiple rows")
		}
		actual[tr.Key] = tr
	}
	if err := rows.Err(); err != nil {
		return err
	}
	total := len(actual)
	var matching, paid, cancelled int
	for _, tr := range expected {
		if !strings.HasPrefix(tr.Key, *runID+"-") {
			return fmt.Errorf("journal key %q is outside run %q", tr.Key, *runID)
		}
		row, present := actual[tr.Key]
		delete(actual, tr.Key)
		switch {
		case tr.Error != "":
			problems = append(problems, tr.Key+": unconfirmed client trade (database status "+row.Status+")")
		case !present:
			problems = append(problems, tr.Key+": order missing in database")
		default:
			diffs := mismatches(tr, row)
			if len(diffs) != 0 {
				problems = append(problems, tr.Key+": "+strings.Join(diffs, ", "))
				continue
			}
			matching++
			if row.Status == "PAID" {
				paid++
			} else {
				cancelled++
			}
		}
	}
	for key := range actual {
		problems = append(problems, key+": unexpected order in database")
	}
	if err := json.NewEncoder(os.Stdout).Encode(map[string]any{
		"journal_trades": len(expected), "database_orders": total, "matching": matching,
		"paid": paid, "cancelled": cancelled, "mismatch_count": len(problems),
	}); err != nil {
		return err
	}
	if len(problems) != 0 {
		return fmt.Errorf("%d journal mismatches; first: %s", len(problems), problems[0])
	}
	return nil
}
