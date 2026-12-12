package reconcile

import (
	"slices"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)

func ptr[T any](v T) *T { return &v }

// cleanOrder 构造一个处于 status 的一致订单：两条明细、预占状态与日志都匹配。
func cleanOrder(status string) orderData {
	o := orderData{ID: 1, OrderNo: "O1", Status: status, TotalAmount: 3000, Currency: "CNY",
		ExpiresAt: t0.Add(15 * time.Minute), CreatedAt: t0, ItemCount: 2, ItemSum: 3000, LastLog: ptr(status)}
	rs := expectedReservation[status]
	o.Reservations = []reservationRow{{1, rs, 1}, {2, rs, 2}}
	switch status {
	case orderPaid, orderRefunding:
		o.Payments = []paymentRow{{ID: 10, PaymentNo: "P10", Status: paySucceeded, Amount: 3000, Currency: "CNY", SucceededAt: ptr(t0.Add(time.Minute))}}
		if status == orderRefunding {
			o.Payments[0].Refunds = []refundRow{{RefundNo: "R10", Reason: "USER_REQUEST", Status: "PROCESSING", Amount: 3000}}
		}
	case orderRefunded:
		o.Payments = []paymentRow{{ID: 10, PaymentNo: "P10", Status: payRefunded, Amount: 3000, Currency: "CNY", SucceededAt: ptr(t0.Add(time.Minute))}}
		o.Payments[0].Refunds = []refundRow{{RefundNo: "R10", Reason: "USER_REQUEST", Status: "SUCCEEDED", Amount: 3000}}
	case orderCancelled, orderClosed:
		o.Payments = []paymentRow{{ID: 10, PaymentNo: "P10", Status: "CLOSED", Amount: 3000, Currency: "CNY"}}
	}
	return o
}

func types(is []Issue) []string {
	out := make([]string, 0, len(is))
	for _, i := range is {
		out = append(out, i.Type)
	}
	slices.Sort(out)
	return out
}

func TestCheckOrderCleanStates(t *testing.T) {
	now := t0.Add(time.Minute)
	for _, st := range []string{orderPendingPayment, orderPaid, orderRefunding, orderRefunded, orderCancelled, orderClosed} {
		if got := checkOrder(cleanOrder(st), now, 5*time.Minute); len(got) != 0 {
			t.Errorf("%s: unexpected issues %+v", st, got)
		}
	}
}

