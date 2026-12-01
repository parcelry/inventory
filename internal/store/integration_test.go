package store

// Integration tests against a real Postgres. They run when
// INVENTORY_TEST_PG_DSN points at a database the tests may wipe:
//
//	INVENTORY_TEST_PG_DSN=postgres://inventory:inventory@localhost:5432/inventory_test?sslmode=disable go test ./internal/store/

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/parcelry/inventory/internal/events"
	"github.com/parcelry/inventory/internal/migrate"
	"github.com/parcelry/inventory/internal/reservation"
	"github.com/parcelry/inventory/migrations"
)

var migrateOnce sync.Once

func testStore(t *testing.T) *Store {
	t.Helper()
	dsn := os.Getenv("INVENTORY_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("INVENTORY_TEST_PG_DSN not set")
	}
	ctx := context.Background()
	migrateOnce.Do(func() {
		conn, err := pgx.Connect(ctx, dsn)
		if err != nil {
			t.Fatalf("connect: %v", err)
		}
		defer conn.Close(ctx)
		if err := migrate.Run(ctx, conn, migrations.FS); err != nil {
			t.Fatalf("migrate: %v", err)
		}
		// running it again must be a no-op
		if err := migrate.Run(ctx, conn, migrations.FS); err != nil {
			t.Fatalf("second migrate: %v", err)
		}
	})
	s, err := Open(ctx, dsn, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	_, err = s.pool.Exec(ctx, `TRUNCATE outbox, processed_events, reservation_lines, reservations,
		stock_movements, receipt_lines, receipts, stock_levels, items`)
	if err != nil {
		t.Fatalf("truncate: %v", err)
	}
	return s
}

// seedSKU creates a SKU the way the product consumer does.
func seedSKU(t *testing.T, s *Store, customerID, sku string) {
	t.Helper()
	err := s.inTx(context.Background(), func(tx pgx.Tx) error {
		return s.UpsertProduct(context.Background(), tx, ProductUpsert{
			ProductID: uuid.NewString(), CustomerID: customerID, SKU: sku, Name: "Item " + sku,
			WeightGrams: 250, LengthMM: 100, WidthMM: 80, HeightMM: 40, Active: true,
		})
	})
	if err != nil {
		t.Fatal(err)
	}
}

func receive(t *testing.T, s *Store, customerID, wh string, lines ...reservation.Line) {
	t.Helper()
	_, err := s.CreateReceipt(context.Background(), ReceiptInput{
		CustomerID: customerID, WarehouseCode: wh, Reference: "ASN-test", CreatedBy: "test", Lines: lines,
	})
	if err != nil {
		t.Fatal(err)
	}
}

func stockOf(t *testing.T, s *Store, customerID, sku, wh string) StockLevel {
	t.Helper()
	items, _, err := s.ListStock(context.Background(), StockFilter{CustomerID: customerID, SKU: sku, Warehouse: wh})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("expected one stock row for %s@%s, got %d", sku, wh, len(items))
	}
	return items[0]
}

func outboxTypes(t *testing.T, s *Store) map[string][]json.RawMessage {
	t.Helper()
	rows, err := s.pool.Query(context.Background(), `SELECT payload FROM outbox ORDER BY created_at`)
	if err != nil {
		t.Fatal(err)
	}
	payloads, err := pgx.CollectRows(rows, pgx.RowTo[[]byte])
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]json.RawMessage{}
	for _, p := range payloads {
		env, err := events.Decode(p)
		if err != nil {
			t.Fatalf("outbox payload does not decode: %v", err)
		}
		if env.Version != 2 || env.Source != "inventory" {
			t.Errorf("bad envelope %s", p)
		}
		out[env.Type] = append(out[env.Type], env.Data)
	}
	return out
}

