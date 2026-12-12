package order

import "time"

// 订单状态（docs/architecture/state-machines.md 第 2 节）。
const (
	StatusPendingPayment = "PENDING_PAYMENT"
	StatusPaid           = "PAID"
	StatusCancelled      = "CANCELLED"
	StatusClosed         = "CLOSED"
	StatusRefunding      = "REFUNDING"
	StatusRefunded       = "REFUNDED"
)

// 状态迁移事件，写入 order_status_logs.event。
const (
	EventCreate          = "CREATE"
	EventPaySucceeded    = "PAY_SUCCEEDED"
	EventCancel          = "CANCEL"
	EventTimeout         = "TIMEOUT"
	EventRefundRequested = "REFUND_REQUESTED"
	EventRefundFailed    = "REFUND_FAILED"
	EventRefundSucceeded = "REFUND_SUCCEEDED"
)

// Order 对应 orders 表。
type Order struct {
	ID             uint64 `gorm:"primaryKey"`
	TenantID       uint64
	OrderNo        string
	IdempotencyKey string
	RequestHash    string
	UserID         uint64
	Status         string
	TotalAmount    int64
	Currency       string
	Version        uint32
	ExpiresAt      time.Time
	PaidAt         *time.Time
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

func (Order) TableName() string { return "orders" }

// Item 对应 order_items 表。
type Item struct {
	ID         uint64 `gorm:"primaryKey"`
	TenantID   uint64
	OrderID    uint64
	ProductID  uint64
	SKU        string `gorm:"column:sku"`
	UnitPrice  int64
	Quantity   int
	LineAmount int64
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

func (Item) TableName() string { return "order_items" }

// StatusLog 对应 order_status_logs 表。
type StatusLog struct {
	ID         uint64 `gorm:"primaryKey"`
	TenantID   uint64
	OrderID    uint64
	FromStatus *string
	ToStatus   string
	Event      string
	Operator   string
	RequestID  *string
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

func (StatusLog) TableName() string { return "order_status_logs" }

// View 是返回给客户端的订单。
type View struct {
	OrderNo     string     `json:"order_no"`
	Status      string     `json:"status"`
	TotalAmount int64      `json:"total_amount"`
	Currency    string     `json:"currency"`
	ExpiresAt   time.Time  `json:"expires_at"`
	PaidAt      *time.Time `json:"paid_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	Items       []ItemView `json:"items"`
}

// ItemView 是订单明细。
type ItemView struct {
	SKU        string `json:"sku"`
	UnitPrice  int64  `json:"unit_price"`
	Quantity   int    `json:"quantity"`
	LineAmount int64  `json:"line_amount"`
}

func newView(o Order, items []Item) View {
	v := View{OrderNo: o.OrderNo, Status: o.Status, TotalAmount: o.TotalAmount, Currency: o.Currency,
		ExpiresAt: o.ExpiresAt, PaidAt: o.PaidAt, CreatedAt: o.CreatedAt, Items: make([]ItemView, 0, len(items))}
	for _, it := range items {
		v.Items = append(v.Items, ItemView{SKU: it.SKU, UnitPrice: it.UnitPrice, Quantity: it.Quantity, LineAmount: it.LineAmount})
	}
	return v
}
