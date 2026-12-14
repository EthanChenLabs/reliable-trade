package order

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	randv2 "math/rand/v2"
	"net/http"
	"sort"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/EthanChenLabs/reliable-trade/internal/inventory"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/config"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/database"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/httpserver"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/idempotency"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/logger"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/tenant"
)

// 订单相关业务错误。
var (
	ErrStateConflict = httpserver.NewError(http.StatusConflict, "ORDER_STATE_CONFLICT", "order status does not allow this operation")
	ErrExpired       = httpserver.NewError(http.StatusConflict, "ORDER_EXPIRED", "order payment deadline has passed")
)

// 下单请求的限制。
const (
	MaxLines    = 50
	MaxQuantity = 999
)

// PaymentCloser 由 payment 模块实现，在订单取消或超时时同事务关闭所有 PENDING 支付单。
// 用接口在装配时注入，避免 order 与 payment 包互相导入。
type PaymentCloser interface {
	CloseOpenPayments(ctx context.Context, tx *gorm.DB, orderID uint64) error
}

// Meta 是状态迁移的审计信息。
type Meta struct {
	Operator  string // user:123 / system:payment-callback
	RequestID string
}

// Service 是 order 模块的业务服务，也是对 payment 模块暴露的接口。
type Service struct {
	inv        *inventory.Service
	payTimeout time.Duration
	now        func() time.Time
	closer     PaymentCloser
	drillFault config.OrderDrillFault
}

// NewService 创建 Service。
func NewService(inv *inventory.Service, payTimeout time.Duration) *Service {
	return &Service{inv: inv, payTimeout: payTimeout, now: func() time.Time { return time.Now().UTC() }}
}

// SetPaymentCloser 在装配阶段注入 payment 模块。
func (s *Service) SetPaymentCloser(c PaymentCloser) { s.closer = c }

// LineInput 是下单请求中的一行。
type LineInput struct {
	SKU      string `json:"sku"`
	Quantity int    `json:"quantity"`
}

// CreateInput 是下单参数。
type CreateInput struct {
	UserID         uint64
	IdempotencyKey string
	Lines          []LineInput
	Meta           Meta
}

// normalize 合并相同 SKU 并按 SKU 排序，保证语义相同的请求得到相同的指纹。
func normalize(lines []LineInput) ([]LineInput, error) {
	if len(lines) == 0 {
		return nil, httpserver.NewError(http.StatusBadRequest, "INVALID_ARGUMENT", "items must not be empty")
	}
	merged := map[string]int{}
	for _, l := range lines {
		if l.SKU == "" || len(l.SKU) > 64 {
			return nil, httpserver.NewError(http.StatusBadRequest, "INVALID_ARGUMENT", "sku must be 1-64 chars")
		}
		if l.Quantity < 1 || l.Quantity > MaxQuantity {
			return nil, httpserver.NewError(http.StatusBadRequest, "INVALID_ARGUMENT",
				fmt.Sprintf("quantity must be between 1 and %d", MaxQuantity))
		}
		merged[l.SKU] += l.Quantity
		if merged[l.SKU] > MaxQuantity {
			return nil, httpserver.NewError(http.StatusBadRequest, "INVALID_ARGUMENT",
				fmt.Sprintf("total quantity of sku %s exceeds %d", l.SKU, MaxQuantity))
		}
	}
	if len(merged) > MaxLines {
		return nil, httpserver.NewError(http.StatusBadRequest, "INVALID_ARGUMENT", fmt.Sprintf("at most %d distinct skus", MaxLines))
	}
	out := make([]LineInput, 0, len(merged))
	for sku, q := range merged {
		out = append(out, LineInput{SKU: sku, Quantity: q})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SKU < out[j].SKU })
	return out, nil
}

