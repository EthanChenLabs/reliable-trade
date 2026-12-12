package payment

import "time"

// 支付单状态（docs/architecture/state-machines.md 第 3 节）。
const (
	StatusPending   = "PENDING"
	StatusSucceeded = "SUCCEEDED"
	StatusFailed    = "FAILED"
	StatusClosed    = "CLOSED"
	StatusRefunded  = "REFUNDED"
)

// 退款单状态与原因。
const (
	RefundPending       = "PENDING"
	RefundProcessing    = "PROCESSING"
	RefundSucceeded     = "SUCCEEDED"
	RefundFailed        = "FAILED"
	RefundReasonLatePay = "LATE_PAYMENT"
	RefundReasonUser    = "USER_REQUEST"
)

// 回调处理结果，写入 payment_callbacks.result。
const (
	CallbackApplied   = "APPLIED"
	CallbackDuplicate = "DUPLICATE"
	CallbackRejected  = "REJECTED"
)

// 回调类型。
const (
	KindPayment = "PAYMENT"
	KindRefund  = "REFUND"
)

// Payment 对应 payments 表。
type Payment struct {
	ID           uint64 `gorm:"primaryKey"`
	TenantID     uint64
	PaymentNo    string
	OrderID      uint64
	Channel      string
	ChannelTxnID *string
	Amount       int64
	Currency     string
	Status       string
	Version      uint32
	SucceededAt  *time.Time
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

func (Payment) TableName() string { return "payments" }

// Refund 对应 refunds 表。
type Refund struct {
	ID             uint64 `gorm:"primaryKey"`
	TenantID       uint64
	RefundNo       string
	IdempotencyKey string
	PaymentID      uint64
	OrderID        uint64
	Amount         int64
	Reason         string
	Status         string
	Attempts       int
	NextAttemptAt  time.Time `gorm:"default:CURRENT_TIMESTAMP(3)"`
	Version        uint32
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

func (Refund) TableName() string { return "refunds" }

// Callback 对应 payment_callbacks 表（无租户上下文入口，tenant_id 反查后回填）。
type Callback struct {
	ID           uint64 `gorm:"primaryKey"`
	Channel      string
	ChannelTxnID string
	Kind         string
	RefNo        string
	TenantID     *uint64
	Payload      string
	Result       string
	ReceivedAt   time.Time
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

func (Callback) TableName() string { return "payment_callbacks" }

// View 是返回给客户端的支付单。
type View struct {
	PaymentNo string    `json:"payment_no"`
	OrderNo   string    `json:"order_no"`
	Channel   string    `json:"channel"`
	Amount    int64     `json:"amount"`
	Currency  string    `json:"currency"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
}
