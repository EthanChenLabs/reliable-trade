package inventory

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/EthanChenLabs/reliable-trade/internal/platform/httpserver"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/tenant"
)

// InsufficientStockError 表示某个 SKU 可售库存不足，整单应回滚。
type InsufficientStockError struct{ SKU string }

func (e *InsufficientStockError) Error() string { return "insufficient stock: " + e.SKU }

// HTTPError 转为对客户端的 409。
func (e *InsufficientStockError) HTTPError() *httpserver.Error {
	return httpserver.NewError(http.StatusConflict, "INSUFFICIENT_STOCK", "insufficient stock for sku "+e.SKU)
}

// ReserveLine 是一条待预占的订单明细。
type ReserveLine struct {
	OrderItemID uint64
	ProductID   uint64
	SKU         string
	Quantity    int
}

// Service 是 inventory 模块对其他模块暴露的接口。所有方法都接收调用方的事务句柄 tx，
// 与订单 / 支付的状态迁移在同一个本地事务中完成（状态机文档 §1.3）。
type Service struct{}

// NewService 创建 Service。
func NewService() *Service { return &Service{} }

// ProductsBySKU 读取当前租户在售的商品，返回 sku → Product。不在售或不存在的 SKU 不出现在结果中。
func (s *Service) ProductsBySKU(ctx context.Context, tx *gorm.DB, skus []string) (map[string]Product, error) {
	var ps []Product
	err := tx.WithContext(ctx).Scopes(tenant.Scope(ctx)).
		Where("sku IN ? AND status = ?", skus, ProductOnSale).Find(&ps).Error
	if err != nil {
		return nil, err
	}
	out := make(map[string]Product, len(ps))
	for _, p := range ps {
		out[p.SKU] = p
	}
	return out, nil
}

// Reserve 为订单明细预扣库存：available -= n, reserved += n（条件 available >= n），并写入预占记录。
// 按 product_id 升序加锁，避免两个订单以相反顺序锁同一批 SKU 时死锁。
// 任一 SKU 不足返回 *InsufficientStockError，调用方须回滚整个事务。
func (s *Service) Reserve(ctx context.Context, tx *gorm.DB, orderID uint64, lines []ReserveLine) error {
	tid, err := tenant.MustID(ctx)
	if err != nil {
		return err
	}
	sorted := append([]ReserveLine(nil), lines...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ProductID < sorted[j].ProductID })

	db := tx.WithContext(ctx)
	for _, l := range sorted {
		res := db.Model(&Inventory{}).Scopes(tenant.Scope(ctx)).
			Where("product_id = ? AND available >= ?", l.ProductID, l.Quantity).
			Updates(map[string]any{
				"available": gorm.Expr("available - ?", l.Quantity),
				"reserved":  gorm.Expr("reserved + ?", l.Quantity),
				"version":   gorm.Expr("version + 1"),
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return &InsufficientStockError{SKU: l.SKU}
		}
	}
	rs := make([]Reservation, 0, len(lines))
	for _, l := range lines {
		rs = append(rs, Reservation{
			TenantID: uint64(tid), OrderItemID: l.OrderItemID, OrderID: orderID,
			ProductID: l.ProductID, Quantity: l.Quantity, Status: ReservationReserved,
		})
	}
	return db.Create(&rs).Error
}

// Confirm 在订单支付成功时把预占 RESERVED → CONFIRMED，并 reserved -= n（实际售出）。
func (s *Service) Confirm(ctx context.Context, tx *gorm.DB, orderID uint64) error {
	return s.transition(ctx, tx, orderID, ReservationReserved, ReservationConfirmed, func(q int) map[string]any {
		return map[string]any{"reserved": gorm.Expr("reserved - ?", q)}
	})
}

// Restock 仅回补曾经确认售出的库存，不改变其他订单的预占。
func (s *Service) Restock(ctx context.Context, tx *gorm.DB, orderID uint64) error {
	return s.transition(ctx, tx, orderID, ReservationConfirmed, ReservationRestocked, func(q int) map[string]any {
		return map[string]any{"available": gorm.Expr("available + ?", q)}
	})
}

