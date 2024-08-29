package worker

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/parcelry/inventory/internal/events"
	"github.com/parcelry/inventory/internal/store"
)

type fakeStore struct {
	seen      map[string]bool
	products  []store.ProductUpsert
	commits   []string
	releases  []string
	activeFor map[string]string
	commitErr error
	relErr    error
}

func newFake() *fakeStore {
	return &fakeStore{seen: map[string]bool{}, activeFor: map[string]string{}}
}

func (f *fakeStore) ProcessOnce(_ context.Context, id, _ string, fn func(pgx.Tx) error) (bool, error) {
	if f.seen[id] {
		return true, nil
	}
	if err := fn(nil); err != nil {
		return false, err
	}
	f.seen[id] = true
	return false, nil
}
func (f *fakeStore) UpsertProduct(_ context.Context, _ pgx.Tx, p store.ProductUpsert) error {
	f.products = append(f.products, p)
	return nil
}
func (f *fakeStore) CommitTx(_ context.Context, _ pgx.Tx, id, shipmentID, _ string) (bool, error) {
	if f.commitErr != nil {
		return false, f.commitErr
	}
	f.commits = append(f.commits, id+"/"+shipmentID)
	return true, nil
}
func (f *fakeStore) ReleaseTx(_ context.Context, _ pgx.Tx, id, _ string) (bool, error) {
	if f.relErr != nil {
		return false, f.relErr
	}
	f.releases = append(f.releases, id)
	return true, nil
}
func (f *fakeStore) ActiveReservationForOrder(_ context.Context, _ pgx.Tx, orderID string) (string, error) {
	if id, ok := f.activeFor[orderID]; ok {
		return id, nil
	}
	return "", store.ErrNotFound
}

const (
	evID  = "11111111-1111-4111-8111-111111111111"
	cust  = "22222222-2222-4222-8222-222222222222"
	resID = "33333333-3333-4333-8333-333333333333"
	ordID = "44444444-4444-4444-8444-444444444444"
	shpID = "55555555-5555-4555-8555-555555555555"
)

func env(typ, data string) events.Envelope {
	return events.Envelope{ID: evID, Type: typ, Version: 2, Data: []byte(data)}
}

func TestProductUpsertAndDedupe(t *testing.T) {
	f := newFake()
	h := NewHandler(f)
	e := env(events.TypeProductCreated, `{"product_id":"`+shpID+`","customer_id":"`+cust+`","sku":"TEE-M","name":"Tee","weight_grams":180,"length_mm":null,"active":true,"unit_price_cents":1999}`)
	for i := 0; i < 2; i++ {
		if err := h.Handle(context.Background(), e); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.products) != 1 {
		t.Fatalf("expected one upsert, got %d", len(f.products))
	}
	p := f.products[0]
	if p.SKU != "TEE-M" || p.WeightGrams != 180 || p.LengthMM != 0 || !p.Active || p.ProductID != shpID {
		t.Errorf("unexpected upsert %+v", p)
	}
}

func TestProductWithoutCustomerIsPermanent(t *testing.T) {
	h := NewHandler(newFake())
	err := h.Handle(context.Background(), env(events.TypeProductUpdated, `{"sku":"X"}`))
	if !errors.Is(err, events.ErrPermanent) {
		t.Errorf("got %v", err)
	}
	err = h.Handle(context.Background(), env(events.TypeProductUpdated, `"not an object"`))
	if !errors.Is(err, events.ErrPermanent) {
		t.Errorf("got %v", err)
	}
}

func TestShipmentCreatedCommits(t *testing.T) {
	f := newFake()
	h := NewHandler(f)
	e := env(events.TypeShipmentCreated, `{"shipment_id":"`+shpID+`","order_id":"`+ordID+`","reservation_id":"`+resID+`","warehouse_code":"AMS1"}`)
	if err := h.Handle(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	if len(f.commits) != 1 || f.commits[0] != resID+"/"+shpID {
		t.Errorf("commits = %v", f.commits)
	}
}

func TestShipmentCreatedFallsBackToOrder(t *testing.T) {
	f := newFake()
	f.activeFor[ordID] = resID
	h := NewHandler(f)
	e := env(events.TypeShipmentCreated, `{"shipment_id":"`+shpID+`","order_id":"`+ordID+`"}`)
	if err := h.Handle(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	if len(f.commits) != 1 {
		t.Errorf("commits = %v", f.commits)
	}
}

func TestShipmentCreatedErrors(t *testing.T) {
	f := newFake()
	f.commitErr = store.ErrNotFound
	h := NewHandler(f)
	e := env(events.TypeShipmentCreated, `{"shipment_id":"`+shpID+`","order_id":"`+ordID+`","reservation_id":"`+resID+`"}`)
	if err := h.Handle(context.Background(), e); err != nil {
		t.Errorf("unknown reservation should be acked, got %v", err)
	}

	f = newFake()
	f.commitErr = errors.New("connection reset")
	h = NewHandler(f)
	if err := h.Handle(context.Background(), e); err == nil {
		t.Error("transient error must be returned for retry")
	}
	if f.seen[evID] {
		t.Error("failed event must not be marked processed")
	}
}

func TestOrderCancelled(t *testing.T) {
	f := newFake()
	h := NewHandler(f)
	if err := h.Handle(context.Background(), env(events.TypeOrderCancelled, `{"order_id":"`+ordID+`","reservation_id":"`+resID+`","reason":"x"}`)); err != nil {
		t.Fatal(err)
	}
	if len(f.releases) != 1 || f.releases[0] != resID {
		t.Errorf("releases = %v", f.releases)
	}

	// null reservation_id and nothing active: nothing to do
	f = newFake()
	h = NewHandler(f)
	if err := h.Handle(context.Background(), env(events.TypeOrderCancelled, `{"order_id":"`+ordID+`","reservation_id":null}`)); err != nil {
		t.Fatal(err)
	}
	if len(f.releases) != 0 {
		t.Errorf("releases = %v", f.releases)
	}

	// already committed: acked, not retried
	f = newFake()
	f.relErr = store.ErrCommitted
	h = NewHandler(f)
	if err := h.Handle(context.Background(), env(events.TypeOrderCancelled, `{"order_id":"`+ordID+`","reservation_id":"`+resID+`"}`)); err != nil {
		t.Errorf("got %v", err)
	}
}

func TestUnknownEventIgnored(t *testing.T) {
	f := newFake()
	h := NewHandler(f)
	if err := h.Handle(context.Background(), env("order.confirmed", `{}`)); err != nil {
		t.Fatal(err)
	}
	if len(f.seen) != 0 {
		t.Error("unbound event types should not be recorded")
	}
}