func TestSeededWarehouses(t *testing.T) {
	s := testStore(t)
	whs, err := s.ListWarehouses(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(whs) != 2 || whs[0].Code != "AMS1" || whs[0].Country != "NL" || whs[1].Code != "LEJ1" || whs[1].Country != "DE" {
		t.Errorf("warehouses = %+v", whs)
	}
}

func TestUpsertProductKeepsReorderPoint(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	cust := uuid.NewString()
	seedSKU(t, s, cust, "TEE-M")
	if _, err := s.SetReorderPoint(ctx, cust, "TEE-M", 7); err != nil {
		t.Fatal(err)
	}
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		return s.UpsertProduct(ctx, tx, ProductUpsert{CustomerID: cust, SKU: "TEE-M", Name: "Renamed", WeightGrams: 300, Active: false})
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.GetSKU(ctx, cust, "TEE-M")
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "Renamed" || got.WeightGrams != 300 || got.Active || got.ReorderPoint != 7 || got.ProductID == nil {
		t.Errorf("sku = %+v", got)
	}

	// same code under another customer makes the unscoped lookup ambiguous
	other := uuid.NewString()
	seedSKU(t, s, other, "TEE-M")
	if _, err := s.GetSKU(ctx, "", "TEE-M"); !errors.Is(err, ErrAmbiguousSKU) {
		t.Errorf("expected ErrAmbiguousSKU, got %v", err)
	}
	if _, err := s.GetSKU(ctx, cust, "NOPE"); !errors.Is(err, ErrNotFound) {
		t.Errorf("expected ErrNotFound, got %v", err)
	}
	list, total, err := s.ListSKUs(ctx, other, Page{})
	if err != nil || total != 1 || len(list) != 1 {
		t.Errorf("list scoped: total=%d len=%d err=%v", total, len(list), err)
	}
	if _, total, _ = s.ListSKUs(ctx, "", Page{}); total != 2 {
		t.Errorf("list all: total=%d", total)
	}
}

func TestReceiptAndAdjustment(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	cust := uuid.NewString()
	seedSKU(t, s, cust, "MUG")

	_, err := s.CreateReceipt(ctx, ReceiptInput{CustomerID: cust, WarehouseCode: "AMS1", Lines: []reservation.Line{{SKU: "GHOST", Quantity: 1}}})
	var unknown *UnknownSKUError
	if !errors.As(err, &unknown) || unknown.SKU != "GHOST" {
		t.Fatalf("expected UnknownSKUError, got %v", err)
	}
	_, err = s.CreateReceipt(ctx, ReceiptInput{CustomerID: cust, WarehouseCode: "XXX1", Lines: []reservation.Line{{SKU: "MUG", Quantity: 1}}})
	if !errors.Is(err, ErrUnknownWarehouse) {
		t.Fatalf("expected ErrUnknownWarehouse, got %v", err)
	}

	receive(t, s, cust, "AMS1", reservation.Line{SKU: "MUG", Quantity: 10}, reservation.Line{SKU: "MUG", Quantity: 5})
	if sl := stockOf(t, s, cust, "MUG", "AMS1"); sl.OnHand != 15 || sl.Reserved != 0 || sl.Available != 15 {
		t.Errorf("after receipt: %+v", sl)
	}

	adj, err := s.Adjust(ctx, AdjustInput{CustomerID: cust, WarehouseCode: "AMS1", SKU: "MUG", Delta: -4, Reason: "damaged"})
	if err != nil {
		t.Fatal(err)
	}
	if adj.OnHand != 11 || adj.Available != 11 || adj.MovementID == "" {
		t.Errorf("adjustment = %+v", adj)
	}
	if _, err := s.Adjust(ctx, AdjustInput{CustomerID: cust, WarehouseCode: "AMS1", SKU: "MUG", Delta: -12, Reason: "x"}); !errors.Is(err, ErrNegativeStock) {
		t.Errorf("expected ErrNegativeStock, got %v", err)
	}
	// a warehouse that never held the SKU starts from zero
	if _, err := s.Adjust(ctx, AdjustInput{CustomerID: cust, WarehouseCode: "LEJ1", SKU: "MUG", Delta: -1, Reason: "x"}); !errors.Is(err, ErrNegativeStock) {
		t.Errorf("expected ErrNegativeStock on empty row, got %v", err)
	}

	mv, total, err := s.ListMovements(ctx, MovementFilter{CustomerID: cust, SKU: "MUG"})
	if err != nil {
		t.Fatal(err)
	}
	if total != 2 || len(mv) != 2 {
		t.Fatalf("movements: total=%d %+v", total, mv)
	}
	byType := map[string]int{}
	for _, m := range mv {
		byType[m.Type] = m.Quantity
	}
	if byType[MovementReceipt] != 15 || byType[MovementAdjustment] != -4 {
		t.Errorf("movements = %+v", mv)
	}
}

func TestReserveSingleWarehouseAllOrNothing(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	cust := uuid.NewString()
	seedSKU(t, s, cust, "A")
	seedSKU(t, s, cust, "B")
	receive(t, s, cust, "AMS1", reservation.Line{SKU: "A", Quantity: 5})
	receive(t, s, cust, "LEJ1", reservation.Line{SKU: "A", Quantity: 5}, reservation.Line{SKU: "B", Quantity: 2})

	// AMS1 comes first but has no B: the whole order goes to LEJ1
	order := uuid.NewString()
	res, created, err := s.Reserve(ctx, ReserveInput{OrderID: order, CustomerID: cust, Lines: []reservation.Line{{SKU: "A", Quantity: 3}, {SKU: "B", Quantity: 2}}})
	if err != nil || !created {
		t.Fatalf("reserve: created=%v err=%v", created, err)
	}
	if res.WarehouseCode != "LEJ1" || res.Status != StatusActive || len(res.Lines) != 2 || res.ReservationID != res.ID {
		t.Errorf("reservation = %+v", res)
	}
	if d := time.Until(res.ExpiresAt); d < 59*time.Minute || d > 61*time.Minute {
		t.Errorf("expires in %v, want ~1h", d)
	}
	if sl := stockOf(t, s, cust, "A", "LEJ1"); sl.OnHand != 5 || sl.Reserved != 3 || sl.Available != 2 {
		t.Errorf("A@LEJ1 = %+v", sl)
	}
	if sl := stockOf(t, s, cust, "A", "AMS1"); sl.Reserved != 0 {
		t.Errorf("A@AMS1 touched: %+v", sl)
	}

	// replay returns the same reservation and reserves nothing more
	again, created, err := s.Reserve(ctx, ReserveInput{OrderID: order, CustomerID: cust, Lines: []reservation.Line{{SKU: "A", Quantity: 3}, {SKU: "B", Quantity: 2}}})
	if err != nil || created || again.ID != res.ID {
		t.Fatalf("replay: id=%s created=%v err=%v", again.ID, created, err)
	}
	if sl := stockOf(t, s, cust, "A", "LEJ1"); sl.Reserved != 3 {
		t.Errorf("replay reserved again: %+v", sl)
	}

	// 7 of A exist in total but no single warehouse has them
	_, _, err = s.Reserve(ctx, ReserveInput{OrderID: uuid.NewString(), CustomerID: cust, Lines: []reservation.Line{{SKU: "A", Quantity: 6}}})
	var short *InsufficientStockError
	if !errors.As(err, &short) {
		t.Fatalf("expected InsufficientStockError, got %v", err)
	}
	if len(short.Details) != 1 || short.Details[0].SKU != "A" || short.Details[0].Requested != 6 || short.Details[0].Available != 5 {
		t.Errorf("details = %+v", short.Details)
	}
	if sl := stockOf(t, s, cust, "A", "AMS1"); sl.Reserved != 0 {
		t.Errorf("failed reservation left stock reserved: %+v", sl)
	}

	// unknown SKU is a shortfall, not an error
	_, _, err = s.Reserve(ctx, ReserveInput{OrderID: uuid.NewString(), CustomerID: cust, Lines: []reservation.Line{{SKU: "NOPE", Quantity: 1}}})
	if !errors.As(err, &short) || short.Details[0].Available != 0 {
		t.Errorf("unknown sku: %v", err)
	}

	// preferred warehouse wins when it can cover
	pref, _, err := s.Reserve(ctx, ReserveInput{OrderID: uuid.NewString(), CustomerID: cust, Lines: []reservation.Line{{SKU: "A", Quantity: 1}}, PreferredWarehouse: "LEJ1"})
	if err != nil || pref.WarehouseCode != "LEJ1" {
		t.Errorf("preferred: %+v err=%v", pref, err)
	}

	av, err := s.Availability(ctx, cust, []string{"A", "B", "NOPE"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"A": 6, "B": 0, "NOPE": 0}
	for _, a := range av {
		if want[a.SKU] != a.Available {
			t.Errorf("availability %s = %d, want %d", a.SKU, a.Available, want[a.SKU])
		}
	}
	if len(av) != 3 {
		t.Errorf("availability = %+v", av)
	}
}

func TestConcurrentReservationsDoNotOversell(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	cust := uuid.NewString()
	seedSKU(t, s, cust, "HOT")
	receive(t, s, cust, "AMS1", reservation.Line{SKU: "HOT", Quantity: 10})

	const workers = 30
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok, short := 0, 0
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := s.Reserve(ctx, ReserveInput{OrderID: uuid.NewString(), CustomerID: cust, Lines: []reservation.Line{{SKU: "HOT", Quantity: 1}}})
			mu.Lock()
			defer mu.Unlock()
			var ise *InsufficientStockError
			switch {
			case err == nil:
				ok++
			case errors.As(err, &ise):
				short++
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	wg.Wait()
	if ok != 10 || short != workers-10 {
		t.Errorf("ok=%d short=%d, want 10/%d", ok, short, workers-10)
	}
	if sl := stockOf(t, s, cust, "HOT", "AMS1"); sl.Reserved != 10 || sl.Available != 0 {
		t.Errorf("stock = %+v", sl)
	}
}

func TestConcurrentReserveSameOrder(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	cust := uuid.NewString()
	seedSKU(t, s, cust, "ONE")
	receive(t, s, cust, "AMS1", reservation.Line{SKU: "ONE", Quantity: 50})

	order := uuid.NewString()
	var wg sync.WaitGroup
	ids := make(chan string, 12)
	creates := make(chan bool, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, created, err := s.Reserve(ctx, ReserveInput{OrderID: order, CustomerID: cust, Lines: []reservation.Line{{SKU: "ONE", Quantity: 2}}})
			if err != nil {
				t.Errorf("reserve: %v", err)
				return
			}
			ids <- res.ID
			creates <- created
		}()
	}
	wg.Wait()
	close(ids)
	close(creates)
	seen := map[string]bool{}
	for id := range ids {
		seen[id] = true
	}
	n := 0
	for c := range creates {
		if c {
			n++
		}
	}
	if len(seen) != 1 || n != 1 {
		t.Errorf("distinct reservations=%d, created=%d; want 1/1", len(seen), n)
	}
	if sl := stockOf(t, s, cust, "ONE", "AMS1"); sl.Reserved != 2 {
		t.Errorf("stock = %+v", sl)
	}
}

func TestReleaseIsIdempotent(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	cust := uuid.NewString()
	seedSKU(t, s, cust, "R")
	receive(t, s, cust, "AMS1", reservation.Line{SKU: "R", Quantity: 4})
	order := uuid.NewString()
	res, _, err := s.Reserve(ctx, ReserveInput{OrderID: order, CustomerID: cust, Lines: []reservation.Line{{SKU: "R", Quantity: 4}}})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := s.Release(ctx, res.ID); err != nil {
			t.Fatalf("release #%d: %v", i+1, err)
		}
	}
	if sl := stockOf(t, s, cust, "R", "AMS1"); sl.OnHand != 4 || sl.Reserved != 0 {
		t.Errorf("stock = %+v", sl)
	}
	if err := s.Release(ctx, uuid.NewString()); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown id: %v", err)
	}
	got, err := s.GetReservation(ctx, res.ID)
	if err != nil || got.Status != StatusReleased {
		t.Errorf("status = %q err=%v", got.Status, err)
	}

	// the order can be reserved again after a release
	second, created, err := s.Reserve(ctx, ReserveInput{OrderID: order, CustomerID: cust, Lines: []reservation.Line{{SKU: "R", Quantity: 1}}})
	if err != nil || !created || second.ID == res.ID {
		t.Errorf("re-reserve: %+v created=%v err=%v", second, created, err)
	}
	list, total, err := s.ListReservations(ctx, ReservationFilter{CustomerID: cust, OrderID: order})
	if err != nil || total != 2 || len(list) != 2 {
		t.Errorf("list: total=%d err=%v", total, err)
	}
	list, total, _ = s.ListReservations(ctx, ReservationFilter{CustomerID: cust, Status: StatusActive})
	if total != 1 || list[0].ID != second.ID || len(list[0].Lines) != 1 {
		t.Errorf("active list = %+v", list)
	}
	if _, total, _ = s.ListReservations(ctx, ReservationFilter{CustomerID: uuid.NewString()}); total != 0 {
		t.Errorf("other tenant sees %d reservations", total)
	}
}

