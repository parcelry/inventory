package worker

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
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
	restocks  []string
	commitErr error
	relErr    error
	// commitErrFor fails CommitTx for one reservation id only.
	commitErrFor map[string]error
	// siblings records the CommitActiveForOrderTx calls; siblingFor maps an
	// order to its active reservation and siblingDone to one that is already
	// committed for the shipment.
	siblings    []string
	siblingFor  map[string]string
	siblingDone map[string]string
	siblingErr  error
	// restockFor maps a committed shipment to its reservation.
	restockFor map[string]string
	restockErr error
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
	if err := f.commitErrFor[id]; err != nil {
		return false, err
	}
	f.commits = append(f.commits, id+"/"+shipmentID)
	return true, nil
}
func (f *fakeStore) CommitActiveForOrderTx(_ context.Context, _ pgx.Tx, staleID, orderID, customerID, shipmentID, _ string) (string, bool, error) {
	f.siblings = append(f.siblings, staleID+"/"+orderID+"/"+customerID+"/"+shipmentID)
	if f.siblingErr != nil {
		return "", false, f.siblingErr
	}
	if id, ok := f.siblingDone[orderID]; ok {
		return id, false, nil
	}
	id, ok := f.siblingFor[orderID]
	if !ok {
		return "", false, store.ErrNotFound
	}
	// like the store: the reservation is committed and no longer active
	delete(f.siblingFor, orderID)
	f.commits = append(f.commits, id+"/"+shipmentID)
	return id, true, nil
}
func (f *fakeStore) ReleaseTx(_ context.Context, _ pgx.Tx, id, _ string) (bool, error) {
	if f.relErr != nil {
		return false, f.relErr
	}
	f.releases = append(f.releases, id)
	return true, nil
}
func (f *fakeStore) RestockVoidedTx(_ context.Context, _ pgx.Tx, shipmentID, orderID string) (string, bool, error) {
	if f.restockErr != nil {
		return "", false, f.restockErr
	}
	id, ok := f.restockFor[shipmentID]
	if !ok {
		return "", false, nil
	}
	// like the store: a restocked reservation is no longer committed
	delete(f.restockFor, shipmentID)
	f.restocks = append(f.restocks, id+"/"+shipmentID+"/"+orderID)
	return id, true, nil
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
	// res2 is the reservation core-api made after resID expired.
	res2 = "77777777-7777-4777-8777-777777777777"
)

const staleShipment = `{"shipment_id":"` + shpID + `","order_id":"` + ordID + `","customer_id":"` + cust + `","reservation_id":"` + resID + `","warehouse_code":"AMS1"}`

// captureLogs sends the default logger to a buffer for the rest of the test.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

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

func TestShipmentCreatedStaleReservationCommitsActiveOne(t *testing.T) {
	logs := captureLogs(t)
	f := newFake()
	f.commitErrFor = map[string]error{resID: store.ErrNotFound} // unknown, released or expired
	f.siblingFor = map[string]string{ordID: res2}
	h := NewHandler(f)

	// first delivery and a redelivery of it
	for i := 0; i < 2; i++ {
		if err := h.Handle(context.Background(), env(events.TypeShipmentCreated, staleShipment)); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.commits) != 1 || f.commits[0] != res2+"/"+shpID {
		t.Errorf("commits = %v", f.commits)
	}
	if len(f.siblings) != 1 || f.siblings[0] != resID+"/"+ordID+"/"+cust+"/"+shpID {
		t.Errorf("lookups = %v", f.siblings)
	}
	if !f.seen[evID] {
		t.Error("event should be recorded as processed")
	}
	out := logs.String()
	var warn string
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "level=WARN") {
			warn = line
		}
	}
	if !strings.Contains(warn, "stale_reservation_id="+resID) || !strings.Contains(warn, " reservation_id="+res2) {
		t.Errorf("substitution must be logged at WARN with both ids, got:\n%s", out)
	}
	if strings.Contains(out, "level=ERROR") {
		t.Errorf("unexpected error log:\n%s", out)
	}
}

