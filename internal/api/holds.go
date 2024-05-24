package api

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/parcelry/inventory/internal/reservation"
	"github.com/parcelry/inventory/internal/store"
)

func (s *Server) createHolds(w http.ResponseWriter, r *http.Request) {
	var body struct {
		OrderID    string             `json:"order_id"`
		CustomerID string             `json:"customer_id"`
		Lines      []reservation.Line `json:"lines"`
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
	holds, err := s.store.HoldStock(r.Context(), store.HoldInput{
		OrderID:    body.OrderID,
		CustomerID: body.CustomerID,
		Lines:      body.Lines,
		Split:      s.splitWarehouses,
	})
	var short *store.InsufficientStockError
	if errors.As(err, &short) {
		writeErrorDetails(w, http.StatusConflict, "insufficient_stock", "not enough stock", short.Details)
		return
	}
	if err != nil {
		s.writeStockError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"order_id": body.OrderID, "holds": holds})
}

func (s *Server) releaseHolds(w http.ResponseWriter, r *http.Request) {
	orderID := chi.URLParam(r, "order_id")
	if err := requireUUID("order_id", orderID); err != nil {
		writeInvalid(w, err)
		return
	}
	if err := s.store.ReleaseHolds(r.Context(), orderID); err != nil {
		internalError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