func TestCommitReservation(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	cust := uuid.NewString()
	seedSKU(t, s, cust, "C")
	if _, err := s.SetReorderPoint(ctx, cust, "C", 5); err != nil {
		t.Fatal(err)
	}
	receive(t, s, cust, "AMS1", reservation.Line{SKU: "C", Quantity: 8})
	order, shipment := uuid.NewString(), uuid.NewString()
	res, _, err := s.Reserve(ctx, ReserveInput{OrderID: order, CustomerID: cust, Lines: []reservation.Line{{SKU: "C", Quantity: 3}}})
	if err != nil {
		t.Fatal(err)
	}

	commit := func(eventID string) (dup, committed bool) {
		dup, err := s.ProcessOnce(ctx, eventID, events.TypeShipmentCreated, func(tx pgx.Tx) error {
			var err error
			committed, err = s.CommitTx(ctx, tx, res.ID, shipment, eventID)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return dup, committed
	}

	ev := uuid.NewString()
	if dup, committed := commit(ev); dup || !committed {
		t.Fatalf("first commit: dup=%v committed=%v", dup, committed)
	}
	if dup, _ := commit(ev); !dup {
		t.Error("redelivered event was processed twice")
	}
	if dup, committed := commit(uuid.NewString()); dup || committed {
		t.Errorf("second event for same reservation: dup=%v committed=%v", dup, committed)
	}

	if sl := stockOf(t, s, cust, "C", "AMS1"); sl.OnHand != 5 || sl.Reserved != 0 || sl.Available != 5 {
		t.Errorf("stock = %+v", sl)
	}
	got, _ := s.GetReservation(ctx, res.ID)
	if got.Status != StatusCommitted || got.ShipmentID == nil || *got.ShipmentID != shipment {
		t.Errorf("reservation = %+v", got)
	}
	if err := s.Release(ctx, res.ID); !errors.Is(err, ErrCommitted) {
		t.Errorf("release after commit: %v", err)
	}
	// reserving again for the order returns the committed reservation
	again, created, err := s.Reserve(ctx, ReserveInput{OrderID: order, CustomerID: cust, Lines: []reservation.Line{{SKU: "C", Quantity: 3}}})
	if err != nil || created || again.ID != res.ID || again.Status != StatusCommitted {
		t.Errorf("reserve after commit: %+v created=%v err=%v", again, created, err)
	}

	out := outboxTypes(t, s)
	if len(out[events.TypeReservationCommitted]) != 1 {
		t.Fatalf("reservation.committed events = %d", len(out[events.TypeReservationCommitted]))
	}
	var rc events.ReservationCommittedData
	json.Unmarshal(out[events.TypeReservationCommitted][0], &rc) //nolint:errcheck
	if rc.ReservationID != res.ID || rc.OrderID != order || rc.ShipmentID != shipment || rc.WarehouseCode != "AMS1" {
		t.Errorf("reservation.committed data = %+v", rc)
	}
	// available (5) <= reorder point (5): exactly one stock.low
	if len(out[events.TypeStockLow]) != 1 {
		t.Fatalf("stock.low events = %d", len(out[events.TypeStockLow]))
	}
	var low events.StockLowData
	json.Unmarshal(out[events.TypeStockLow][0], &low) //nolint:errcheck
	if low.CustomerID != cust || low.SKU != "C" || low.WarehouseCode != "AMS1" || low.Available != 5 || low.ReorderPoint != 5 {
		t.Errorf("stock.low data = %+v", low)
	}

	mv, _, _ := s.ListMovements(ctx, MovementFilter{CustomerID: cust})
	types := map[string]int{}
	for _, m := range mv {
		types[m.Type]++
	}
	if types[MovementReceipt] != 1 || types[MovementReserve] != 1 || types[MovementCommit] != 1 {
		t.Errorf("ledger = %v", types)
	}
}

// commitFor reserves and commits one order the way the worker does.
func commitFor(t *testing.T, s *Store, cust, order, shipment string, lines ...reservation.Line) Reservation {
	t.Helper()
	ctx := context.Background()
	res, created, err := s.Reserve(ctx, ReserveInput{OrderID: order, CustomerID: cust, Lines: lines})
	if err != nil || !created {
		t.Fatalf("reserve: created=%v err=%v", created, err)
	}
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		_, err := s.CommitTx(ctx, tx, res.ID, shipment, "")
		return err
	})
	if err != nil {
		t.Fatalf("commit: %v", err)
	}
	return res
}

