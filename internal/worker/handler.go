// Package worker contains the event handlers run by `inventory worker`.
package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/parcelry/inventory/internal/events"
	"github.com/parcelry/inventory/internal/store"
)

// Store is the part of the store the handlers need.
type Store interface {
	ProcessOnce(ctx context.Context, eventID, eventType string, fn func(tx pgx.Tx) error) (bool, error)
	UpsertProduct(ctx context.Context, tx pgx.Tx, p store.ProductUpsert) error
	CommitTx(ctx context.Context, tx pgx.Tx, id, shipmentID, correlationID string) (bool, error)
	CommitActiveForOrderTx(ctx context.Context, tx pgx.Tx, staleID, orderID, customerID, shipmentID, correlationID string) (string, bool, error)
	ReleaseTx(ctx context.Context, tx pgx.Tx, id, final string) (bool, error)
	ActiveReservationForOrder(ctx context.Context, tx pgx.Tx, orderID string) (string, error)
	RestockVoidedTx(ctx context.Context, tx pgx.Tx, shipmentID, orderID string) (string, bool, error)
}

type Handler struct {
	store Store
}

func NewHandler(s Store) *Handler { return &Handler{store: s} }

// Handle dispatches one event. Every event is recorded in processed_events
// in the same transaction as its effects, so redeliveries are harmless.
func (h *Handler) Handle(ctx context.Context, env events.Envelope) error {
	log := slog.With("event_id", env.ID, "event_type", env.Type)

	var fn func(tx pgx.Tx) error
	switch env.Type {
	case events.TypeProductCreated, events.TypeProductUpdated:
		var d events.ProductData
		if err := decode(env, &d); err != nil {
			return err
		}
		if !isUUID(d.CustomerID) || d.SKU == "" {
			return fmt.Errorf("%s without customer_id/sku: %w", env.Type, events.ErrPermanent)
		}
		fn = func(tx pgx.Tx) error { return h.upsertProduct(ctx, tx, d) }

	case events.TypeShipmentCreated:
		var d events.ShipmentCreatedData
		if err := decode(env, &d); err != nil {
			return err
		}
		if !isUUID(d.ReservationID) && !isUUID(d.OrderID) {
			return fmt.Errorf("%s without reservation_id/order_id: %w", env.Type, events.ErrPermanent)
		}
		fn = func(tx pgx.Tx) error { return h.commit(ctx, tx, log, env, d) }

	case events.TypeShipmentVoided:
		var d events.ShipmentVoidedData
		if err := decode(env, &d); err != nil {
			return err
		}
		if !isUUID(d.ShipmentID) && !isUUID(d.OrderID) {
			return fmt.Errorf("%s without shipment_id/order_id: %w", env.Type, events.ErrPermanent)
		}
		fn = func(tx pgx.Tx) error { return h.restock(ctx, tx, log, d) }

	case events.TypeOrderCancelled:
		var d events.OrderCancelledData
		if err := decode(env, &d); err != nil {
			return err
		}
		fn = func(tx pgx.Tx) error { return h.cancel(ctx, tx, log, d) }

	default:
		log.Debug("ignoring event")
		return nil
	}

	dup, err := h.store.ProcessOnce(ctx, env.ID, env.Type, fn)
	if err != nil {
		return err
	}
	if dup {
		log.Info("event already processed, skipping")
		return nil
	}
	log.Info("event processed", "source", env.Source)
	return nil
}

func decode(env events.Envelope, v any) error {
	if err := json.Unmarshal(env.Data, v); err != nil {
		return fmt.Errorf("%s data: %v: %w", env.Type, err, events.ErrPermanent)
	}
	return nil
}

func isUUID(s string) bool {
	_, err := uuid.Parse(s)
	return err == nil
}

// canonicalUUID returns s in lower-case hyphenated form, or "" if it is not
// a UUID.
func canonicalUUID(s string) string {
	u, err := uuid.Parse(s)
	if err != nil {
		return ""
	}
	return u.String()
}

func (h *Handler) upsertProduct(ctx context.Context, tx pgx.Tx, d events.ProductData) error {
	p := store.ProductUpsert{
		CustomerID: d.CustomerID,
		SKU:        d.SKU,
		Name:       d.Name,
		Active:     true,
	}
	if isUUID(d.ProductID) {
		p.ProductID = d.ProductID
	}
	if d.WeightGrams != nil {
		p.WeightGrams = *d.WeightGrams
	}
	if d.LengthMM != nil {
		p.LengthMM = *d.LengthMM
	}
	if d.WidthMM != nil {
		p.WidthMM = *d.WidthMM
	}
	if d.HeightMM != nil {
		p.HeightMM = *d.HeightMM
	}
	if d.Active != nil {
		p.Active = *d.Active
	}
	return h.store.UpsertProduct(ctx, tx, p)
}

