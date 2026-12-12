// Package reconcile 是订单、支付、库存的一致性对账（计划 §03"对账"、状态机文档各节的不变量）。
//
// 对账是只读的旁路校验：它不修改任何业务数据，只把发现的问题写入 reconciliation_runs / reconciliation_issues，
// 由人工或后续的补偿任务处理。它也刻意不复用业务模块的代码，直接按文档约定的不变量查库，
// 这样业务代码里的 bug 不会同时"骗过"对账。
//
// 租户边界（ADR 0001"系统定时任务"例外）：唯一的跨租户查询是 SystemScanTenants 与
// systemScanUnattributedCallbacks；其余查询都以单个租户为单位并显式带 tenant_id 条件。
// 每个租户在一个只读、可重复读的事务里完成，保证同一租户的各项检查看到同一个快照，不会因在途事务误报。
package reconcile

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"gorm.io/gorm"
)

// Severity 区分需要处理的错误与可预期、已有后续动作的提醒。
type Severity string

const (
	// SeverityError 违反不变量，需要人工排查或补偿。
	SeverityError Severity = "ERROR"
	// SeverityWarn 状态机允许、但需要跟进的情况（如迟到支付已建退款单、超时订单待关闭）。
	SeverityWarn Severity = "WARN"
)

// 问题类型，写入 reconciliation_issues.type（≤ 32 字符）。
const (
	TypeStockReservedDrift    = "STOCK_RESERVED_DRIFT"    // inventories.reserved ≠ Σ RESERVED 预占
	TypeOrderTotalMismatch    = "ORDER_TOTAL_MISMATCH"    // 订单总额 ≠ Σ 明细
	TypeReservationMismatch   = "RESERVATION_MISMATCH"    // 预占缺失或状态与订单不对应
	TypeStatusLogMismatch     = "STATUS_LOG_MISMATCH"     // 最后一条状态日志 ≠ 订单状态
	TypeUnknownStatus         = "UNKNOWN_ORDER_STATUS"    // 订单状态不在状态机里
	TypeOrderOverdue          = "ORDER_OVERDUE"           // 超过支付截止仍为 PENDING_PAYMENT
	TypePaymentAmountMismatch = "PAYMENT_AMOUNT_MISMATCH" // 支付单金额 / 币种 ≠ 订单
	TypePaymentStateMismatch  = "PAYMENT_STATE_MISMATCH"  // 订单已结束仍有 PENDING 支付单
	TypePaymentNotApplied     = "PAYMENT_NOT_APPLIED"     // 支付成功但订单仍待支付
	TypePaidWithoutPayment    = "PAID_WITHOUT_PAYMENT"    // 订单已支付但没有成功的支付单
	TypeLatePayment           = "LATE_PAYMENT"            // 迟到 / 重复支付，已建退款单
	TypeLatePaymentNoRefund   = "LATE_PAYMENT_NO_REFUND"  // 迟到 / 重复支付，缺退款单
	TypeCallbackRejected      = "CALLBACK_REJECTED"       // 被拒绝的渠道回调
	TypeRefundMismatch        = "REFUND_MISMATCH"         // 退款与订单、支付单不一致
	TypeRefundFailed          = "REFUND_FAILED"           // 迟到支付退款已耗尽重试
)

// Issue 是一条对账问题。
type Issue struct {
	TenantID uint64         `json:"tenant_id"` // 0 = 无法归属租户（如未知 payment_no 的回调）
	Type     string         `json:"type"`
	Severity Severity       `json:"severity"`
	RefNo    string         `json:"ref_no"` // order_no / payment_no / sku
	Detail   map[string]any `json:"detail"`
}

// ErrUnknownTenant 表示 Options.TenantID 指定的租户不存在。
var ErrUnknownTenant = errors.New("unknown tenant")

// Options 控制一次对账。
type Options struct {
	// TenantID 为 0 表示全部租户。
	TenantID uint64
	// [From, To) 是订单创建时间与回调接收时间的窗口（UTC）。库存检查是时点快照，不受窗口限制。
	From, To time.Time
	// OverdueGrace 是超过支付截止多久仍未关闭才报 ORDER_OVERDUE。默认 5 分钟。
	OverdueGrace time.Duration
	// DryRun 为 true 时只返回报告，不写 reconciliation_* 表。
	DryRun bool
	// BatchSize 是每批加载的订单数。默认 500。
	BatchSize int
	// Now 用于判断超时，默认当前 UTC 时间。
	Now func() time.Time
}

// Report 是对账结果。
type Report struct {
	RunID         uint64    `json:"run_id,omitempty"`
	TenantID      uint64    `json:"tenant_id,omitempty"`
	From          time.Time `json:"from"`
	To            time.Time `json:"to"`
	Tenants       int       `json:"tenants"`
	OrdersChecked int       `json:"orders_checked"`
	SKUsChecked   int       `json:"skus_checked"`
	Issues        []Issue   `json:"issues"`
}

