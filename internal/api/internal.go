package api

import (
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/parcelry/inventory/internal/auth"
	"github.com/parcelry/inventory/internal/reservation"
	"github.com/parcelry/inventory/internal/store"
)

type reservationResponse struct {
	ReservationID string             `json:"reservation_id"`
	OrderID       string             `json:"order_id"`
	WarehouseCode string             `json:"warehouse_code"`
	Status        string             `json:"status"`
	ExpiresAt     time.Time          `json:"expires_at"`
	Lines         []reservation.Line `json:"lines"`
}

func (s *Server) createReservation(w http.ResponseWriter, r *http.Request) {
	var body struct {
		OrderID            string             `json:"order_id"`
		CustomerID         string             `json:"customer_id"`
		Lines              []reservation.Line `json:"lines"`
		PreferredWarehouse string             `json:"preferred_warehouse"`
	}
	if err := decodeBody(w, r, &body); err != nil {
		writeInvalid(w, err)
		return
	}
	if err := requireUUID("order_id", body.OrderID); err != nil {
		writeError(w, http.StatusUnprocessableEntity, "validation_error", err.Error())
		return
	}
	if err := requireUUID("customer_id", body.CustomerID); err != nil {
		writeError(w, http.StatusUnprocessableEntity, "validation_error", err.Error())
		return
	}
	if msg := validateLines(body.Lines); msg != "" {
		writeError(w, http.StatusUnprocessableEntity, "validation_error", msg)
		return
	}

	res, created, err := s.store.Reserve(r.Context(), store.ReserveInput{
		OrderID:            body.OrderID,
		CustomerID:         body.CustomerID,
		Lines:              body.Lines,
		PreferredWarehouse: body.PreferredWarehouse,
	})
	var short *store.InsufficientStockError
	if errors.As(err, &short) {
		writeErrorDetails(w, http.StatusConflict, "insufficient_stock",
			"no single warehouse can cover every line", short.Details)
		return
	}
	if err != nil {
		internalError(w, r, err)
		return
	}

	status := http.StatusOK
	if created {
		status = http.StatusCreated
		slog.Info("reservation created",
			"reservation_id", res.ID, "order_id", res.OrderID, "warehouse", res.WarehouseCode,
			"caller", auth.CallerFrom(r.Context()), "request_id", RequestID(r.Context()))
	}
	writeJSON(w, status, reservationResponse{
		ReservationID: res.ID,
		OrderID:       res.OrderID,
		WarehouseCode: res.WarehouseCode,
		Status:        res.Status,
		ExpiresAt:     res.ExpiresAt.UTC(),
		Lines:         res.Lines,
	})
}

func (s *Server) releaseReservation(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if err := requireUUID("reservation id", id); err != nil {
		writeError(w, http.StatusNotFound, "not_found", "reservation not found")
		return
	}
	err := s.store.Release(r.Context(), id)
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "reservation not found")
	case errors.Is(err, store.ErrCommitted):
		writeError(w, http.StatusConflict, "reservation_committed", "reservation is already committed")
	default:
		internalError(w, r, err)
	}
}

// customerAndSKUs parses the ?customer_id=&sku=a,b query shared by the
// internal lookups.
func customerAndSKUs(r *http.Request) (string, []string, error) {
	q := r.URL.Query()
	customerID := q.Get("customer_id")
	if err := requireUUID("customer_id", customerID); err != nil {
		return "", nil, err
	}
	skus := splitCSV(q.Get("sku"))
	if len(skus) == 0 {
		return "", nil, invalid("sku is required")
	}
	if len(skus) > 200 {
		return "", nil, invalid("at most 200 skus per request")
	}
	return customerID, skus, nil
}

func (s *Server) availability(w http.ResponseWriter, r *http.Request) {
	customerID, skus, err := customerAndSKUs(r)
	if err != nil {
		writeInvalid(w, err)
		return
	}
	items, err := s.store.Availability(r.Context(), customerID, skus)
	if err != nil {
		internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

type internalSKU struct {
	SKU         string `json:"sku"`
	Name        string `json:"name"`
	WeightGrams int    `json:"weight_grams"`
	LengthMM    int    `json:"length_mm"`
	WidthMM     int    `json:"width_mm"`
	HeightMM    int    `json:"height_mm"`
}

func (s *Server) internalSKUs(w http.ResponseWriter, r *http.Request) {
	customerID, skus, err := customerAndSKUs(r)
	if err != nil {
		writeInvalid(w, err)
		return
	}
	found, err := s.store.SKUsByCode(r.Context(), customerID, skus)
	if err != nil {
		internalError(w, r, err)
		return
	}
	items := make([]internalSKU, 0, len(found))
	for _, f := range found {
		items = append(items, internalSKU{
			SKU: f.SKU, Name: f.Name, WeightGrams: f.WeightGrams,
			LengthMM: f.LengthMM, WidthMM: f.WidthMM, HeightMM: f.HeightMM,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}