// Release 在订单取消 / 超时关闭时把预占 RESERVED → RELEASED，并 reserved -= n, available += n。
func (s *Service) Release(ctx context.Context, tx *gorm.DB, orderID uint64) error {
	return s.transition(ctx, tx, orderID, ReservationReserved, ReservationReleased, func(q int) map[string]any {
		return map[string]any{"reserved": gorm.Expr("reserved - ?", q), "available": gorm.Expr("available + ?", q)}
	})
}

// transition 锁定订单的预占记录，逐条以 status 为条件迁移并调整库存（按 product_id 升序，与 Reserve 一致）。
// 已经不是 from 状态的记录跳过（重复调用幂等）。
//
// 加锁只按主键：先用一致性读取出预占 id，再 SELECT ... WHERE id IN (...) FOR UPDATE。
// 若直接按 (tenant_id, order_id) 二级索引做加锁读，可重复读级别会加 next-key 锁，锁住索引末尾的间隙；
// 并发下单已持有库存行锁、再插入新预占时会被这个间隙锁挡住，而本事务接着要更新同一库存行 → 死锁
// （混合负载集成测试 TestMixedWorkloadReconciles 复现过）。调用方已锁住订单行，同一订单的预占不会被并发修改，
// 加锁读读到的是最新已提交版本，状态仍以加锁后的结果为准。
func (s *Service) transition(ctx context.Context, tx *gorm.DB, orderID uint64, from, to string,
	delta func(q int) map[string]any) error {
	db := tx.WithContext(ctx)
	var ids []uint64
	if err := db.Model(&Reservation{}).Scopes(tenant.Scope(ctx)).
		Where("order_id = ?", orderID).Pluck("id", &ids).Error; err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	var rs []Reservation
	if err := db.Scopes(tenant.Scope(ctx)).Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("id IN ?", ids).Order("product_id").Find(&rs).Error; err != nil {
		return err
	}
	for _, r := range rs {
		if r.Status != from {
			continue
		}
		res := db.Model(&Reservation{}).Scopes(tenant.Scope(ctx)).
			Where("id = ? AND status = ?", r.ID, from).
			Updates(map[string]any{"status": to, "version": gorm.Expr("version + 1")})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			continue
		}
		upd := delta(r.Quantity)
		upd["version"] = gorm.Expr("version + 1")
		res = db.Model(&Inventory{}).Scopes(tenant.Scope(ctx)).Where("product_id = ?", r.ProductID).Updates(upd)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return fmt.Errorf("inventory: product %d has no inventory row", r.ProductID)
		}
	}
	return nil
}

// ErrNotFound 表示当前租户下没有该 SKU。
var ErrNotFound = errors.New("inventory: not found")

// StockView 是对外展示的库存。
type StockView struct {
	SKU       string `json:"sku"`
	Name      string `json:"name"`
	Price     int64  `json:"price_amount"`
	Currency  string `json:"currency"`
	Status    string `json:"status"`
	Available int    `json:"available"`
	Reserved  int    `json:"reserved"`
}

// Stock 查询当前租户某个 SKU 的库存。
func (s *Service) Stock(ctx context.Context, db *gorm.DB, sku string) (StockView, error) {
	var p Product
	err := db.WithContext(ctx).Scopes(tenant.Scope(ctx)).Where("sku = ?", sku).Take(&p).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return StockView{}, ErrNotFound
	}
	if err != nil {
		return StockView{}, err
	}
	var inv Inventory
	err = db.WithContext(ctx).Scopes(tenant.Scope(ctx)).Where("product_id = ?", p.ID).Take(&inv).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return StockView{}, err
	}
	return StockView{SKU: p.SKU, Name: p.Name, Price: p.PriceAmount, Currency: p.Currency, Status: p.Status,
		Available: inv.Available, Reserved: inv.Reserved}, nil
}