// Count 返回指定级别的问题数。
func (r Report) Count(sev Severity) int {
	n := 0
	for _, i := range r.Issues {
		if i.Severity == sev {
			n++
		}
	}
	return n
}

// ByType 按类型汇总问题数。
func (r Report) ByType() map[string]int {
	m := map[string]int{}
	for _, i := range r.Issues {
		m[i.Type]++
	}
	return m
}

// Run 执行一次对账。非 DryRun 时先写入 RUNNING 状态的运行记录，结束后写入问题并标记 DONE（出错标记 FAILED）。
func Run(ctx context.Context, db *gorm.DB, opts Options) (Report, error) {
	if opts.OverdueGrace <= 0 {
		opts.OverdueGrace = 5 * time.Minute
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = 500
	}
	if opts.Now == nil {
		opts.Now = func() time.Time { return time.Now().UTC() }
	}
	opts.From, opts.To = opts.From.UTC(), opts.To.UTC()
	if !opts.From.Before(opts.To) {
		return Report{}, fmt.Errorf("reconcile: empty window [%s, %s)", opts.From, opts.To)
	}
	rep := Report{TenantID: opts.TenantID, From: opts.From, To: opts.To, Issues: []Issue{}}
	db = db.WithContext(ctx)
	if opts.TenantID != 0 {
		var n int64
		if err := db.Raw(`SELECT COUNT(*) FROM tenants WHERE id = ?`, opts.TenantID).Scan(&n).Error; err != nil {
			return rep, err
		}
		if n == 0 {
			return rep, fmt.Errorf("%w: %d", ErrUnknownTenant, opts.TenantID)
		}
	}

	if !opts.DryRun {
		id, err := startRun(db, opts)
		if err != nil {
			return rep, err
		}
		rep.RunID = id
	}

	err := collect(ctx, db, opts, &rep)
	sort.SliceStable(rep.Issues, func(i, j int) bool {
		a, b := rep.Issues[i], rep.Issues[j]
		if a.TenantID != b.TenantID {
			return a.TenantID < b.TenantID
		}
		if a.Type != b.Type {
			return a.Type < b.Type
		}
		return a.RefNo < b.RefNo
	})
	if opts.DryRun {
		return rep, err
	}
	if err != nil {
		if ferr := finishRun(db, rep.RunID, "FAILED", nil); ferr != nil {
			err = errors.Join(err, ferr)
		}
		return rep, err
	}
	return rep, finishRun(db, rep.RunID, "DONE", rep.Issues)
}

func collect(ctx context.Context, db *gorm.DB, opts Options, rep *Report) error {
	tenants := []uint64{opts.TenantID}
	if opts.TenantID == 0 {
		var err error
		if tenants, err = SystemScanTenants(db); err != nil {
			return err
		}
		issues, err := systemScanUnattributedCallbacks(db, opts.From, opts.To)
		if err != nil {
			return err
		}
		rep.Issues = append(rep.Issues, issues...)
	}
	for _, tid := range tenants {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := checkTenant(db, tid, opts, rep); err != nil {
			return fmt.Errorf("tenant %d: %w", tid, err)
		}
		rep.Tenants++
	}
	return nil
}

// SystemScanTenants 是对账专用的跨租户扫描（ADR 0001 例外）：列出所有租户。
func SystemScanTenants(db *gorm.DB) ([]uint64, error) {
	var ids []uint64
	err := db.Raw(`SELECT id FROM tenants ORDER BY id`).Scan(&ids).Error
	return ids, err
}

// systemScanUnattributedCallbacks 找出无法归属租户的被拒回调（未知 payment_no）。
func systemScanUnattributedCallbacks(db *gorm.DB, from, to time.Time) ([]Issue, error) {
	return rejectedCallbacks(db, `tenant_id IS NULL`, nil, from, to, 0)
}

func rejectedCallbacks(db *gorm.DB, cond string, args []any, from, to time.Time, tid uint64) ([]Issue, error) {
	var rows []struct {
		Kind         string
		RefNo        string
		ChannelTxnID string
		Channel      string
		Payload      string
		ReceivedAt   time.Time
	}
	q := `SELECT kind, ref_no, channel_txn_id, channel, CAST(payload AS CHAR) AS payload, received_at
		FROM payment_callbacks WHERE result = 'REJECTED' AND received_at >= ? AND received_at < ? AND ` + cond + ` ORDER BY id`
	if err := db.Raw(q, append([]any{from, to}, args...)...).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]Issue, 0, len(rows))
	for _, r := range rows {
		var payload any = r.Payload
		var parsed map[string]any
		if json.Unmarshal([]byte(r.Payload), &parsed) == nil {
			payload = parsed
		}
		out = append(out, Issue{TenantID: tid, Type: TypeCallbackRejected, Severity: SeverityWarn, RefNo: r.RefNo,
			Detail: map[string]any{"kind": r.Kind, "channel": r.Channel, "channel_txn_id": r.ChannelTxnID,
				"received_at": r.ReceivedAt.UTC().Format(time.RFC3339Nano), "payload": payload}})
	}
	return out, nil
}