// void handles one shipment.voided event the way the worker does.
func void(t *testing.T, s *Store, eventID, shipment, order string) (dup, restocked bool, id string) {
	t.Helper()
	ctx := context.Background()
	dup, err := s.ProcessOnce(ctx, eventID, events.TypeShipmentVoided, func(tx pgx.Tx) error {
		var err error
		id, restocked, err = s.RestockVoidedTx(ctx, tx, shipment, order)
		return err
	})
	if err != nil {
		t.Fatalf("void: %v", err)
	}
	return dup, restocked, id
}

func movementsOf(t *testing.T, s *Store, cust, typ string) []Movement {
	t.Helper()
	mv, _, err := s.ListMovements(context.Background(), MovementFilter{CustomerID: cust})
	if err != nil {
		t.Fatal(err)
	}
	var out []Movement
	for _, m := range mv {
		if m.Type == typ {
			out = append(out, m)
		}
	}
	return out
}

func TestVoidedShipmentRestocksCommittedReservation(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	cust := uuid.NewString()
	seedSKU(t, s, cust, "V1")
	seedSKU(t, s, cust, "V2")
	receive(t, s, cust, "AMS1", reservation.Line{SKU: "V1", Quantity: 93}, reservation.Line{SKU: "V2", Quantity: 10})
	receive(t, s, cust, "LEJ1", reservation.Line{SKU: "V1", Quantity: 7})
	order, shipment := uuid.NewString(), uuid.NewString()
	res := commitFor(t, s, cust, order, shipment,
		reservation.Line{SKU: "V1", Quantity: 4}, reservation.Line{SKU: "V2", Quantity: 1})

	if sl := stockOf(t, s, cust, "V1", "AMS1"); sl.OnHand != 89 || sl.Reserved != 0 {
		t.Fatalf("stock after commit = %+v", sl)
	}

	ev := uuid.NewString()
	dup, restocked, id := void(t, s, ev, shipment, order)
	if dup || !restocked || id != res.ID {
		t.Fatalf("first void: dup=%v restocked=%v id=%s", dup, restocked, id)
	}
	// the same event redelivered, then a second event for the same shipment
	if dup, _, _ := void(t, s, ev, shipment, order); !dup {
		t.Error("redelivered event was processed twice")
	}
	if dup, restocked, _ := void(t, s, uuid.NewString(), shipment, order); dup || restocked {
		t.Errorf("second void: dup=%v restocked=%v", dup, restocked)
	}

	if sl := stockOf(t, s, cust, "V1", "AMS1"); sl.OnHand != 93 || sl.Reserved != 0 || sl.Available != 93 {
		t.Errorf("V1@AMS1 = %+v", sl)
	}
	if sl := stockOf(t, s, cust, "V2", "AMS1"); sl.OnHand != 10 || sl.Reserved != 0 {
		t.Errorf("V2@AMS1 = %+v", sl)
	}
	if sl := stockOf(t, s, cust, "V1", "LEJ1"); sl.OnHand != 7 || sl.Reserved != 0 {
		t.Errorf("other warehouse touched: %+v", sl)
	}

	got, err := s.GetReservation(ctx, res.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != StatusReleased || got.ShipmentID == nil || *got.ShipmentID != shipment {
		t.Errorf("reservation = %+v", got)
	}

	restocks := movementsOf(t, s, cust, MovementRestock)
	if len(restocks) != 2 {
		t.Fatalf("restock movements = %+v", restocks)
	}
	qty := map[string]int{}
	for _, m := range restocks {
		qty[m.SKU] = m.Quantity
		if m.WarehouseCode != "AMS1" || m.Reference != "shipment:"+shipment || m.Reason != "shipment voided" {
			t.Errorf("restock movement = %+v", m)
		}
	}
	if qty["V1"] != 4 || qty["V2"] != 1 {
		t.Errorf("restock quantities = %v", qty)
	}
	if n := len(movementsOf(t, s, cust, MovementRelease)); n != 0 {
		t.Errorf("a restock is not a release, got %d release movements", n)
	}
	// on_hand is the sum of the ledger entries that move goods
	var ledger int
	err = s.pool.QueryRow(ctx, `
		SELECT sum(m.quantity)::int FROM stock_movements m JOIN items i ON i.id = m.item_id
		WHERE i.customer_id = $1 AND i.item_code = 'V1' AND m.movement_type IN ('receipt', 'adjustment', 'commit', 'restock')`,
		cust).Scan(&ledger)
	if err != nil || ledger != 100 {
		t.Errorf("ledger sum for V1 = %d, err %v", ledger, err)
	}

	// the DELETE path is unchanged: nothing more to give back
	if err := s.Release(ctx, res.ID); err != nil {
		t.Errorf("release after restock: %v", err)
	}
	if sl := stockOf(t, s, cust, "V1", "AMS1"); sl.OnHand != 93 || sl.Reserved != 0 {
		t.Errorf("stock after release = %+v", sl)
	}
	// and a late shipment.created cannot commit it again
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		_, err := s.CommitTx(ctx, tx, res.ID, shipment, "")
		return err
	})
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("commit after restock: %v", err)
	}
}

func TestReserveAfterVoidCreatesNewReservation(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	cust := uuid.NewString()
	seedSKU(t, s, cust, "RV")
	receive(t, s, cust, "AMS1", reservation.Line{SKU: "RV", Quantity: 5})
	order, shipment := uuid.NewString(), uuid.NewString()
	lines := []reservation.Line{{SKU: "RV", Quantity: 5}}
	first := commitFor(t, s, cust, order, shipment, lines...)

	if _, restocked, _ := void(t, s, uuid.NewString(), shipment, order); !restocked {
		t.Fatal("void did not restock")
	}
	// all 5 are needed again, so this only works if the stock really came back
	second, created, err := s.Reserve(ctx, ReserveInput{OrderID: order, CustomerID: cust, Lines: lines})
	if err != nil || !created {
		t.Fatalf("reserve after void: created=%v err=%v", created, err)
	}
	if second.ID == first.ID || second.Status != StatusActive || second.ShipmentID != nil {
		t.Errorf("expected a fresh active reservation, got %+v (first %s)", second, first.ID)
	}
	if sl := stockOf(t, s, cust, "RV", "AMS1"); sl.OnHand != 5 || sl.Reserved != 5 {
		t.Errorf("stock = %+v", sl)
	}

	// The new reservation ships under another shipment. A repeated void of
	// the first shipment must not touch it, before or after its commit.
	if _, restocked, _ := void(t, s, uuid.NewString(), shipment, order); restocked {
		t.Error("void of the old shipment restocked an active reservation")
	}
	shipment2 := uuid.NewString()
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		_, err := s.CommitTx(ctx, tx, second.ID, shipment2, "")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, restocked, _ := void(t, s, uuid.NewString(), shipment, order); restocked {
		t.Error("void of the old shipment restocked the new shipment's reservation")
	}
	if sl := stockOf(t, s, cust, "RV", "AMS1"); sl.OnHand != 0 || sl.Reserved != 0 {
		t.Errorf("stock = %+v", sl)
	}
	if _, total, _ := s.ListReservations(ctx, ReservationFilter{OrderID: order}); total != 2 {
		t.Errorf("reservations for order = %d", total)
	}
}