func TestCheckOrderViolations(t *testing.T) {
	now := t0.Add(time.Minute)
	tests := []struct {
		name   string
		mutate func(*orderData)
		now    time.Time
		want   []string
	}{
		{"total mismatch", func(o *orderData) { o.TotalAmount = 2999; o.Payments = nil }, now,
			[]string{TypeOrderTotalMismatch}},
		{"no items", func(o *orderData) { o.ItemCount, o.ItemSum, o.Reservations = 0, 0, nil }, now,
			[]string{TypeOrderTotalMismatch}},
		{"missing reservation", func(o *orderData) { o.Reservations = o.Reservations[:1] }, now,
			[]string{TypeReservationMismatch}},
		{"wrong reservation state", func(o *orderData) { o.Reservations[1].Status = resReleased }, now,
			[]string{TypeReservationMismatch}},
		{"no status log", func(o *orderData) { o.LastLog = nil }, now,
			[]string{TypeStatusLogMismatch}},
		{"stale status log", func(o *orderData) {
			o.LastLog = ptr(orderPendingPayment)
			o.Status = orderCancelled
			o.Reservations[0].Status, o.Reservations[1].Status = resReleased, resReleased
		}, now,
			[]string{TypeStatusLogMismatch}},
		{"overdue", func(o *orderData) {}, t0.Add(21 * time.Minute),
			[]string{TypeOrderOverdue}},
		{"within grace", func(o *orderData) {}, t0.Add(19 * time.Minute), nil},
		{"unknown status", func(o *orderData) { o.Status = "SHIPPED"; o.LastLog = ptr("SHIPPED") }, now,
			[]string{TypeUnknownStatus}},
		{"payment not applied", func(o *orderData) {
			o.Payments = []paymentRow{{ID: 1, PaymentNo: "P1", Status: paySucceeded, Amount: 3000, Currency: "CNY", SucceededAt: ptr(now)}}
		}, now, []string{TypePaymentNotApplied}},
		{"payment amount mismatch", func(o *orderData) {
			o.Payments = []paymentRow{{ID: 1, PaymentNo: "P1", Status: payPending, Amount: 1, Currency: "CNY"}}
		}, now, []string{TypePaymentAmountMismatch}},
		{"payment currency mismatch", func(o *orderData) {
			o.Payments = []paymentRow{{ID: 1, PaymentNo: "P1", Status: "FAILED", Amount: 3000, Currency: "USD"}}
		}, now, []string{TypePaymentAmountMismatch}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			o := cleanOrder(orderPendingPayment)
			tc.mutate(&o)
			if got := types(checkOrder(o, tc.now, 5*time.Minute)); !slices.Equal(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCheckPaymentsByOrderState(t *testing.T) {
	late := paymentRow{ID: 20, PaymentNo: "P20", Status: paySucceeded, Amount: 3000, Currency: "CNY", SucceededAt: ptr(t0.Add(2 * time.Minute))}
	withRefund := late
	withRefund.Refunds = []refundRow{{RefundNo: "R1", Reason: refundReasonLatePayment, Status: "PENDING", Amount: 3000}}
	userRefundOnly := late
	userRefundOnly.Refunds = []refundRow{{RefundNo: "R2", Reason: "USER_REQUEST", Status: "PENDING", Amount: 3000}}
	refundedLate := late
	refundedLate.Status = payRefunded
	refundedLate.Refunds = []refundRow{{RefundNo: "R1", Reason: refundReasonLatePayment, Status: "SUCCEEDED", Amount: 3000}}

	tests := []struct {
		name   string
		status string
		mutate func(*orderData)
		want   []string
	}{
		{"paid without payment", orderPaid, func(o *orderData) { o.Payments = nil }, []string{TypePaidWithoutPayment}},
		{"paid with only failed", orderPaid, func(o *orderData) { o.Payments[0].Status = "FAILED" }, []string{TypePaidWithoutPayment}},
		{"refunded order, payment not refunded", orderRefunded, func(o *orderData) { o.Payments[0].Status = paySucceeded }, []string{TypeLatePaymentNoRefund, TypePaidWithoutPayment, TypeRefundMismatch}},
		{"paid twice, second refunded", orderPaid, func(o *orderData) { o.Payments = append(o.Payments, withRefund) }, []string{TypeLatePayment}},
		{"paid twice, no refund", orderPaid, func(o *orderData) { o.Payments = append(o.Payments, late) }, []string{TypeLatePaymentNoRefund}},
		{"paid twice, refund of other kind", orderPaid, func(o *orderData) { o.Payments = append(o.Payments, userRefundOnly) }, []string{TypeLatePaymentNoRefund, TypeRefundMismatch}},
		{"cancelled, late payment refunded", orderCancelled, func(o *orderData) { o.Payments = []paymentRow{withRefund} }, []string{TypeLatePayment}},
		{"closed, late payment no refund", orderClosed, func(o *orderData) { o.Payments = []paymentRow{late} }, []string{TypeLatePaymentNoRefund}},
		{"cancelled, late payment closed loop", orderCancelled, func(o *orderData) { o.Payments = []paymentRow{refundedLate} }, nil},
		{"cancelled with pending payment", orderCancelled, func(o *orderData) { o.Payments[0].Status = payPending }, []string{TypePaymentStateMismatch}},
		{"paid with pending payment", orderPaid, func(o *orderData) {
			o.Payments = append(o.Payments, paymentRow{ID: 30, PaymentNo: "P30", Status: payPending, Amount: 3000, Currency: "CNY"})
		}, []string{TypePaymentStateMismatch}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			o := cleanOrder(tc.status)
			tc.mutate(&o)
			if got := types(checkOrder(o, t0.Add(time.Minute), 5*time.Minute)); !slices.Equal(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// 最早成功的那笔才是"付清订单"的支付；后成功的算多付，与切片顺序无关。
func TestPrimaryPaymentIsEarliest(t *testing.T) {
	o := cleanOrder(orderPaid)
	first := o.Payments[0]
	second := paymentRow{ID: 5, PaymentNo: "P5", Status: paySucceeded, Amount: 3000, Currency: "CNY", SucceededAt: ptr(t0.Add(3 * time.Minute))}
	o.Payments = []paymentRow{second, first}
	got := checkOrder(o, t0.Add(time.Minute), 5*time.Minute)
	if len(got) != 1 || got[0].Type != TypeLatePaymentNoRefund || got[0].RefNo != "P5" {
		t.Fatalf("got %+v", got)
	}
	if got[0].Detail["order_no"] != "O1" {
		t.Errorf("detail should carry order_no: %+v", got[0].Detail)
	}
}

func TestRefundConsistency(t *testing.T) {
	o := cleanOrder(orderClosed)
	p := &o.Payments[0]
	p.Status = paySucceeded
	p.Refunds = []refundRow{{RefundNo: "R1", Reason: refundReasonLatePayment, Status: "FAILED", Amount: 3000}}
	got := checkOrder(o, t0, time.Minute)
	if len(got) != 1 || got[0].Type != TypeRefundFailed || got[0].Severity != SeverityError || got[0].RefNo != "R1" {
		t.Fatalf("exhausted late refund: %+v", got)
	}
	o = cleanOrder(orderRefunded)
	o.Payments[0].Refunds = nil
	if got := checkRefunds(o); len(got) == 0 {
		t.Fatal("missing successful refund was not detected")
	}
	o = cleanOrder(orderRefunding)
	o.Payments[0].Refunds = append(o.Payments[0].Refunds, o.Payments[0].Refunds[0])
	if got := checkRefunds(o); len(got) == 0 {
		t.Fatal("duplicate active refunds were not detected")
	}
}

func TestCheckStock(t *testing.T) {
	rows := []stockRow{
		{ProductID: 1, SKU: "OK", Available: 5, Reserved: 2, SumReserved: 2, HasInventory: true},
		{ProductID: 2, SKU: "DRIFT", Available: 5, Reserved: 3, SumReserved: 2, HasInventory: true},
		{ProductID: 3, SKU: "NO-INV-UNUSED"},
		{ProductID: 4, SKU: "NO-INV-RESERVED", SumReserved: 1},
	}
	got := checkStock(rows)
	if len(got) != 2 || got[0].RefNo != "DRIFT" || got[1].RefNo != "NO-INV-RESERVED" {
		t.Fatalf("got %+v", got)
	}
	for _, is := range got {
		if is.Type != TypeStockReservedDrift || is.Severity != SeverityError {
			t.Errorf("unexpected %+v", is)
		}
	}
}

func TestReportCounts(t *testing.T) {
	r := Report{Issues: []Issue{
		{Type: TypeLatePayment, Severity: SeverityWarn},
		{Type: TypeStockReservedDrift, Severity: SeverityError},
		{Type: TypeStockReservedDrift, Severity: SeverityError},
	}}
	if r.Count(SeverityError) != 2 || r.Count(SeverityWarn) != 1 {
		t.Errorf("counts %d %d", r.Count(SeverityError), r.Count(SeverityWarn))
	}
	if m := r.ByType(); m[TypeStockReservedDrift] != 2 || m[TypeLatePayment] != 1 {
		t.Errorf("by type %v", m)
	}
}
