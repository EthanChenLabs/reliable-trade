package reconcile

import (
	"sort"
	"time"
)

// 状态常量与各业务模块保持一致（docs/architecture/state-machines.md）。
// 对账是只读的旁路校验，刻意不导入业务模块，避免对账结果被业务代码的同一个 bug 掩盖。
const (
	orderPendingPayment = "PENDING_PAYMENT"
	orderPaid           = "PAID"
	orderCancelled      = "CANCELLED"
	orderClosed         = "CLOSED"
	orderRefunding      = "REFUNDING"
	orderRefunded       = "REFUNDED"

	payPending   = "PENDING"
	paySucceeded = "SUCCEEDED"
	payRefunded  = "REFUNDED"

	resReserved  = "RESERVED"
	resConfirmed = "CONFIRMED"
	resReleased  = "RELEASED"
	resRestocked = "RESTOCKED"

	refundReasonLatePayment = "LATE_PAYMENT"
)

// expectedReservation 是订单各状态下预占记录应处的状态（状态机文档 §2 表格）。
var expectedReservation = map[string]string{
	orderPendingPayment: resReserved,
	orderPaid:           resConfirmed,
	orderRefunding:      resConfirmed,
	orderCancelled:      resReleased,
	orderClosed:         resReleased,
	orderRefunded:       resRestocked,
}

type orderData struct {
	ID          uint64
	OrderNo     string
	Status      string
	TotalAmount int64
	Currency    string
	ExpiresAt   time.Time
	CreatedAt   time.Time

	ItemCount int
	ItemSum   int64

	Reservations  []reservationRow
	Payments      []paymentRow
	OrphanRefunds []string
	LastLog       *string // 最近一条 order_status_logs.to_status；nil = 没有日志
}

type reservationRow struct {
	OrderItemID uint64
	Status      string
	Quantity    int
}

type paymentRow struct {
	ID          uint64
	PaymentNo   string
	Status      string
	Amount      int64
	Currency    string
	SucceededAt *time.Time
	Refunds     []refundRow
}

type refundRow struct {
	RefundNo string
	Reason   string
	Status   string
	Amount   int64
}

type stockRow struct {
	ProductID    uint64
	SKU          string
	Available    int
	Reserved     int
	SumReserved  int
	HasInventory bool
}

// checkOrder 对单个订单做全部订单侧检查。纯函数，便于单元测试。
func checkOrder(o orderData, now time.Time, overdueGrace time.Duration) []Issue {
	var out []Issue
	add := func(typ string, sev Severity, detail map[string]any) {
		if detail == nil {
			detail = map[string]any{}
		}
		detail["order_status"] = o.Status
		out = append(out, Issue{Type: typ, Severity: sev, RefNo: o.OrderNo, Detail: detail})
	}

	// 1. 金额：订单总额 = Σ 明细金额，且至少一条明细。
	if o.ItemCount == 0 || o.TotalAmount != o.ItemSum {
		add(TypeOrderTotalMismatch, SeverityError, map[string]any{
			"total_amount": o.TotalAmount, "items_sum": o.ItemSum, "item_count": o.ItemCount})
	}

	// 2. 预占：每条明细一条预占，状态与订单状态对应。
	if want, ok := expectedReservation[o.Status]; ok {
		bad := map[string]int{}
		for _, r := range o.Reservations {
			if r.Status != want {
				bad[r.Status]++
			}
		}
		if len(o.Reservations) != o.ItemCount || len(bad) > 0 {
			add(TypeReservationMismatch, SeverityError, map[string]any{
				"want_status": want, "unexpected": bad,
				"reservations": len(o.Reservations), "items": o.ItemCount})
		}
	} else {
		add(TypeUnknownStatus, SeverityError, nil)
	}

	// 3. 状态日志：最后一条迁移日志的目标状态必须等于订单当前状态。
	if o.LastLog == nil || *o.LastLog != o.Status {
		var last any
		if o.LastLog != nil {
			last = *o.LastLog
		}
		add(TypeStatusLogMismatch, SeverityError, map[string]any{"last_log_to_status": last})
	}

	// 4. 超时未关闭：超时关闭任务的兜底观测。
	if o.Status == orderPendingPayment && now.After(o.ExpiresAt.Add(overdueGrace)) {
		add(TypeOrderOverdue, SeverityWarn, map[string]any{
			"expires_at": o.ExpiresAt.UTC().Format(time.RFC3339Nano), "overdue": now.Sub(o.ExpiresAt).Round(time.Second).String()})
	}

	// 5. 支付单。
	out = append(out, checkPayments(o)...)
	out = append(out, checkRefunds(o)...)
	return out
}