// Create 创建订单：同一事务内插入订单、明细、预占记录并扣减可用库存（状态机 §2"创建"）。
//
// 幂等：(tenant_id, idempotency_key) 唯一。先插入订单行"占住"幂等键，并发的相同请求会在唯一索引上
// 等待，第一个提交后其余得到唯一键冲突，转为读取已有订单返回（replayed = true）。
// 任一 SKU 不可售或库存不足，整单回滚，不产生订单，幂等键也不被占用（客户端可用同一个键重试）。
func (s *Service) Create(ctx context.Context, db *gorm.DB, in CreateInput) (View, bool, error) {
	tid, err := tenant.MustID(ctx)
	if err != nil {
		return View{}, false, err
	}
	lines, err := normalize(in.Lines)
	if err != nil {
		return View{}, false, err
	}
	hash := idempotency.Fingerprint(lines)

	if v, ok, err := s.replay(ctx, db, in, hash); ok || err != nil {
		return v, ok, err
	}

	var amountFault bool
	if f := s.drillFault; f.Percent > 0 && randv2.IntN(100) < f.Percent {
		switch f.Mode {
		case "5xx":
			return View{}, false, httpserver.NewError(http.StatusServiceUnavailable, "DRILL_UNAVAILABLE", "simulated order failure")
		case "amount":
			amountFault = true
		case "latency":
			timer := time.NewTimer(f.Delay)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return View{}, false, ctx.Err()
			case <-timer.C:
			}
		}
	}

	var view View
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		skus := make([]string, len(lines))
		for i, l := range lines {
			skus[i] = l.SKU
		}
		products, err := s.inv.ProductsBySKU(ctx, tx, skus)
		if err != nil {
			return err
		}
		var total int64
		currency := ""
		for _, l := range lines {
			p, ok := products[l.SKU]
			if !ok {
				return httpserver.NewError(http.StatusUnprocessableEntity, "PRODUCT_UNAVAILABLE", "sku not found or not on sale: "+l.SKU)
			}
			if currency == "" {
				currency = p.Currency
			} else if currency != p.Currency {
				return httpserver.NewError(http.StatusUnprocessableEntity, "MIXED_CURRENCY", "all items must use the same currency")
			}
			total += p.PriceAmount * int64(l.Quantity)
		}

		now := s.now()
		o := Order{
			TenantID: uint64(tid), OrderNo: newNo("O", now), IdempotencyKey: in.IdempotencyKey, RequestHash: hash,
			UserID: in.UserID, Status: StatusPendingPayment, TotalAmount: total, Currency: currency,
			ExpiresAt: now.Add(s.payTimeout), CreatedAt: now, UpdatedAt: now,
		}
		if amountFault {
			o.TotalAmount++
		}
		if err := tx.Create(&o).Error; err != nil {
			return err
		}
		items := make([]Item, len(lines))
		var itemsTotal int64
		for i, l := range lines {
			p := products[l.SKU]
			items[i] = Item{TenantID: uint64(tid), OrderID: o.ID, ProductID: p.ID, SKU: p.SKU,
				UnitPrice: p.PriceAmount, Quantity: l.Quantity, LineAmount: p.PriceAmount * int64(l.Quantity)}
			itemsTotal += items[i].LineAmount
		}
		if o.TotalAmount != itemsTotal {
			return httpserver.NewError(http.StatusInternalServerError, "ORDER_AMOUNT_MISMATCH", "order total differs from item total")
		}
		if err := tx.Create(&items).Error; err != nil {
			return err
		}
		reserve := make([]inventory.ReserveLine, len(items))
		for i, it := range items {
			reserve[i] = inventory.ReserveLine{OrderItemID: it.ID, ProductID: it.ProductID, SKU: it.SKU, Quantity: it.Quantity}
		}
		if err := s.inv.Reserve(ctx, tx, o.ID, reserve); err != nil {
			return err
		}
		if err := s.writeLog(ctx, tx, o.ID, "", StatusPendingPayment, EventCreate, in.Meta); err != nil {
			return err
		}
		view = newView(o, items)
		return nil
	})
	var stock *inventory.InsufficientStockError
	switch {
	case err == nil:
		logger.FromContext(ctx).Info("order created", "order_no", view.OrderNo, "total_amount", view.TotalAmount)
		return view, false, nil
	case errors.As(err, &stock):
		return View{}, false, stock.HTTPError()
	case database.IsDuplicateKey(err):
		// 并发的相同幂等键：对方已提交，返回对方的订单。
		if v, ok, rerr := s.replay(ctx, db, in, hash); ok || rerr != nil {
			return v, ok, rerr
		}
		return View{}, false, err
	default:
		return View{}, false, err
	}
}