func TestVoidWithoutCommittedReservationIsNoop(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	cust := uuid.NewString()
	seedSKU(t, s, cust, "N")
	receive(t, s, cust, "AMS1", reservation.Line{SKU: "N", Quantity: 6})
	lines := []reservation.Line{{SKU: "N", Quantity: 2}}

	check := func(what string, onHand, reserved int) {
		t.Helper()
		if sl := stockOf(t, s, cust, "N", "AMS1"); sl.OnHand != onHand || sl.Reserved != reserved {
			t.Errorf("%s: stock = %+v", what, sl)
		}
		if n := len(movementsOf(t, s, cust, MovementRestock)); n != 0 {
			t.Errorf("%s: %d restock movements", what, n)
		}
	}

	// unknown order and shipment
	if _, restocked, _ := void(t, s, uuid.NewString(), uuid.NewString(), uuid.NewString()); restocked {
		t.Error("unknown reservation restocked")
	}
	check("unknown", 6, 0)

	// active: left to order.cancelled
	order := uuid.NewString()
	active, _, err := s.Reserve(ctx, ReserveInput{OrderID: order, CustomerID: cust, Lines: lines})
	if err != nil {
		t.Fatal(err)
	}
	if _, restocked, _ := void(t, s, uuid.NewString(), uuid.NewString(), order); restocked {
		t.Error("active reservation restocked")
	}
	check("active", 6, 2)
	if got, _ := s.GetReservation(ctx, active.ID); got.Status != StatusActive {
		t.Errorf("active reservation became %s", got.Status)
	}

	// released
	if err := s.Release(ctx, active.ID); err != nil {
		t.Fatal(err)
	}
	if _, restocked, _ := void(t, s, uuid.NewString(), uuid.NewString(), order); restocked {
		t.Error("released reservation restocked")
	}
	check("released", 6, 0)

	// expired
	order2 := uuid.NewString()
	exp, _, err := s.Reserve(ctx, ReserveInput{OrderID: order2, CustomerID: cust, Lines: lines})
	if err != nil {
		t.Fatal(err)
	}
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		_, err := s.ReleaseTx(ctx, tx, exp.ID, StatusExpired)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, restocked, _ := void(t, s, uuid.NewString(), uuid.NewString(), order2); restocked {
		t.Error("expired reservation restocked")
	}
	check("expired", 6, 0)
	if got, _ := s.GetReservation(ctx, exp.ID); got.Status != StatusExpired {
		t.Errorf("expired reservation became %s", got.Status)
	}

	// committed, but for another shipment
	order3, shipment3 := uuid.NewString(), uuid.NewString()
	committed := commitFor(t, s, cust, order3, shipment3, lines...)
	if _, restocked, _ := void(t, s, uuid.NewString(), uuid.NewString(), order3); restocked {
		t.Error("void of another shipment restocked")
	}
	if _, restocked, _ := void(t, s, uuid.NewString(), "", order3); restocked {
		t.Error("void without shipment id restocked a reservation that has one")
	}
	check("other shipment", 4, 0)
	if got, _ := s.GetReservation(ctx, committed.ID); got.Status != StatusCommitted {
		t.Errorf("committed reservation became %s", got.Status)
	}
}

func TestVoidMatchesByOrderOrShipmentAlone(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	cust := uuid.NewString()
	seedSKU(t, s, cust, "M")
	receive(t, s, cust, "LEJ1", reservation.Line{SKU: "M", Quantity: 9})
	lines := []reservation.Line{{SKU: "M", Quantity: 3}}

	// committed without a shipment id: matched on the order
	order := uuid.NewString()
	res := commitFor(t, s, cust, order, "", lines...)
	if got, _ := s.GetReservation(ctx, res.ID); got.Status != StatusCommitted || got.ShipmentID != nil {
		t.Fatalf("reservation = %+v", got)
	}
	if _, restocked, id := void(t, s, uuid.NewString(), uuid.NewString(), order); !restocked || id != res.ID {
		t.Fatalf("void by order: restocked=%v id=%s", restocked, id)
	}
	mv := movementsOf(t, s, cust, MovementRestock)
	if len(mv) != 1 || mv[0].Reference != "order:"+order || mv[0].Quantity != 3 || mv[0].WarehouseCode != "LEJ1" {
		t.Errorf("restock movements = %+v", mv)
	}

	// event without an order id: matched on the stored shipment id
	order2, shipment2 := uuid.NewString(), uuid.NewString()
	res2 := commitFor(t, s, cust, order2, shipment2, lines...)
	if _, restocked, id := void(t, s, uuid.NewString(), shipment2, ""); !restocked || id != res2.ID {
		t.Fatalf("void by shipment: restocked=%v id=%s", restocked, id)
	}
	if sl := stockOf(t, s, cust, "M", "LEJ1"); sl.OnHand != 9 || sl.Reserved != 0 {
		t.Errorf("stock = %+v", sl)
	}
}

