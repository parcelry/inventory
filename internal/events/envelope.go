// Package events implements the Parcelry event envelope and the RabbitMQ
// publisher and consumer.
package events

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

const (
	EnvelopeVersion = 2
	Source          = "inventory"

	TypeProductCreated       = "product.created"
	TypeProductUpdated       = "product.updated"
	TypeOrderCancelled       = "order.cancelled"
	TypeShipmentCreated      = "shipment.created"
	TypeShipmentVoided       = "shipment.voided"
	TypeReservationCommitted = "reservation.committed"
	TypeReservationExpired   = "reservation.expired"
	TypeStockLow             = "stock.low"
)

// Envelope is the v2 event envelope.
type Envelope struct {
	ID            string          `json:"id"`
	Type          string          `json:"type"`
	Version       int             `json:"version"`
	OccurredAt    time.Time       `json:"occurred_at"`
	Source        string          `json:"source"`
	CorrelationID *string         `json:"correlation_id"`
	Data          json.RawMessage `json:"data"`
}

// New builds an envelope for an event emitted by this service.
func New(eventType string, data any, correlationID string) (Envelope, error) {
	raw, err := json.Marshal(data)
	if err != nil {
		return Envelope{}, fmt.Errorf("events: marshal %s data: %w", eventType, err)
	}
	env := Envelope{
		ID:         uuid.NewString(),
		Type:       eventType,
		Version:    EnvelopeVersion,
		OccurredAt: time.Now().UTC().Truncate(time.Second),
		Source:     Source,
		Data:       raw,
	}
	if correlationID != "" {
		env.CorrelationID = &correlationID
	}
	return env, nil
}

// wire is what may arrive on the queue: v2 keys, plus the v1 keys that
// parcelry-common publishers still send alongside (event/timestamp/payload).
type wire struct {
	ID            string          `json:"id"`
	Type          string          `json:"type"`
	Event         string          `json:"event"`
	Version       int             `json:"version"`
	OccurredAt    *time.Time      `json:"occurred_at"`
	Timestamp     *float64        `json:"timestamp"`
	Source        string          `json:"source"`
	CorrelationID *string         `json:"correlation_id"`
	Data          json.RawMessage `json:"data"`
	Payload       json.RawMessage `json:"payload"`
}

// Decode parses a message body. Unknown keys are ignored; the v1 keys are
// used only when the v2 ones are absent.
func Decode(body []byte) (Envelope, error) {
	var w wire
	if err := json.Unmarshal(body, &w); err != nil {
		return Envelope{}, fmt.Errorf("events: decode: %w", err)
	}
	env := Envelope{
		ID:            w.ID,
		Type:          w.Type,
		Version:       w.Version,
		Source:        w.Source,
		CorrelationID: w.CorrelationID,
		Data:          w.Data,
	}
	if env.Type == "" {
		env.Type = w.Event
	}
	if isEmptyJSON(env.Data) {
		env.Data = w.Payload
	}
	switch {
	case w.OccurredAt != nil:
		env.OccurredAt = w.OccurredAt.UTC()
	case w.Timestamp != nil:
		sec := int64(*w.Timestamp)
		env.OccurredAt = time.Unix(sec, int64((*w.Timestamp-float64(sec))*1e9)).UTC()
	}
	if env.Version == 0 {
		env.Version = 1
	}
	if env.ID == "" {
		return Envelope{}, errors.New("events: envelope has no id")
	}
	if _, err := uuid.Parse(env.ID); err != nil {
		return Envelope{}, fmt.Errorf("events: envelope id %q is not a uuid", env.ID)
	}
	if env.Type == "" {
		return Envelope{}, errors.New("events: envelope has no type")
	}
	if isEmptyJSON(env.Data) {
		env.Data = json.RawMessage(`{}`)
	}
	return env, nil
}

func isEmptyJSON(b json.RawMessage) bool {
	return len(b) == 0 || string(b) == "null"
}

// Payloads of the events this service consumes.

type ProductData struct {
	ProductID   string `json:"product_id"`
	CustomerID  string `json:"customer_id"`
	SKU         string `json:"sku"`
	Name        string `json:"name"`
	WeightGrams *int   `json:"weight_grams"`
	LengthMM    *int   `json:"length_mm"`
	WidthMM     *int   `json:"width_mm"`
	HeightMM    *int   `json:"height_mm"`
	Active      *bool  `json:"active"`
}

type ShipmentCreatedData struct {
	ShipmentID    string `json:"shipment_id"`
	OrderID       string `json:"order_id"`
	CustomerID    string `json:"customer_id"`
	ReservationID string `json:"reservation_id"`
	WarehouseCode string `json:"warehouse_code"`
}

type ShipmentVoidedData struct {
	ShipmentID string `json:"shipment_id"`
	OrderID    string `json:"order_id"`
	Reason     string `json:"reason"`
}

type OrderCancelledData struct {
	OrderID       string  `json:"order_id"`
	OrderNumber   string  `json:"order_number"`
	CustomerID    string  `json:"customer_id"`
	ReservationID *string `json:"reservation_id"`
	Reason        string  `json:"reason"`
}

// Payloads of the events this service publishes.

type ReservationCommittedData struct {
	ReservationID string `json:"reservation_id"`
	OrderID       string `json:"order_id"`
	ShipmentID    string `json:"shipment_id"`
	WarehouseCode string `json:"warehouse_code"`
}

type ReservationExpiredData struct {
	ReservationID string `json:"reservation_id"`
	OrderID       string `json:"order_id"`
}

type StockLowData struct {
	CustomerID    string `json:"customer_id"`
	SKU           string `json:"sku"`
	WarehouseCode string `json:"warehouse_code"`
	Available     int    `json:"available"`
	ReorderPoint  int    `json:"reorder_point"`
}