// replay 按幂等键查找已有订单。找到且指纹一致 → 返回该订单；指纹不同 → 422。
func (s *Service) replay(ctx context.Context, db *gorm.DB, in CreateInput, hash string) (View, bool, error) {
	var o Order
	err := db.WithContext(ctx).Scopes(tenant.Scope(ctx)).Where("idempotency_key = ?", in.IdempotencyKey).Take(&o).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return View{}, false, nil
	}
	if err != nil {
		return View{}, false, err
	}
	if o.RequestHash != hash || o.UserID != in.UserID {
		return View{}, false, idempotency.ErrKeyReused
	}
	v, err := s.view(ctx, db, o)
	return v, err == nil, err
}

// Get 查询当前用户的订单。别人的订单与不存在一样返回 404（ADR 0001：不暴露资源是否存在）。
func (s *Service) Get(ctx context.Context, db *gorm.DB, userID uint64, orderNo string) (View, error) {
	var o Order
	err := db.WithContext(ctx).Scopes(tenant.Scope(ctx)).Where("order_no = ? AND user_id = ?", orderNo, userID).Take(&o).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return View{}, httpserver.ErrNotFound
	}
	if err != nil {
		return View{}, err
	}
	return s.view(ctx, db, o)
}

func (s *Service) view(ctx context.Context, db *gorm.DB, o Order) (View, error) {
	var items []Item
	if err := db.WithContext(ctx).Scopes(tenant.Scope(ctx)).Where("order_id = ?", o.ID).Order("id").Find(&items).Error; err != nil {
		return View{}, err
	}
	return newView(o, items), nil
}

// Cancel 用户取消待支付订单：PENDING_PAYMENT → CANCELLED，同事务释放库存、关闭待支付的支付单。
// 已取消的订单重复取消返回成功（幂等）；其他状态返回 409（例如支付已先成功）。
func (s *Service) Cancel(ctx context.Context, db *gorm.DB, userID uint64, orderNo string, meta Meta) (View, error) {
	var view View
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		o, err := s.LockByNo(ctx, tx, userID, orderNo)
		if err != nil {
			return err
		}
		switch o.Status {
		case StatusCancelled:
			view, err = s.view(ctx, tx, o)
			return err
		case StatusPendingPayment:
		default:
			return ErrStateConflict
		}
		if err := s.closePending(ctx, tx, &o, StatusCancelled, EventCancel, meta); err != nil {
			return err
		}
		view, err = s.view(ctx, tx, o)
		return err
	})
	if err == nil {
		logger.FromContext(ctx).Info("order cancelled", "order_no", orderNo)
	}
	return view, err
}

// closePending 由取消和超时共用。调用方已锁定订单并确认其仍在等待支付。
func (s *Service) closePending(ctx context.Context, tx *gorm.DB, o *Order, to, event string, meta Meta) error {
	if s.closer == nil {
		return errors.New("order: payment closer is required")
	}
	if err := s.transition(ctx, tx, o, to, nil); err != nil {
		return err
	}
	if err := s.closer.CloseOpenPayments(ctx, tx, o.ID); err != nil {
		return err
	}
	if err := s.inv.Release(ctx, tx, o.ID); err != nil {
		return err
	}
	return s.writeLog(ctx, tx, o.ID, StatusPendingPayment, to, event, meta)
}

// LockForPayment 在调用方事务中锁定当前用户的订单（SELECT ... FOR UPDATE），并检查可以发起支付：
// 状态为 PENDING_PAYMENT 且未过支付截止时间。供 payment 模块发起支付时使用。
func (s *Service) LockForPayment(ctx context.Context, tx *gorm.DB, userID uint64, orderNo string) (Order, error) {
	o, err := s.LockByNo(ctx, tx, userID, orderNo)
	if err != nil {
		return Order{}, err
	}
	if o.Status != StatusPendingPayment {
		return Order{}, ErrStateConflict
	}
	if !s.now().Before(o.ExpiresAt) {
		return Order{}, ErrExpired
	}
	return o, nil
}