func TestConcurrentVoidsRestockOnce(t *testing.T) {
	s := testStore(t)
	cust := uuid.NewString()
	seedSKU(t, s, cust, "CV")
	receive(t, s, cust, "AMS1", reservation.Line{SKU: "CV", Quantity: 20})
	order, shipment := uuid.NewString(), uuid.NewString()
	commitFor(t, s, cust, order, shipment, reservation.Line{SKU: "CV", Quantity: 6})

	const n = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	restocks := 0
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var ok bool
			_, err := s.ProcessOnce(context.Background(), uuid.NewString(), events.TypeShipmentVoided, func(tx pgx.Tx) error {
				var err error
				_, ok, err = s.RestockVoidedTx(context.Background(), tx, shipment, order)
				return err
			})
			if err != nil {
				t.Error(err)
			}
			if ok {
				mu.Lock()
				restocks++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if restocks != 1 {
		t.Errorf("restocked %d times", restocks)
	}
	if sl := stockOf(t, s, cust, "CV", "AMS1"); sl.OnHand != 20 || sl.Reserved != 0 {
		t.Errorf("stock = %+v", sl)
	}
	if n := len(movementsOf(t, s, cust, MovementRestock)); n != 1 {
		t.Errorf("restock movements = %d", n)
	}
}

func TestRestockRearmsLowStockAlert(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	cust := uuid.NewString()
	seedSKU(t, s, cust, "L")
	if _, err := s.SetReorderPoint(ctx, cust, "L", 5); err != nil {
		t.Fatal(err)
	}
	receive(t, s, cust, "AMS1", reservation.Line{SKU: "L", Quantity: 8})
	alerted := func() bool {
		t.Helper()
		var a bool
		err := s.pool.QueryRow(ctx, `
			SELECT sl.low_alerted_at IS NOT NULL FROM stock_levels sl JOIN items i ON i.id = sl.item_id
			WHERE i.customer_id = $1 AND i.item_code = 'L'`, cust).Scan(&a)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}

	// reserving 4 leaves 4 available: low, one alert
	order, shipment := uuid.NewString(), uuid.NewString()
	commitFor(t, s, cust, order, shipment, reservation.Line{SKU: "L", Quantity: 4})
	if !alerted() {
		t.Fatal("expected the row to be alerted after the commit")
	}
	if n := len(outboxTypes(t, s)[events.TypeStockLow]); n != 1 {
		t.Fatalf("stock.low events = %d", n)
	}

	// the void brings available back to 8: no new alert, and the row is re-armed
	if _, restocked, _ := void(t, s, uuid.NewString(), shipment, order); !restocked {
		t.Fatal("void did not restock")
	}
	if alerted() {
		t.Error("alert state not cleared by the restock")
	}
	if n := len(outboxTypes(t, s)[events.TypeStockLow]); n != 1 {
		t.Errorf("stock.low events after restock = %d", n)
	}

	// the next low episode alerts again
	commitFor(t, s, cust, uuid.NewString(), uuid.NewString(), reservation.Line{SKU: "L", Quantity: 4})
	if n := len(outboxTypes(t, s)[events.TypeStockLow]); n != 2 {
		t.Errorf("stock.low events after second episode = %d", n)
	}
}

// ship handles one shipment.created event that names a reservation, the way
// the worker does: commit the named reservation and, if that one is unknown,
// released or expired, the order's active reservation instead. id is the
// reservation the shipment ended up committed against, "" if none.
func ship(t *testing.T, s *Store, eventID, named, order, cust, shipment string) (dup, committed bool, id string) {
	t.Helper()
	ctx := context.Background()
	dup, err := s.ProcessOnce(ctx, eventID, events.TypeShipmentCreated, func(tx pgx.Tx) error {
		var err error
		committed, err = s.CommitTx(ctx, tx, named, shipment, eventID)
		if err == nil {
			id = named
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		id, committed, err = s.CommitActiveForOrderTx(ctx, tx, named, order, cust, shipment, eventID)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return err
	})
	if err != nil {
		t.Fatalf("ship: %v", err)
	}
	return dup, committed, id
}

// reserveAgain makes the reservation core-api asks for after the order's
// earlier one expired or was released.
func reserveAgain(t *testing.T, s *Store, cust, order string, lines ...reservation.Line) Reservation {
	t.Helper()
	res, created, err := s.Reserve(context.Background(), ReserveInput{OrderID: order, CustomerID: cust, Lines: lines})
	if err != nil || !created || res.Status != StatusActive {
		t.Fatalf("reserve again: %+v created=%v err=%v", res, created, err)
	}
	return res
}

// expire lets the sweeper expire one reservation.
func expire(t *testing.T, s *Store, id string) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.pool.Exec(ctx, `UPDATE reservations SET expires_at = now() - interval '5 minutes' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ExpireDue(ctx, time.Now(), 100); err != nil || n != 1 {
		t.Fatalf("expired %d err=%v", n, err)
	}
}

func committedEvents(t *testing.T, s *Store) []events.ReservationCommittedData {
	t.Helper()
	var out []events.ReservationCommittedData
	for _, raw := range outboxTypes(t, s)[events.TypeReservationCommitted] {
		var d events.ReservationCommittedData
		if err := json.Unmarshal(raw, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

func TestShipmentNamingStaleReservationCommitsActiveOne(t *testing.T) {
	for _, final := range []string{StatusExpired, StatusReleased} {
		t.Run(final, func(t *testing.T) {
			s := testStore(t)
			ctx := context.Background()
			cust := uuid.NewString()
			seedSKU(t, s, cust, "S")
			receive(t, s, cust, "AMS1", reservation.Line{SKU: "S", Quantity: 10})
			order, shipment := uuid.NewString(), uuid.NewString()
			line := reservation.Line{SKU: "S", Quantity: 3}

			r1 := reserveAgain(t, s, cust, order, line)
			if final == StatusExpired {
				expire(t, s, r1.ID)
			} else if err := s.Release(ctx, r1.ID); err != nil {
				t.Fatal(err)
			}
			r2 := reserveAgain(t, s, cust, order, line)
			if r2.ID == r1.ID {
				t.Fatal("expected a new reservation")
			}

			ev := uuid.NewString()
			dup, committed, id := ship(t, s, ev, r1.ID, order, cust, shipment)
			if dup || !committed || id != r2.ID {
				t.Fatalf("ship: dup=%v committed=%v id=%s, want %s", dup, committed, id, r2.ID)
			}
			// a redelivery, and a second event for the same shipment
			if dup, _, _ := ship(t, s, ev, r1.ID, order, cust, shipment); !dup {
				t.Error("redelivered event was processed twice")
			}
			if dup, committed, id := ship(t, s, uuid.NewString(), r1.ID, order, cust, shipment); dup || committed || id != r2.ID {
				t.Errorf("second event: dup=%v committed=%v id=%s", dup, committed, id)
			}
			// a different shipment for the order has nothing left to commit
			if _, committed, id := ship(t, s, uuid.NewString(), r1.ID, order, cust, uuid.NewString()); committed || id != "" {
				t.Errorf("other shipment: committed=%v id=%s", committed, id)
			}

			if sl := stockOf(t, s, cust, "S", "AMS1"); sl.OnHand != 7 || sl.Reserved != 0 || sl.Available != 7 {
				t.Errorf("stock = %+v", sl)
			}
			mv := movementsOf(t, s, cust, MovementCommit)
			if len(mv) != 1 || mv[0].Quantity != -3 || mv[0].Reference != "shipment:"+shipment {
				t.Errorf("commit movements = %+v", mv)
			}
			if got, _ := s.GetReservation(ctx, r1.ID); got.Status != final || got.ShipmentID != nil {
				t.Errorf("stale reservation = %+v", got)
			}
			got, _ := s.GetReservation(ctx, r2.ID)
			if got.Status != StatusCommitted || got.ShipmentID == nil || *got.ShipmentID != shipment {
				t.Errorf("active reservation = %+v", got)
			}
			rc := committedEvents(t, s)
			if len(rc) != 1 {
				t.Fatalf("reservation.committed events = %d", len(rc))
			}
			if rc[0].ReservationID != r2.ID || rc[0].OrderID != order || rc[0].ShipmentID != shipment || rc[0].WarehouseCode != "AMS1" {
				t.Errorf("reservation.committed data = %+v", rc[0])
			}
		})
	}
}

func TestShipmentNamingUnknownReservationCommitsActiveOne(t *testing.T) {
	s := testStore(t)
	cust := uuid.NewString()
	seedSKU(t, s, cust, "U")
	receive(t, s, cust, "AMS1", reservation.Line{SKU: "U", Quantity: 4})
	order, shipment := uuid.NewString(), uuid.NewString()
	res := reserveAgain(t, s, cust, order, reservation.Line{SKU: "U", Quantity: 4})

	// the event carries no customer id
	if _, committed, id := ship(t, s, uuid.NewString(), uuid.NewString(), order, "", shipment); !committed || id != res.ID {
		t.Fatalf("ship: committed=%v id=%s", committed, id)
	}
	if sl := stockOf(t, s, cust, "U", "AMS1"); sl.OnHand != 0 || sl.Reserved != 0 {
		t.Errorf("stock = %+v", sl)
	}
	if rc := committedEvents(t, s); len(rc) != 1 || rc[0].ReservationID != res.ID {
		t.Errorf("reservation.committed = %+v", rc)
	}
}

func TestShipmentNamingStaleReservationWithoutActiveOne(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	cust := uuid.NewString()
	seedSKU(t, s, cust, "N")
	receive(t, s, cust, "AMS1", reservation.Line{SKU: "N", Quantity: 5})
	order := uuid.NewString()
	r1 := reserveAgain(t, s, cust, order, reservation.Line{SKU: "N", Quantity: 2})
	expire(t, s, r1.ID)

	ev := uuid.NewString()
	for i := 0; i < 2; i++ {
		if _, committed, id := ship(t, s, ev, r1.ID, order, cust, uuid.NewString()); committed || id != "" {
			t.Errorf("ship: committed=%v id=%s", committed, id)
		}
	}
	// an unknown id for an order without reservations
	if _, committed, id := ship(t, s, uuid.NewString(), uuid.NewString(), uuid.NewString(), cust, uuid.NewString()); committed || id != "" {
		t.Errorf("unknown: committed=%v id=%s", committed, id)
	}

	if sl := stockOf(t, s, cust, "N", "AMS1"); sl.OnHand != 5 || sl.Reserved != 0 {
		t.Errorf("stock = %+v", sl)
	}
	if got, _ := s.GetReservation(ctx, r1.ID); got.Status != StatusExpired {
		t.Errorf("reservation = %+v", got)
	}
	if mv := movementsOf(t, s, cust, MovementCommit); len(mv) != 0 {
		t.Errorf("commit movements = %+v", mv)
	}
	if rc := committedEvents(t, s); len(rc) != 0 {
		t.Errorf("reservation.committed = %+v", rc)
	}
	// the event is recorded, so it is acked and not redelivered
	var n int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM processed_events WHERE event_id = $1`, ev).Scan(&n); err != nil || n != 1 {
		t.Errorf("processed_events rows = %d err=%v", n, err)
	}
}

func TestShipmentNamingStaleReservationNeverCommitsAnotherOrder(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	cust, otherCust := uuid.NewString(), uuid.NewString()
	seedSKU(t, s, cust, "O")
	seedSKU(t, s, otherCust, "O")
	receive(t, s, cust, "AMS1", reservation.Line{SKU: "O", Quantity: 9})
	receive(t, s, otherCust, "AMS1", reservation.Line{SKU: "O", Quantity: 9})
	line := reservation.Line{SKU: "O", Quantity: 2}

	// order A: its reservation expired and was not replaced
	orderA := uuid.NewString()
	stale := reserveAgain(t, s, cust, orderA, line)
	expire(t, s, stale.ID)
	// order B of the same customer and order C of another customer are active
	orderB, orderC := uuid.NewString(), uuid.NewString()
	activeB := reserveAgain(t, s, cust, orderB, line)
	activeC := reserveAgain(t, s, otherCust, orderC, line)

	cases := []struct {
		name                     string
		named, order, customerID string
	}{
		{"own order has no active reservation", stale.ID, orderA, cust},
		{"stale id of order A in an event for order B", stale.ID, orderB, cust},
		{"stale id of order A in an event for another customer's order", stale.ID, orderC, otherCust},
		{"unknown id, order of another customer", uuid.NewString(), orderC, cust},
		{"unknown id, order B, wrong customer", uuid.NewString(), orderB, otherCust},
	}
	for _, c := range cases {
		if dup, committed, id := ship(t, s, uuid.NewString(), c.named, c.order, c.customerID, uuid.NewString()); dup || committed || id != "" {
			t.Errorf("%s: dup=%v committed=%v id=%s", c.name, dup, committed, id)
		}
	}

	for _, r := range []Reservation{activeB, activeC} {
		got, err := s.GetReservation(ctx, r.ID)
		if err != nil || got.Status != StatusActive || got.ShipmentID != nil || !got.UpdatedAt.Equal(r.UpdatedAt) {
			t.Errorf("reservation of order %s was touched: %+v err=%v", r.OrderID, got, err)
		}
	}
	for _, c := range []string{cust, otherCust} {
		if sl := stockOf(t, s, c, "O", "AMS1"); sl.OnHand != 9 || sl.Reserved != 2 {
			t.Errorf("stock of %s = %+v", c, sl)
		}
		if mv := movementsOf(t, s, c, MovementCommit); len(mv) != 0 {
			t.Errorf("commit movements of %s = %+v", c, mv)
		}
	}
	if rc := committedEvents(t, s); len(rc) != 0 {
		t.Errorf("reservation.committed = %+v", rc)
	}

	// the right event for order B still commits it
	shipment := uuid.NewString()
	if _, committed, id := ship(t, s, uuid.NewString(), uuid.NewString(), orderB, cust, shipment); !committed || id != activeB.ID {
		t.Errorf("order B: committed=%v id=%s", committed, id)
	}
	if got, _ := s.GetReservation(ctx, activeC.ID); got.Status != StatusActive {
		t.Errorf("order C reservation = %+v", got)
	}
}

func TestConcurrentShipmentsNamingStaleReservationCommitOnce(t *testing.T) {
	s := testStore(t)
	cust := uuid.NewString()
	seedSKU(t, s, cust, "P")
	receive(t, s, cust, "AMS1", reservation.Line{SKU: "P", Quantity: 6})
	order, shipment := uuid.NewString(), uuid.NewString()
	line := reservation.Line{SKU: "P", Quantity: 2}
	r1 := reserveAgain(t, s, cust, order, line)
	expire(t, s, r1.ID)
	r2 := reserveAgain(t, s, cust, order, line)

	ctx := context.Background()
	var wg sync.WaitGroup
	var mu sync.Mutex
	commits := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ev := uuid.NewString()
			var committed bool
			_, err := s.ProcessOnce(ctx, ev, events.TypeShipmentCreated, func(tx pgx.Tx) error {
				if _, err := s.CommitTx(ctx, tx, r1.ID, shipment, ev); !errors.Is(err, ErrNotFound) {
					return errors.Join(errors.New("stale reservation was committable"), err)
				}
				var err error
				_, committed, err = s.CommitActiveForOrderTx(ctx, tx, r1.ID, order, cust, shipment, ev)
				return err
			})
			if err != nil {
				t.Errorf("ship: %v", err)
				return
			}
			if committed {
				mu.Lock()
				commits++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if commits != 1 {
		t.Errorf("commits = %d", commits)
	}
	if sl := stockOf(t, s, cust, "P", "AMS1"); sl.OnHand != 4 || sl.Reserved != 0 {
		t.Errorf("stock = %+v", sl)
	}
	if rc := committedEvents(t, s); len(rc) != 1 || rc[0].ReservationID != r2.ID {
		t.Errorf("reservation.committed = %+v", rc)
	}
}

func TestCommitReleasedReservationFails(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	cust := uuid.NewString()
	seedSKU(t, s, cust, "X")
	receive(t, s, cust, "AMS1", reservation.Line{SKU: "X", Quantity: 2})
	res, _, err := s.Reserve(ctx, ReserveInput{OrderID: uuid.NewString(), CustomerID: cust, Lines: []reservation.Line{{SKU: "X", Quantity: 2}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Release(ctx, res.ID); err != nil {
		t.Fatal(err)
	}
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		_, err := s.CommitTx(ctx, tx, res.ID, uuid.NewString(), "")
		return err
	})
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("expected ErrNotFound, got %v", err)
	}
	if sl := stockOf(t, s, cust, "X", "AMS1"); sl.OnHand != 2 || sl.Reserved != 0 {
		t.Errorf("stock = %+v", sl)
	}
}

func TestExpireDue(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	cust := uuid.NewString()
	seedSKU(t, s, cust, "E")
	receive(t, s, cust, "LEJ1", reservation.Line{SKU: "E", Quantity: 6})
	stale, _, err := s.Reserve(ctx, ReserveInput{OrderID: uuid.NewString(), CustomerID: cust, Lines: []reservation.Line{{SKU: "E", Quantity: 2}}})
	if err != nil {
		t.Fatal(err)
	}
	fresh, _, err := s.Reserve(ctx, ReserveInput{OrderID: uuid.NewString(), CustomerID: cust, Lines: []reservation.Line{{SKU: "E", Quantity: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE reservations SET expires_at = now() - interval '5 minutes' WHERE id = $1`, stale.ID); err != nil {
		t.Fatal(err)
	}

	n, err := s.ExpireDue(ctx, time.Now(), 100)
	if err != nil || n != 1 {
		t.Fatalf("expired %d err=%v", n, err)
	}
	if n, _ := s.ExpireDue(ctx, time.Now(), 100); n != 0 {
		t.Errorf("second sweep expired %d", n)
	}
	if got, _ := s.GetReservation(ctx, stale.ID); got.Status != StatusExpired {
		t.Errorf("stale status = %q", got.Status)
	}
	if got, _ := s.GetReservation(ctx, fresh.ID); got.Status != StatusActive {
		t.Errorf("fresh status = %q", got.Status)
	}
	if sl := stockOf(t, s, cust, "E", "LEJ1"); sl.Reserved != 1 || sl.OnHand != 6 {
		t.Errorf("stock = %+v", sl)
	}
	out := outboxTypes(t, s)
	if len(out[events.TypeReservationExpired]) != 1 {
		t.Fatalf("reservation.expired events = %d", len(out[events.TypeReservationExpired]))
	}
	var d events.ReservationExpiredData
	json.Unmarshal(out[events.TypeReservationExpired][0], &d) //nolint:errcheck
	if d.ReservationID != stale.ID || d.OrderID != stale.OrderID {
		t.Errorf("data = %+v", d)
	}
}

func TestLowStockScanAlertsOncePerEpisode(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	cust := uuid.NewString()
	seedSKU(t, s, cust, "L")
	receive(t, s, cust, "AMS1", reservation.Line{SKU: "L", Quantity: 10})
	if n, _ := s.ScanLowStock(ctx, 100); n != 0 {
		t.Errorf("healthy stock scanned as low: %d", n)
	}

	// raising the reorder point is only noticed by the scan
	if _, err := s.SetReorderPoint(ctx, cust, "L", 20); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ScanLowStock(ctx, 100); err != nil || n != 1 {
		t.Fatalf("scan: n=%d err=%v", n, err)
	}
	if n, _ := s.ScanLowStock(ctx, 100); n != 0 {
		t.Errorf("second scan alerted again: %d", n)
	}
	if got := len(outboxTypes(t, s)[events.TypeStockLow]); got != 1 {
		t.Fatalf("stock.low events = %d", got)
	}

	// restocking above the reorder point re-arms the alert
	receive(t, s, cust, "AMS1", reservation.Line{SKU: "L", Quantity: 30})
	if _, err := s.Adjust(ctx, AdjustInput{CustomerID: cust, WarehouseCode: "AMS1", SKU: "L", Delta: -25, Reason: "recount"}); err != nil {
		t.Fatal(err)
	}
	if got := len(outboxTypes(t, s)[events.TypeStockLow]); got != 2 {
		t.Errorf("stock.low events after second dip = %d", got)
	}
}

func TestDrainOutbox(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		for i := 0; i < 3; i++ {
			if err := enqueue(ctx, tx, events.TypeReservationExpired, events.ReservationExpiredData{ReservationID: uuid.NewString(), OrderID: uuid.NewString()}, ""); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// broker down on the second message: the first stays published
	calls := 0
	n, err := s.DrainOutbox(ctx, 10, func(context.Context, OutboxMessage) error {
		calls++
		if calls == 2 {
			return errors.New("broker down")
		}
		return nil
	})
	if err == nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}

	var got []OutboxMessage
	n, err = s.DrainOutbox(ctx, 10, func(_ context.Context, m OutboxMessage) error {
		got = append(got, m)
		return nil
	})
	if err != nil || n != 2 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	for _, m := range got {
		env, err := events.Decode(m.Payload)
		if err != nil || env.ID != m.ID || env.Type != m.Type {
			t.Errorf("message %+v does not match its payload: %v", m, err)
		}
	}
	if n, _ := s.DrainOutbox(ctx, 10, func(context.Context, OutboxMessage) error { return nil }); n != 0 {
		t.Errorf("outbox not empty: %d", n)
	}
	if n, err := s.PruneOutbox(ctx, 7*24*time.Hour); err != nil || n != 0 {
		t.Errorf("prune removed fresh rows: n=%d err=%v", n, err)
	}
	if n, err := s.PruneOutbox(ctx, 0); err != nil || n != 3 {
		t.Errorf("prune: n=%d err=%v", n, err)
	}
}