// checkTenant 在一个只读、可重复读事务里完成单个租户的全部检查。
func checkTenant(db *gorm.DB, tid uint64, opts Options, rep *Report) error {
	return db.Transaction(func(tx *gorm.DB) error {
		var issues []Issue

		stock, err := loadStock(tx, tid)
		if err != nil {
			return err
		}
		rep.SKUsChecked += len(stock)
		issues = append(issues, checkStock(stock)...)

		now := opts.Now()
		var cursorAt time.Time
		var cursorID uint64
		for {
			batch, err := loadOrders(tx, tid, opts.From, opts.To, cursorAt, cursorID, opts.BatchSize)
			if err != nil {
				return err
			}
			for _, o := range batch {
				issues = append(issues, checkOrder(o, now, opts.OverdueGrace)...)
			}
			rep.OrdersChecked += len(batch)
			if len(batch) < opts.BatchSize {
				break
			}
			last := batch[len(batch)-1]
			cursorAt, cursorID = last.CreatedAt, last.ID
		}

		cbs, err := rejectedCallbacks(tx, `tenant_id = ?`, []any{tid}, opts.From, opts.To, tid)
		if err != nil {
			return err
		}
		issues = append(issues, cbs...)

		for i := range issues {
			issues[i].TenantID = tid
		}
		rep.Issues = append(rep.Issues, issues...)
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
}

func loadStock(tx *gorm.DB, tid uint64) ([]stockRow, error) {
	var rows []stockRow
	err := tx.Raw(`SELECT p.id AS product_id, p.sku,
			i.id IS NOT NULL AS has_inventory,
			COALESCE(i.available, 0) AS available, COALESCE(i.reserved, 0) AS reserved,
			COALESCE((SELECT SUM(r.quantity) FROM inventory_reservations r
				WHERE r.tenant_id = p.tenant_id AND r.product_id = p.id AND r.status = 'RESERVED'), 0) AS sum_reserved
		FROM products p
		LEFT JOIN inventories i ON i.tenant_id = p.tenant_id AND i.product_id = p.id
		WHERE p.tenant_id = ?
		ORDER BY p.id`, tid).Scan(&rows).Error
	return rows, err
}

// loadOrders 按 (created_at, id) 键集分页加载一批订单及其明细汇总、预占、支付单、退款单、最后一条状态日志。
func loadOrders(tx *gorm.DB, tid uint64, from, to, afterAt time.Time, afterID uint64, limit int) ([]orderData, error) {
	var rows []struct {
		ID          uint64
		OrderNo     string
		Status      string
		TotalAmount int64
		Currency    string
		ExpiresAt   time.Time
		CreatedAt   time.Time
	}
	q := tx.Raw(`SELECT id, order_no, status, total_amount, currency, expires_at, created_at
		FROM orders
		WHERE tenant_id = ? AND created_at >= ? AND created_at < ?
		  AND (created_at > ? OR (created_at = ? AND id > ?))
		ORDER BY created_at, id
		LIMIT ?`, tid, from, to, afterAt, afterAt, afterID, limit)
	if err := q.Scan(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	orders := make([]orderData, len(rows))
	for i, r := range rows {
		orders[i] = orderData{ID: r.ID, OrderNo: r.OrderNo, Status: r.Status, TotalAmount: r.TotalAmount,
			Currency: r.Currency, ExpiresAt: r.ExpiresAt, CreatedAt: r.CreatedAt}
	}
	ids := make([]uint64, len(orders))
	idx := make(map[uint64]*orderData, len(orders))
	for i := range orders {
		ids[i] = orders[i].ID
		idx[orders[i].ID] = &orders[i]
	}

	var items []struct {
		OrderID uint64
		N       int
		Total   int64
	}
	if err := tx.Raw(`SELECT order_id, COUNT(*) AS n, SUM(line_amount) AS total FROM order_items
		WHERE tenant_id = ? AND order_id IN ? GROUP BY order_id`, tid, ids).Scan(&items).Error; err != nil {
		return nil, err
	}
	for _, it := range items {
		idx[it.OrderID].ItemCount, idx[it.OrderID].ItemSum = it.N, it.Total
	}

	var res []struct {
		OrderID     uint64
		OrderItemID uint64
		Status      string
		Quantity    int
	}
	if err := tx.Raw(`SELECT order_id, order_item_id, status, quantity FROM inventory_reservations
		WHERE tenant_id = ? AND order_id IN ? ORDER BY id`, tid, ids).Scan(&res).Error; err != nil {
		return nil, err
	}
	for _, r := range res {
		o := idx[r.OrderID]
		o.Reservations = append(o.Reservations, reservationRow{OrderItemID: r.OrderItemID, Status: r.Status, Quantity: r.Quantity})
	}

	var pays []struct {
		OrderID     uint64
		ID          uint64
		PaymentNo   string
		Status      string
		Amount      int64
		Currency    string
		SucceededAt *time.Time
	}
	if err := tx.Raw(`SELECT order_id, id, payment_no, status, amount, currency, succeeded_at FROM payments
		WHERE tenant_id = ? AND order_id IN ? ORDER BY id`, tid, ids).Scan(&pays).Error; err != nil {
		return nil, err
	}
	var refunds []struct {
		OrderID   uint64
		PaymentID uint64
		RefundNo  string
		Reason    string
		Status    string
		Amount    int64
	}
	if err := tx.Raw(`SELECT order_id, payment_id, refund_no, reason, status, amount FROM refunds
		WHERE tenant_id = ? AND order_id IN ? ORDER BY id`, tid, ids).Scan(&refunds).Error; err != nil {
		return nil, err
	}
	refundsByPayment := map[uint64][]refundRow{}
	paymentOrders := make(map[uint64]uint64, len(pays))
	for _, p := range pays {
		paymentOrders[p.ID] = p.OrderID
	}
	for _, r := range refunds {
		if paymentOrders[r.PaymentID] != r.OrderID {
			o := idx[r.OrderID]
			o.OrphanRefunds = append(o.OrphanRefunds, r.RefundNo)
			continue
		}
		refundsByPayment[r.PaymentID] = append(refundsByPayment[r.PaymentID],
			refundRow{RefundNo: r.RefundNo, Reason: r.Reason, Status: r.Status, Amount: r.Amount})
	}
	for _, p := range pays {
		o := idx[p.OrderID]
		o.Payments = append(o.Payments, paymentRow{ID: p.ID, PaymentNo: p.PaymentNo, Status: p.Status, Amount: p.Amount,
			Currency: p.Currency, SucceededAt: p.SucceededAt, Refunds: refundsByPayment[p.ID]})
	}

	var logs []struct {
		OrderID  uint64
		ToStatus string
	}
	if err := tx.Raw(`SELECT l.order_id, l.to_status FROM order_status_logs l
		JOIN (SELECT MAX(id) AS id FROM order_status_logs WHERE tenant_id = ? AND order_id IN ? GROUP BY order_id) m
		  ON m.id = l.id`, tid, ids).Scan(&logs).Error; err != nil {
		return nil, err
	}
	for _, l := range logs {
		s := l.ToStatus
		idx[l.OrderID].LastLog = &s
	}
	return orders, nil
}

func startRun(db *gorm.DB, opts Options) (uint64, error) {
	var tid any
	if opts.TenantID != 0 {
		tid = opts.TenantID
	}
	var id uint64
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`INSERT INTO reconciliation_runs (tenant_id, window_start, window_end, status) VALUES (?, ?, ?, 'RUNNING')`,
			tid, opts.From, opts.To).Error; err != nil {
			return err
		}
		return tx.Raw(`SELECT LAST_INSERT_ID()`).Scan(&id).Error
	})
	return id, err
}

