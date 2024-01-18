package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/parcelry/inventory/internal/auth"
	"github.com/parcelry/inventory/internal/reservation"
	"github.com/parcelry/inventory/internal/store"
)

// tenant returns the customer a /v1 request is scoped to. Merchants are
// always pinned to their own customer; staff see everything unless they pass
// ?customer_id=. The empty string means "all customers".
func tenant(r *http.Request) (string, error) {
	p, _ := auth.PrincipalFrom(r.Context())
	if !p.IsStaff() {
		return p.CustomerID, nil
	}
	id := r.URL.Query().Get("customer_id")
	if id == "" {
		return "", nil
	}
	if err := requireUUID("customer_id", id); err != nil {
		return "", err
	}
	return id, nil
}

func (s *Server) listWarehouses(w http.ResponseWriter, r *http.Request) {
	items, err := s.store.ListWarehouses(r.Context())
	if err != nil {
		internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, newList(items, len(items)))
}

func (s *Server) listSKUs(w http.ResponseWriter, r *http.Request) {
	customerID, err := tenant(r)
	if err != nil {
		writeInvalid(w, err)
		return
	}
	page, err := parsePage(r)
	if err != nil {
		writeInvalid(w, err)
		return
	}
	items, total, err := s.store.ListSKUs(r.Context(), customerID, page)
	if err != nil {
		internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, newList(items, total))
}

func (s *Server) writeSKUError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "sku not found")
	case errors.Is(err, store.ErrAmbiguousSKU):
		writeError(w, http.StatusConflict, "ambiguous_sku", "sku exists for several customers; pass customer_id")
	default:
		internalError(w, r, err)
	}
}

func (s *Server) getSKU(w http.ResponseWriter, r *http.Request) {
	customerID, err := tenant(r)
	if err != nil {
		writeInvalid(w, err)
		return
	}
	sku, err := s.store.GetSKU(r.Context(), customerID, chi.URLParam(r, "sku"))
	if err != nil {
		s.writeSKUError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, sku)
}

func (s *Server) patchSKU(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFrom(r.Context())
	if p.Role == auth.RoleMerchantUser {
		writeError(w, http.StatusForbidden, "forbidden", "not allowed to change reorder points")
		return
	}
	customerID, err := tenant(r)
	if err != nil {
		writeInvalid(w, err)
		return
	}
	var body struct {
		ReorderPoint *int `json:"reorder_point"`
	}
	if err := decodeBody(w, r, &body); err != nil {
		writeInvalid(w, err)
		return
	}
	if body.ReorderPoint == nil || *body.ReorderPoint < 0 {
		writeError(w, http.StatusUnprocessableEntity, "validation_error", "reorder_point must be a non-negative integer")
		return
	}
	sku, err := s.store.SetReorderPoint(r.Context(), customerID, chi.URLParam(r, "sku"), *body.ReorderPoint)
	if err != nil {
		s.writeSKUError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, sku)
}

func (s *Server) listStock(w http.ResponseWriter, r *http.Request) {
	customerID, err := tenant(r)
	if err != nil {
		writeInvalid(w, err)
		return
	}
	page, err := parsePage(r)
	if err != nil {
		writeInvalid(w, err)
		return
	}
	q := r.URL.Query()
	items, total, err := s.store.ListStock(r.Context(), store.StockFilter{
		CustomerID: customerID,
		SKU:        q.Get("sku"),
		Warehouse:  q.Get("warehouse"),
		Page:       page,
	})
	if err != nil {
		internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, newList(items, total))
}

// listStockLevels is the pre-2.0 name of GET /v1/stock.
func (s *Server) listStockLevels(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Deprecation", "true")
	w.Header().Set("Link", `</v1/stock>; rel="successor-version"`)
	s.listStock(w, r)
}

func (s *Server) listMovements(w http.ResponseWriter, r *http.Request) {
	customerID, err := tenant(r)
	if err != nil {
		writeInvalid(w, err)
		return
	}
	page, err := parsePage(r)
	if err != nil {
		writeInvalid(w, err)
		return
	}
	q := r.URL.Query()
	items, total, err := s.store.ListMovements(r.Context(), store.MovementFilter{
		CustomerID: customerID,
		SKU:        q.Get("sku"),
		Warehouse:  q.Get("warehouse"),
		Page:       page,
	})
	if err != nil {
		internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, newList(items, total))
}