// checkRefunds 仅支持全额退款。可以有历史失败单，但一笔支付最多有一笔在途或成功的退款。
func checkRefunds(o orderData) []Issue {
	var out []Issue
	add := func(typ, ref, reason string) {
		out = append(out, Issue{Type: typ, Severity: SeverityError, RefNo: ref, Detail: map[string]any{"order_no": o.OrderNo, "reason": reason}})
	}
	for _, no := range o.OrphanRefunds {
		add(TypeRefundMismatch, no, "missing_payment")
	}
	userActive, userSucceeded := 0, 0
	for _, p := range o.Payments {
		active, succeeded := 0, 0
		for _, r := range p.Refunds {
			user := r.Reason == "USER_REQUEST"
			if r.Amount != p.Amount || (!user && r.Reason != refundReasonLatePayment) {
				add(TypeRefundMismatch, r.RefundNo, "amount_or_reason")
			}
			switch r.Status {
			case "PENDING", "PROCESSING":
				active++
				if user {
					userActive++
				}
			case "SUCCEEDED":
				succeeded++
				if user {
					userSucceeded++
				}
			case "FAILED":
				if r.Reason == refundReasonLatePayment {
					add(TypeRefundFailed, r.RefundNo, "late_payment_not_refunded")
				}
			default:
				add(TypeRefundMismatch, r.RefundNo, "unknown_status")
			}
		}
		if active+succeeded > 1 || (p.Status == payRefunded) != (succeeded == 1) ||
			(len(p.Refunds) > 0 && p.Status != paySucceeded && p.Status != payRefunded) {
			add(TypeRefundMismatch, p.PaymentNo, "payment_state")
		}
	}
	if userActive > 1 || userSucceeded > 1 || (o.Status == orderRefunding) != (userActive == 1) || (o.Status == orderRefunded) != (userSucceeded == 1) {
		add(TypeRefundMismatch, o.OrderNo, "order_state")
	}
	return out
}

func checkPayments(o orderData) []Issue {
	var out []Issue
	add := func(typ string, sev Severity, ref string, detail map[string]any) {
		detail["order_no"] = o.OrderNo
		detail["order_status"] = o.Status
		out = append(out, Issue{Type: typ, Severity: sev, RefNo: ref, Detail: detail})
	}

	for _, p := range o.Payments {
		if p.Amount != o.TotalAmount || p.Currency != o.Currency {
			add(TypePaymentAmountMismatch, SeverityError, p.PaymentNo, map[string]any{
				"payment_amount": p.Amount, "payment_currency": p.Currency,
				"order_amount": o.TotalAmount, "order_currency": o.Currency})
		}
		// 订单已离开 PENDING_PAYMENT，却还有 PENDING 支付单：取消 / 关闭时应同事务关闭。
		if p.Status == payPending && o.Status != orderPendingPayment {
			add(TypePaymentStateMismatch, SeverityError, p.PaymentNo, map[string]any{"payment_status": p.Status})
		}
	}

	// 找出"付清订单的那一笔"：按成功时间最早。其余成功的支付都是多付 / 迟到，必须有退款单。
	var captured []paymentRow
	for _, p := range o.Payments {
		if p.Status == paySucceeded || p.Status == payRefunded {
			captured = append(captured, p)
		}
	}
	sort.SliceStable(captured, func(i, j int) bool {
		a, b := captured[i].SucceededAt, captured[j].SucceededAt
		if a == nil || b == nil {
			return a != nil
		}
		return a.Before(*b)
	})

	var primary *paymentRow
	switch o.Status {
	case orderPendingPayment:
		for _, p := range captured {
			if p.Status == paySucceeded {
				add(TypePaymentNotApplied, SeverityError, p.PaymentNo, map[string]any{"payment_status": p.Status})
			}
		}
		return out
	case orderPaid, orderRefunding:
		for i := range captured {
			if captured[i].Status == paySucceeded {
				primary = &captured[i]
				break
			}
		}
		if primary == nil {
			add(TypePaidWithoutPayment, SeverityError, o.OrderNo, map[string]any{"captured_payments": len(captured)})
		}
	case orderRefunded:
		for i := range captured {
			if captured[i].Status == payRefunded {
				primary = &captured[i]
				break
			}
		}
		if primary == nil {
			add(TypePaidWithoutPayment, SeverityError, o.OrderNo, map[string]any{"captured_payments": len(captured)})
		}
	}

	for _, p := range captured {
		if primary != nil && p.ID == primary.ID {
			continue
		}
		if p.Status != paySucceeded {
			continue // 已退款（REFUNDED）的迟到支付，闭环
		}
		var refund *refundRow
		for i := range p.Refunds {
			if p.Refunds[i].Reason == refundReasonLatePayment {
				refund = &p.Refunds[i]
				break
			}
		}
		if refund == nil {
			add(TypeLatePaymentNoRefund, SeverityError, p.PaymentNo, map[string]any{"amount": p.Amount})
			continue
		}
		if refund.Status == "FAILED" {
			continue // checkRefunds 已报告需要人工处理的 REFUND_FAILED。
		}
		add(TypeLatePayment, SeverityWarn, p.PaymentNo, map[string]any{
			"amount": p.Amount, "refund_no": refund.RefundNo, "refund_status": refund.Status})
	}
	return out
}

// checkStock 校验库存不变量 reserved = Σ RESERVED 预占（状态机文档 §4）。
//
// 守恒式"初始库存 + 入库调整 = available + reserved + Σ CONFIRMED"需要入库流水（inventory_adjustments，按需引入），
// 目前没有可信的初始库存来源，暂不校验；集成测试在已知初始库存的前提下校验它。
func checkStock(rows []stockRow) []Issue {
	var out []Issue
	for _, r := range rows {
		if !r.HasInventory && r.SumReserved == 0 {
			continue
		}
		if !r.HasInventory || r.Reserved != r.SumReserved || r.Available < 0 || r.Reserved < 0 {
			out = append(out, Issue{Type: TypeStockReservedDrift, Severity: SeverityError, RefNo: r.SKU, Detail: map[string]any{
				"product_id": r.ProductID, "available": r.Available, "reserved": r.Reserved,
				"sum_reserved_reservations": r.SumReserved, "has_inventory_row": r.HasInventory}})
		}
	}
	return out
}