func TestShipmentCreatedStaleReservationIDsAreCanonical(t *testing.T) {
	f := newFake()
	f.commitErrFor = map[string]error{strings.ToUpper(resID): store.ErrNotFound}
	f.siblingFor = map[string]string{ordID: res2}
	h := NewHandler(f)
	e := env(events.TypeShipmentCreated, `{"shipment_id":"`+shpID+`","order_id":"`+strings.ToUpper(ordID)+`","customer_id":"not-a-uuid","reservation_id":"`+strings.ToUpper(resID)+`"}`)
	if err := h.Handle(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	if len(f.siblings) != 1 || f.siblings[0] != resID+"/"+ordID+"//"+shpID {
		t.Errorf("lookups = %v", f.siblings)
	}
	if len(f.commits) != 1 || f.commits[0] != res2+"/"+shpID {
		t.Errorf("commits = %v", f.commits)
	}
}

func TestShipmentCreatedStaleReservationWithoutActiveOne(t *testing.T) {
	logs := captureLogs(t)
	f := newFake()
	f.commitErrFor = map[string]error{resID: store.ErrNotFound}
	h := NewHandler(f)
	if err := h.Handle(context.Background(), env(events.TypeShipmentCreated, staleShipment)); err != nil {
		t.Errorf("must be acked, got %v", err)
	}
	if len(f.commits) != 0 {
		t.Errorf("commits = %v", f.commits)
	}
	if len(f.siblings) != 1 {
		t.Errorf("lookups = %v", f.siblings)
	}
	if !f.seen[evID] {
		t.Error("event should be recorded as processed")
	}
	if out := logs.String(); !strings.Contains(out, "level=ERROR") || !strings.Contains(out, "cannot commit reservation") || strings.Contains(out, "level=WARN") {
		t.Errorf("expected only the error log, got:\n%s", out)
	}
}

func TestShipmentCreatedStaleReservationWithoutOrder(t *testing.T) {
	// no usable order id: there is nothing to look for another reservation under
	for _, order := range []string{``, `,"order_id":""`, `,"order_id":"not-a-uuid"`} {
		f := newFake()
		f.commitErrFor = map[string]error{resID: store.ErrNotFound}
		f.siblingFor = map[string]string{"": res2, "not-a-uuid": res2}
		h := NewHandler(f)
		e := env(events.TypeShipmentCreated, `{"shipment_id":"`+shpID+`","reservation_id":"`+resID+`"`+order+`}`)
		if err := h.Handle(context.Background(), e); err != nil {
			t.Errorf("%q: must be acked, got %v", order, err)
		}
		if len(f.siblings) != 0 || len(f.commits) != 0 {
			t.Errorf("%q: lookups=%v commits=%v", order, f.siblings, f.commits)
		}
	}
}

func TestShipmentCreatedCommittedReservationIsNotSubstituted(t *testing.T) {
	// the named reservation commits, or is already committed: the order is not consulted
	f := newFake()
	f.siblingFor = map[string]string{ordID: res2}
	h := NewHandler(f)
	if err := h.Handle(context.Background(), env(events.TypeShipmentCreated, staleShipment)); err != nil {
		t.Fatal(err)
	}
	if len(f.siblings) != 0 || len(f.commits) != 1 || f.commits[0] != resID+"/"+shpID {
		t.Errorf("lookups=%v commits=%v", f.siblings, f.commits)
	}
}

func TestShipmentCreatedStaleReservationAlreadyCommittedForShipment(t *testing.T) {
	// a second event for a shipment whose first event committed the active reservation
	logs := captureLogs(t)
	f := newFake()
	f.commitErrFor = map[string]error{resID: store.ErrNotFound}
	f.siblingDone = map[string]string{ordID: res2}
	h := NewHandler(f)
	if err := h.Handle(context.Background(), env(events.TypeShipmentCreated, staleShipment)); err != nil {
		t.Fatal(err)
	}
	if len(f.commits) != 0 {
		t.Errorf("commits = %v", f.commits)
	}
	if out := logs.String(); strings.Contains(out, "level=ERROR") || strings.Contains(out, "level=WARN") {
		t.Errorf("already committed is not an error:\n%s", out)
	}
}

func TestShipmentCreatedStaleReservationTransientErrorIsRetried(t *testing.T) {
	f := newFake()
	f.commitErrFor = map[string]error{resID: store.ErrNotFound}
	f.siblingFor = map[string]string{ordID: res2}
	f.siblingErr = errors.New("connection reset")
	h := NewHandler(f)
	err := h.Handle(context.Background(), env(events.TypeShipmentCreated, staleShipment))
	if err == nil || errors.Is(err, events.ErrPermanent) {
		t.Errorf("transient error must be returned for retry, got %v", err)
	}
	if f.seen[evID] || len(f.commits) != 0 {
		t.Errorf("failed event must not be marked processed: commits=%v", f.commits)
	}
}

func TestShipmentCreatedWithoutReservationIDDoesNotLookTwice(t *testing.T) {
	// the id already came from the order: a failed commit is not retried against it
	f := newFake()
	f.activeFor[ordID] = resID
	f.commitErrFor = map[string]error{resID: store.ErrNotFound}
	f.siblingFor = map[string]string{ordID: res2}
	h := NewHandler(f)
	if err := h.Handle(context.Background(), env(events.TypeShipmentCreated, `{"shipment_id":"`+shpID+`","order_id":"`+ordID+`"}`)); err != nil {
		t.Fatal(err)
	}
	if len(f.siblings) != 0 || len(f.commits) != 0 {
		t.Errorf("lookups=%v commits=%v", f.siblings, f.commits)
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

func voided(eventID, data string) events.Envelope {
	return events.Envelope{ID: eventID, Type: events.TypeShipmentVoided, Version: 2, Data: []byte(data)}
}

func TestShipmentVoidedRestocksOnce(t *testing.T) {
	f := newFake()
	f.restockFor = map[string]string{shpID: resID}
	h := NewHandler(f)
	data := `{"shipment_id":"` + shpID + `","order_id":"` + ordID + `","reason":"order cancelled","extra":1}`

	// first delivery, a redelivery of it, and a second event for the same shipment
	for _, id := range []string{evID, evID, "66666666-6666-4666-8666-666666666666"} {
		if err := h.Handle(context.Background(), voided(id, data)); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.restocks) != 1 || f.restocks[0] != resID+"/"+shpID+"/"+ordID {
		t.Errorf("restocks = %v", f.restocks)
	}
	if len(f.releases) != 0 || len(f.commits) != 0 {
		t.Errorf("void must not release or commit: releases=%v commits=%v", f.releases, f.commits)
	}
}

func TestShipmentVoidedWithoutCommittedReservationIsAcked(t *testing.T) {
	f := newFake()
	h := NewHandler(f)
	if err := h.Handle(context.Background(), voided(evID, `{"shipment_id":"`+shpID+`","order_id":"`+ordID+`","reason":"x"}`)); err != nil {
		t.Fatal(err)
	}
	if len(f.restocks) != 0 {
		t.Errorf("restocks = %v", f.restocks)
	}
	if !f.seen[evID] {
		t.Error("event should be recorded as processed")
	}
}

func TestShipmentVoidedIDs(t *testing.T) {
	// ids are passed on in canonical form; a malformed one is dropped
	f := newFake()
	f.restockFor = map[string]string{shpID: resID}
	h := NewHandler(f)
	if err := h.Handle(context.Background(), voided(evID, `{"shipment_id":"`+shpID+`","order_id":"not-a-uuid"}`)); err != nil {
		t.Fatal(err)
	}
	if len(f.restocks) != 1 || f.restocks[0] != resID+"/"+shpID+"/" {
		t.Errorf("restocks = %v", f.restocks)
	}
	if got := canonicalUUID("AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA"); got != "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa" {
		t.Errorf("canonicalUUID = %q", got)
	}

	// neither id usable: nothing to match on, do not retry
	h = NewHandler(newFake())
	for _, data := range []string{`{"reason":"x"}`, `{"shipment_id":"1","order_id":""}`, `[1]`} {
		if err := h.Handle(context.Background(), voided(evID, data)); !errors.Is(err, events.ErrPermanent) {
			t.Errorf("%s: got %v", data, err)
		}
	}
}

func TestShipmentVoidedTransientErrorIsRetried(t *testing.T) {
	f := newFake()
	f.restockErr = errors.New("connection reset")
	h := NewHandler(f)
	err := h.Handle(context.Background(), voided(evID, `{"shipment_id":"`+shpID+`","order_id":"`+ordID+`"}`))
	if err == nil || errors.Is(err, events.ErrPermanent) {
		t.Errorf("transient error must be returned for retry, got %v", err)
	}
	if f.seen[evID] {
		t.Error("failed event must not be marked processed")
	}
}

func TestOrderCancelledAfterCommitLeavesStockToVoid(t *testing.T) {
	f := newFake()
	f.relErr = store.ErrCommitted
	f.restockFor = map[string]string{shpID: resID}
	h := NewHandler(f)
	if err := h.Handle(context.Background(), env(events.TypeOrderCancelled, `{"order_id":"`+ordID+`","reservation_id":"`+resID+`"}`)); err != nil {
		t.Fatal(err)
	}
	if len(f.restocks) != 0 || len(f.releases) != 0 {
		t.Errorf("order.cancelled must not touch committed stock: restocks=%v releases=%v", f.restocks, f.releases)
	}
}

func TestConsumedTypesAreHandled(t *testing.T) {
	// every bound routing key must reach a handler, not the ignore branch
	for _, typ := range events.ConsumedTypes {
		f := newFake()
		_ = NewHandler(f).Handle(context.Background(), env(typ, `{"customer_id":"`+cust+`","sku":"S","shipment_id":"`+shpID+`","order_id":"`+ordID+`"}`))
		if !f.seen[evID] {
			t.Errorf("%s is bound but not handled", typ)
		}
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