func finishRun(db *gorm.DB, runID uint64, status string, issues []Issue) error {
	return db.Transaction(func(tx *gorm.DB) error {
		const chunk = 200
		for start := 0; start < len(issues); start += chunk {
			end := min(start+chunk, len(issues))
			rows := make([]map[string]any, 0, end-start)
			for _, is := range issues[start:end] {
				detail := map[string]any{"severity": is.Severity}
				for k, v := range is.Detail {
					detail[k] = v
				}
				b, err := json.Marshal(detail)
				if err != nil {
					return err
				}
				ref := is.RefNo
				if len(ref) > 32 { // reconciliation_issues.ref_no 是 VARCHAR(32)；完整值留在 detail
					detail["ref_no_full"] = ref
					ref = ref[:32]
					if b, err = json.Marshal(detail); err != nil {
						return err
					}
				}
				rows = append(rows, map[string]any{"run_id": runID, "tenant_id": is.TenantID, "type": is.Type,
					"ref_no": ref, "detail": string(b)})
			}
			if err := tx.Table("reconciliation_issues").Create(rows).Error; err != nil {
				return err
			}
		}
		return tx.Exec(`UPDATE reconciliation_runs SET status = ?, issue_count = ? WHERE id = ?`, status, len(issues), runID).Error
	})
}