func (s *Server) listReservations(w http.ResponseWriter, r *http.Request) {
	customerID, err := tenant(r)
	if err != nil {
		writeInvalid(w, err)
		return
	}
	page, err := parsePage(r)
	if err != nil {
		writeInvalid(w, err)
		return
	}
	q := r.URL.Query()
	f := store.ReservationFilter{CustomerID: customerID, Status: q.Get("status"), OrderID: q.Get("order_id"), Page: page}
	switch f.Status {
	case "", store.StatusActive, store.StatusReleased, store.StatusCommitted, store.StatusExpired:
	default:
		writeInvalid(w, invalid("status must be one of active, released, committed, expired"))
		return
	}
	if f.OrderID != "" {
		if err := requireUUID("order_id", f.OrderID); err != nil {
			writeInvalid(w, err)
			return
		}
	}
	items, total, err := s.store.ListReservations(r.Context(), f)
	if err != nil {
		internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, newList(items, total))
}

// validateLines checks request lines and returns a 422 message if they are
// unusable.
func validateLines(lines []reservation.Line) string {
	if len(lines) == 0 {
		return "lines must not be empty"
	}
	for _, l := range lines {
		if strings.TrimSpace(l.SKU) == "" {
			return "every line needs a sku"
		}
		if l.Quantity <= 0 {
			return "line quantity must be positive"
		}
	}
	return ""
}

func (s *Server) createReceipt(w http.ResponseWriter, r *http.Request) {
	var body struct {
		CustomerID    string             `json:"customer_id"`
		WarehouseCode string             `json:"warehouse_code"`
		Reference     string             `json:"reference"`
		Lines         []reservation.Line `json:"lines"`
	}
	if err := decodeBody(w, r, &body); err != nil {
		writeInvalid(w, err)
		return
	}
	if err := requireUUID("customer_id", body.CustomerID); err != nil {
		writeError(w, http.StatusUnprocessableEntity, "validation_error", err.Error())
		return
	}
	if body.WarehouseCode == "" {
		writeError(w, http.StatusUnprocessableEntity, "validation_error", "warehouse_code is required")
		return
	}
	if msg := validateLines(body.Lines); msg != "" {
		writeError(w, http.StatusUnprocessableEntity, "validation_error", msg)
		return
	}
	p, _ := auth.PrincipalFrom(r.Context())
	rec, err := s.store.CreateReceipt(r.Context(), store.ReceiptInput{
		CustomerID:    body.CustomerID,
		WarehouseCode: body.WarehouseCode,
		Reference:     body.Reference,
		CreatedBy:     p.Email,
		Lines:         body.Lines,
	})
	if err != nil {
		s.writeStockError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, rec)
}

func (s *Server) createAdjustment(w http.ResponseWriter, r *http.Request) {
	var body struct {
		CustomerID    string `json:"customer_id"`
		WarehouseCode string `json:"warehouse_code"`
		SKU           string `json:"sku"`
		Delta         int    `json:"delta"`
		Reason        string `json:"reason"`
	}
	if err := decodeBody(w, r, &body); err != nil {
		writeInvalid(w, err)
		return
	}
	if err := requireUUID("customer_id", body.CustomerID); err != nil {
		writeError(w, http.StatusUnprocessableEntity, "validation_error", err.Error())
		return
	}
	switch {
	case body.WarehouseCode == "":
		writeError(w, http.StatusUnprocessableEntity, "validation_error", "warehouse_code is required")
		return
	case body.SKU == "":
		writeError(w, http.StatusUnprocessableEntity, "validation_error", "sku is required")
		return
	case body.Delta == 0:
		writeError(w, http.StatusUnprocessableEntity, "validation_error", "delta must not be zero")
		return
	case strings.TrimSpace(body.Reason) == "":
		writeError(w, http.StatusUnprocessableEntity, "validation_error", "reason is required")
		return
	}
	adj, err := s.store.Adjust(r.Context(), store.AdjustInput{
		CustomerID:    body.CustomerID,
		WarehouseCode: body.WarehouseCode,
		SKU:           body.SKU,
		Delta:         body.Delta,
		Reason:        body.Reason,
	})
	if err != nil {
		s.writeStockError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, adj)
}

func (s *Server) writeStockError(w http.ResponseWriter, r *http.Request, err error) {
	var unknown *store.UnknownSKUError
	switch {
	case errors.As(err, &unknown):
		writeErrorDetails(w, http.StatusUnprocessableEntity, "unknown_sku", unknown.Error(), map[string]string{"sku": unknown.SKU})
	case errors.Is(err, store.ErrUnknownWarehouse):
		writeError(w, http.StatusUnprocessableEntity, "unknown_warehouse", "unknown warehouse_code")
	case errors.Is(err, store.ErrNegativeStock):
		writeError(w, http.StatusConflict, "insufficient_stock", "adjustment would make available stock negative")
	default:
		internalError(w, r, err)
	}
}
