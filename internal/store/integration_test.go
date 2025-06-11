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
