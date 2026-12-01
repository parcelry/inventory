package store

import (
	"errors"
	"fmt"
	"time"

	"github.com/parcelry/inventory/internal/reservation"
)

var (
	ErrNotFound         = errors.New("not found")
	ErrAmbiguousSKU     = errors.New("sku exists for more than one customer")
	ErrUnknownWarehouse = errors.New("unknown warehouse")
	ErrCommitted        = errors.New("reservation already committed")
	ErrNegativeStock    = errors.New("adjustment would make available stock negative")
)

// UnknownSKUError is returned when a receipt or adjustment names a SKU the
// customer does not have.
type UnknownSKUError struct{ SKU string }

func (e *UnknownSKUError) Error() string { return fmt.Sprintf("unknown sku %q", e.SKU) }

// InsufficientStockError is returned when no single warehouse can cover a
// reservation.
type InsufficientStockError struct {
	Details []reservation.Shortfall
}

func (e *InsufficientStockError) Error() string { return "insufficient stock" }

const (
	StatusActive    = "active"
	StatusReleased  = "released"
	StatusCommitted = "committed"
	StatusExpired   = "expired"

	MovementReceipt    = "receipt"
	MovementAdjustment = "adjustment"
	MovementReserve    = "reserve"
	MovementRelease    = "release"
	MovementCommit     = "commit"
	MovementRestock    = "restock"
)

type Warehouse struct {
	ID      string `json:"id"`
	Code    string `json:"code"`
	Name    string `json:"name"`
	City    string `json:"city"`
	Country string `json:"country"`
	Active  bool   `json:"active"`
}

// SKU is a row of the items table. The column is item_code; the API calls it sku.
type SKU struct {
	ID           string    `json:"id"`
	CustomerID   string    `json:"customer_id"`
	SKU          string    `json:"sku"`
	ProductID    *string   `json:"product_id"`
	Name         string    `json:"name"`
	WeightGrams  int       `json:"weight_grams"`
	LengthMM     int       `json:"length_mm"`
	WidthMM      int       `json:"width_mm"`
	HeightMM     int       `json:"height_mm"`
	Active       bool      `json:"active"`
	ReorderPoint int       `json:"reorder_point"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

type StockLevel struct {
	CustomerID    string `json:"customer_id"`
	SKU           string `json:"sku"`
	WarehouseCode string `json:"warehouse_code"`
	OnHand        int    `json:"on_hand"`
	Reserved      int    `json:"reserved"`
	Available     int    `json:"available"`
	ReorderPoint  int    `json:"reorder_point"`
}

type Receipt struct {
	ID            string             `json:"id"`
	CustomerID    string             `json:"customer_id"`
	WarehouseCode string             `json:"warehouse_code"`
	Reference     string             `json:"reference"`
	Lines         []reservation.Line `json:"lines"`
	CreatedBy     string             `json:"created_by"`
	CreatedAt     time.Time          `json:"created_at"`
}

type Adjustment struct {
	MovementID    string `json:"movement_id"`
	CustomerID    string `json:"customer_id"`
	SKU           string `json:"sku"`
	WarehouseCode string `json:"warehouse_code"`
	Delta         int    `json:"delta"`
	Reason        string `json:"reason"`
	OnHand        int    `json:"on_hand"`
	Reserved      int    `json:"reserved"`
	Available     int    `json:"available"`
}

type Movement struct {
	ID            string    `json:"id"`
	CustomerID    string    `json:"customer_id"`
	SKU           string    `json:"sku"`
	WarehouseCode string    `json:"warehouse_code"`
	Type          string    `json:"type"`
	Quantity      int       `json:"quantity"`
	Reference     string    `json:"reference"`
	Reason        string    `json:"reason"`
	CreatedAt     time.Time `json:"created_at"`
}

type Reservation struct {
	ID            string             `json:"id"`
	ReservationID string             `json:"reservation_id"`
	OrderID       string             `json:"order_id"`
	CustomerID    string             `json:"customer_id"`
	WarehouseCode string             `json:"warehouse_code"`
	Status        string             `json:"status"`
	ShipmentID    *string            `json:"shipment_id"`
	ExpiresAt     time.Time          `json:"expires_at"`
	Lines         []reservation.Line `json:"lines"`
	CreatedAt     time.Time          `json:"created_at"`
	UpdatedAt     time.Time          `json:"updated_at"`

	warehouseID string
}

type Availability struct {
	SKU       string `json:"sku"`
	Available int    `json:"available"`
}

type Page struct {
	Limit  int
	Offset int
}

type StockFilter struct {
	CustomerID string // empty = all customers
	SKU        string
	Warehouse  string
	Page
}

type MovementFilter struct {
	CustomerID string
	SKU        string
	Warehouse  string
	Page
}

type ReservationFilter struct {
	CustomerID string
	Status     string
	OrderID    string
	Page
}

type ReceiptInput struct {
	CustomerID    string
	WarehouseCode string
	Reference     string
	CreatedBy     string
	Lines         []reservation.Line
}

type AdjustInput struct {
	CustomerID    string
	WarehouseCode string
	SKU           string
	Delta         int
	Reason        string
}

type ReserveInput struct {
	OrderID            string
	CustomerID         string
	Lines              []reservation.Line
	PreferredWarehouse string
}

type ProductUpsert struct {
	ProductID   string
	CustomerID  string
	SKU         string
	Name        string
	WeightGrams int
	LengthMM    int
	WidthMM     int
	HeightMM    int
	Active      bool
}