// LockByID 在调用方事务中按主键锁定订单。供支付回调使用（回调先锁订单再锁支付单，
// 与取消的加锁顺序一致，避免死锁）。
func (s *Service) LockByID(ctx context.Context, tx *gorm.DB, orderID uint64) (Order, error) {
	var o Order
	err := tx.WithContext(ctx).Scopes(tenant.Scope(ctx)).Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("id = ?", orderID).Take(&o).Error
	return o, err
}

// MarkPaid 在调用方事务中把订单 PENDING_PAYMENT → PAID，并确认库存预占。
// 返回 false 表示订单已不是 PENDING_PAYMENT（已取消 / 已关闭 / 已被其他支付单支付），调用方按迟到支付处理。
func (s *Service) MarkPaid(ctx context.Context, tx *gorm.DB, o *Order, meta Meta) (bool, error) {
	if o.Status != StatusPendingPayment {
		return false, nil
	}
	now := s.now()
	if err := s.transition(ctx, tx, o, StatusPaid, map[string]any{"paid_at": now}); err != nil {
		if errors.Is(err, ErrStateConflict) {
			return false, nil
		}
		return false, err
	}
	o.PaidAt = &now
	if err := s.inv.Confirm(ctx, tx, o.ID); err != nil {
		return false, err
	}
	if err := s.writeLog(ctx, tx, o.ID, StatusPendingPayment, StatusPaid, EventPaySucceeded, meta); err != nil {
		return false, err
	}
	return true, nil
}

// LockByNo 按当前用户和订单号锁定订单，供发起支付、退款和取消使用。
func (s *Service) LockByNo(ctx context.Context, tx *gorm.DB, userID uint64, orderNo string) (Order, error) {
	var o Order
	err := tx.WithContext(ctx).Scopes(tenant.Scope(ctx)).Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("order_no = ? AND user_id = ?", orderNo, userID).Take(&o).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return Order{}, httpserver.ErrNotFound
	}
	return o, err
}

// transition 以 (status, version) 为条件更新订单状态（状态机 §1.2），影响 0 行返回 ErrStateConflict。
func (s *Service) transition(ctx context.Context, tx *gorm.DB, o *Order, to string, extra map[string]any) error {
	upd := map[string]any{"status": to, "version": gorm.Expr("version + 1")}
	for k, v := range extra {
		upd[k] = v
	}
	res := tx.WithContext(ctx).Model(&Order{}).Scopes(tenant.Scope(ctx)).
		Where("id = ? AND status = ? AND version = ?", o.ID, o.Status, o.Version).Updates(upd)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrStateConflict
	}
	o.Status = to
	o.Version++
	return nil
}

func (s *Service) writeLog(ctx context.Context, tx *gorm.DB, orderID uint64, from, to, event string, meta Meta) error {
	tid, err := tenant.MustID(ctx)
	if err != nil {
		return err
	}
	l := StatusLog{TenantID: uint64(tid), OrderID: orderID, ToStatus: to, Event: event, Operator: meta.Operator}
	if from != "" {
		l.FromStatus = &from
	}
	if meta.RequestID != "" {
		l.RequestID = &meta.RequestID
	}
	return tx.WithContext(ctx).Create(&l).Error
}

// newNo 生成业务编号：前缀 + UTC 秒级时间 + 10 位随机数，共 25 个字符。
// 碰撞由唯一键兜底（概率约 1e-10 / 秒），不做重试。
func newNo(prefix string, now time.Time) string {
	n, err := rand.Int(rand.Reader, big.NewInt(1e10))
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf("%s%s%010d", prefix, now.UTC().Format("20060102150405"), n.Int64())
}

// NewNo 供其他模块生成业务编号（payment_no、refund_no）。
func NewNo(prefix string) string { return newNo(prefix, time.Now()) }
