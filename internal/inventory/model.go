package inventory

import "time"

// 商品状态。
const (
	ProductOnSale  = "ON_SALE"
	ProductOffSale = "OFF_SALE"
)

// 预占状态（docs/architecture/state-machines.md 第 4 节）。
const (
	ReservationReserved  = "RESERVED"
	ReservationConfirmed = "CONFIRMED"
	ReservationReleased  = "RELEASED"
	ReservationRestocked = "RESTOCKED"
)

// Product 对应 products 表。
type Product struct {
	ID          uint64 `gorm:"primaryKey"`
	TenantID    uint64
	SKU         string `gorm:"column:sku"`
	Name        string
	PriceAmount int64
	Currency    string
	Status      string
	Version     uint32
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

func (Product) TableName() string { return "products" }

// Inventory 对应 inventories 表。
type Inventory struct {
	ID        uint64 `gorm:"primaryKey"`
	TenantID  uint64
	ProductID uint64
	Available int
	Reserved  int
	Version   uint32
	CreatedAt time.Time
	UpdatedAt time.Time
}

func (Inventory) TableName() string { return "inventories" }

// Reservation 对应 inventory_reservations 表。
type Reservation struct {
	ID          uint64 `gorm:"primaryKey"`
	TenantID    uint64
	OrderItemID uint64
	OrderID     uint64
	ProductID   uint64
	Quantity    int
	Status      string
	Version     uint32
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

func (Reservation) TableName() string { return "inventory_reservations" }