func (h *Handler) commit(ctx context.Context, tx pgx.Tx, log *slog.Logger, env events.Envelope, d events.ShipmentCreatedData) error {
	id := d.ReservationID
	named := isUUID(id)
	if !named {
		var err error
		id, err = h.store.ActiveReservationForOrder(ctx, tx, d.OrderID)
		if errors.Is(err, store.ErrNotFound) {
			log.Error("shipment created for order without active reservation", "order_id", d.OrderID, "shipment_id", d.ShipmentID)
			return nil
		}
		if err != nil {
			return err
		}
	}
	shipmentID := d.ShipmentID
	if !isUUID(shipmentID) {
		shipmentID = ""
	}
	corr := env.ID
	if env.CorrelationID != nil && *env.CorrelationID != "" {
		corr = *env.CorrelationID
	}
	committed, err := h.store.CommitTx(ctx, tx, id, shipmentID, corr)
	if errors.Is(err, store.ErrNotFound) {
		orderID := canonicalUUID(d.OrderID)
		if !named || orderID == "" {
			// Nothing else to try: the id came from the order, or the event
			// names no order to look for another reservation under.
			log.Error("cannot commit reservation", "reservation_id", id, "order_id", d.OrderID, "shipment_id", d.ShipmentID, "err", err)
			return nil
		}
		// The named reservation is unknown, or was released or expired
		// before the label was bought. core-api reserves again in that case,
		// so the shipment belongs to the order's active reservation.
		actual, committed, serr := h.store.CommitActiveForOrderTx(ctx, tx, canonicalUUID(id), orderID, canonicalUUID(d.CustomerID), shipmentID, corr)
		if errors.Is(serr, store.ErrNotFound) {
			// Nothing to commit against. Needs a human.
			log.Error("cannot commit reservation", "reservation_id", id, "order_id", d.OrderID, "shipment_id", d.ShipmentID, "err", err, "order_err", serr)
			return nil
		}
		if serr != nil {
			return serr
		}
		if !committed {
			log.Info("reservation already committed", "reservation_id", actual, "stale_reservation_id", id)
			return nil
		}
		log.Warn("shipment names a stale reservation; committed the order's active reservation instead",
			"stale_reservation_id", id, "reservation_id", actual, "order_id", d.OrderID, "shipment_id", d.ShipmentID)
		return nil
	}
	if err != nil {
		return err
	}
	if !committed {
		log.Info("reservation already committed", "reservation_id", id)
	}
	return nil
}

func (h *Handler) cancel(ctx context.Context, tx pgx.Tx, log *slog.Logger, d events.OrderCancelledData) error {
	var id string
	if d.ReservationID != nil && isUUID(*d.ReservationID) {
		id = *d.ReservationID
	} else if isUUID(d.OrderID) {
		var err error
		id, err = h.store.ActiveReservationForOrder(ctx, tx, d.OrderID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
	} else {
		return nil
	}
	_, err := h.store.ReleaseTx(ctx, tx, id, store.StatusReleased)
	switch {
	case errors.Is(err, store.ErrNotFound):
		log.Warn("cancelled order references unknown reservation", "reservation_id", id)
		return nil
	case errors.Is(err, store.ErrCommitted):
		log.Info("order cancelled after its reservation was committed; stock is returned when the shipment is voided", "reservation_id", id, "order_id", d.OrderID)
		return nil
	}
	return err
}

// restock puts the stock of a voided shipment back on hand. Only a committed
// reservation has stock to return: an active one is released by
// order.cancelled, and anything else was already dealt with.
func (h *Handler) restock(ctx context.Context, tx pgx.Tx, log *slog.Logger, d events.ShipmentVoidedData) error {
	id, ok, err := h.store.RestockVoidedTx(ctx, tx, canonicalUUID(d.ShipmentID), canonicalUUID(d.OrderID))
	if err != nil {
		return err
	}
	if !ok {
		log.Info("shipment voided without a committed reservation; nothing to restock", "shipment_id", d.ShipmentID, "order_id", d.OrderID)
		return nil
	}
	log.Info("shipment voided; committed stock returned", "reservation_id", id, "shipment_id", d.ShipmentID, "order_id", d.OrderID, "reason", d.Reason)
	return nil
}
