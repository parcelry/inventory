// Package api is the HTTP layer: the public /v1 API and the /internal API
// used by other Parcelry services.
package api

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/parcelry/inventory/internal/auth"
	"github.com/parcelry/inventory/internal/store"
)

// Store is what the handlers need from the persistence layer.
type Store interface {
	Ping(ctx context.Context) error

	ListWarehouses(ctx context.Context) ([]store.Warehouse, error)
	ListSKUs(ctx context.Context, customerID string, page store.Page) ([]store.SKU, int, error)
	GetSKU(ctx context.Context, customerID, sku string) (store.SKU, error)
	SetReorderPoint(ctx context.Context, customerID, sku string, reorderPoint int) (store.SKU, error)
	SKUsByCode(ctx context.Context, customerID string, skus []string) ([]store.SKU, error)

	ListStock(ctx context.Context, f store.StockFilter) ([]store.StockLevel, int, error)
	Availability(ctx context.Context, customerID string, skus []string) ([]store.Availability, error)
	CreateReceipt(ctx context.Context, in store.ReceiptInput) (store.Receipt, error)
	Adjust(ctx context.Context, in store.AdjustInput) (store.Adjustment, error)
	ListMovements(ctx context.Context, f store.MovementFilter) ([]store.Movement, int, error)

	ListReservations(ctx context.Context, f store.ReservationFilter) ([]store.Reservation, int, error)
	Reserve(ctx context.Context, in store.ReserveInput) (store.Reservation, bool, error)
	Release(ctx context.Context, id string) error
}

type Server struct {
	store Store
	auth  *auth.Verifier
}

func NewServer(s Store, v *auth.Verifier) *Server {
	return &Server{store: s, auth: v}
}

func (s *Server) Handler() http.Handler {
	r := chi.NewRouter()
	r.Use(requestID, accessLog, recoverer)

	r.NotFound(func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "not_found", "no such route")
	})
	r.MethodNotAllowed(func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
	})

	r.Get("/healthz", s.healthz)
	r.Get("/readyz", s.readyz)

	r.Route("/v1", func(r chi.Router) {
		r.Use(s.auth.RequireUser)

		r.Get("/warehouses", s.listWarehouses)
		r.Get("/skus", s.listSKUs)
		r.Get("/skus/{sku}", s.getSKU)
		r.Patch("/skus/{sku}", s.patchSKU)
		r.Get("/stock", s.listStock)
		r.Get("/stock-levels", s.listStockLevels)
		r.Get("/movements", s.listMovements)
		r.Get("/reservations", s.listReservations)

		r.Group(func(r chi.Router) {
			r.Use(auth.RequireStaff)
			r.Post("/receipts", s.createReceipt)
			r.Post("/adjustments", s.createAdjustment)
		})
	})

	r.Route("/internal", func(r chi.Router) {
		r.Use(s.auth.RequireService)

		r.Post("/reservations", s.createReservation)
		r.Delete("/reservations/{id}", s.releaseReservation)
		r.Get("/availability", s.availability)
		r.Get("/skus", s.internalSKUs)
	})

	return r
}

func (s *Server) healthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) readyz(w http.ResponseWriter, r *http.Request) {
	if err := s.store.Ping(r.Context()); err != nil {
		writeError(w, http.StatusServiceUnavailable, "not_ready", "database unreachable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}
