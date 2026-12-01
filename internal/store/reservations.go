package store

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/parcelry/inventory/internal/events"
	"github.com/parcelry/inventory/internal/reservation"
)

const reservationColumns = `r.id, r.order_id, r.customer_id, r.warehouse_id, w.code, r.status,
	r.shipment_id, r.expires_at, r.created_at, r.updated_at`

func scanReservation(row pgx.CollectableRow) (Reservation, error) {
	var r Reservation
	err := row.Scan(&r.ID, &r.OrderID, &r.CustomerID, &r.warehouseID, &r.WarehouseCode, &r.Status,
		&r.ShipmentID, &r.ExpiresAt, &r.CreatedAt, &r.UpdatedAt)
	r.ReservationID = r.ID
	r.ExpiresAt, r.CreatedAt, r.UpdatedAt = r.ExpiresAt.UTC(), r.CreatedAt.UTC(), r.UpdatedAt.UTC()
	return r, err
}

type resLine struct {
	itemID string
	sku    string
	qty    int
}

// loadLines returns the lines of a reservation ordered by item id, which is
// the order stock rows are locked in everywhere.
func loadLines(ctx context.Context, q querier, reservationID string) ([]resLine, error) {
	rows, err := q.Query(ctx, `
		SELECT rl.item_id, i.item_code, rl.quantity
		FROM reservation_lines rl
		JOIN items i ON i.id = rl.item_id
		WHERE rl.reservation_id = $1
		ORDER BY rl.item_id`, reservationID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (resLine, error) {
		var l resLine
		err := r.Scan(&l.itemID, &l.sku, &l.qty)
		return l, err
	})
}

func apiLines(lines []resLine) []reservation.Line {
	out := make([]reservation.Line, len(lines))
	for i, l := range lines {
		out[i] = reservation.Line{SKU: l.sku, Quantity: l.qty}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SKU < out[j].SKU })
	return out
}

// getReservation loads a reservation with its lines. With lock it takes a
// row lock on the reservation.
func getReservation(ctx context.Context, q querier, id string, lock bool) (Reservation, []resLine, error) {
	sql := `SELECT ` + reservationColumns + `
		FROM reservations r JOIN warehouses w ON w.id = r.warehouse_id
		WHERE r.id = $1`
	if lock {
		sql += ` FOR UPDATE OF r`
	}
	rows, err := q.Query(ctx, sql, id)
	if err != nil {
		return Reservation{}, nil, err
	}
	res, err := pgx.CollectExactlyOneRow(rows, scanReservation)
	if isNoRows(err) {
		return Reservation{}, nil, ErrNotFound
	}
	if err != nil {
		return Reservation{}, nil, err
	}
	lines, err := loadLines(ctx, q, id)
	if err != nil {
		return Reservation{}, nil, err
	}
	res.Lines = apiLines(lines)
	return res, lines, nil
}

func (s *Store) GetReservation(ctx context.Context, id string) (Reservation, error) {
	res, _, err := getReservation(ctx, s.pool, id, false)
	return res, err
}

// Reserve reserves every line of an order from a single warehouse, or
// nothing. It is idempotent per order: if the order already has an active or
// committed reservation that one is returned with created=false.
func (s *Store) Reserve(ctx context.Context, in ReserveInput) (res Reservation, created bool, err error) {
	lines := reservation.Merge(in.Lines)
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		// Serialise concurrent requests for the same order.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, in.OrderID); err != nil {
			return err
		}
		var existing string
		err := tx.QueryRow(ctx, `
			SELECT id FROM reservations
			WHERE order_id = $1 AND status IN ('active', 'committed')`, in.OrderID).Scan(&existing)
		if err == nil {
			res, _, err = getReservation(ctx, tx, existing, false)
			return err
		}
		if !isNoRows(err) {
			return err
		}

		skus := make([]string, len(lines))
		for i, l := range lines {
			skus[i] = l.SKU
		}
		ids, err := itemIDs(ctx, tx, in.CustomerID, skus)
		if err != nil {
			return err
		}
		skuOf := make(map[string]string, len(ids))
		itemList := make([]string, 0, len(ids))
		for sku, id := range ids {
			skuOf[id] = sku
			itemList = append(itemList, id)
		}

		whIDs := map[string]string{}
		var whCodes []string
		rows, err := tx.Query(ctx, `SELECT id, code FROM warehouses WHERE active ORDER BY code`)
		if err != nil {
			return err
		}
		var whID, whCode string
		if _, err := pgx.ForEachRow(rows, []any{&whID, &whCode}, func() error {
			whIDs[whCode] = whID
			whCodes = append(whCodes, whCode)
			return nil
		}); err != nil {
			return err
		}
		codeOf := make(map[string]string, len(whIDs))
		for code, id := range whIDs {
			codeOf[id] = code
		}

		// Lock every candidate stock row before reading it, so two
		// reservations for the same stock cannot both see it as available.
		available := map[string]map[string]int{}
		rows, err = tx.Query(ctx, `
			SELECT item_id, warehouse_id, on_hand - reserved
			FROM stock_levels
			WHERE item_id = ANY($1::uuid[])
			ORDER BY item_id, warehouse_id
			FOR UPDATE`, itemList)
		if err != nil {
			return err
		}
		var itemID string
		var avail int
		if _, err := pgx.ForEachRow(rows, []any{&itemID, &whID, &avail}, func() error {
			code, ok := codeOf[whID]
			if !ok {
				return nil // inactive warehouse
			}
			if available[code] == nil {
				available[code] = map[string]int{}
			}
			available[code][skuOf[itemID]] = avail
			return nil
		}); err != nil {
			return err
		}

		code, short, ok := reservation.Allocate(lines, whCodes, available, in.PreferredWarehouse)
		if !ok {
			return &InsufficientStockError{Details: short}
		}
		whID = whIDs[code]

		var id string
		err = tx.QueryRow(ctx, `
			INSERT INTO reservations (order_id, customer_id, warehouse_id, status, expires_at)
			VALUES ($1, $2, $3, 'active', now() + make_interval(secs => $4))
			RETURNING id`, in.OrderID, in.CustomerID, whID, s.ttl.Seconds()).Scan(&id)
		if err != nil {
			return err
		}
		for _, l := range lines {
			itemID := ids[l.SKU]
			if _, err := tx.Exec(ctx,
				`INSERT INTO reservation_lines (reservation_id, item_id, quantity) VALUES ($1, $2, $3)`,
				id, itemID, l.Quantity); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				UPDATE stock_levels SET reserved = reserved + $3, updated_at = now()
				WHERE item_id = $1 AND warehouse_id = $2`, itemID, whID, l.Quantity); err != nil {
				return err
			}
			if _, err := insertMovement(ctx, tx, itemID, whID, MovementReserve, -l.Quantity, "order:"+in.OrderID, ""); err != nil {
				return err
			}
		}
		created = true
		res, _, err = getReservation(ctx, tx, id, false)
		return err
	})
	if err != nil {
		return Reservation{}, false, err
	}
	return res, created, nil
}

// Release returns a reservation's stock. Releasing a reservation that is
// already released or expired is a no-op; a committed one gives ErrCommitted
// (committed stock only comes back through RestockVoidedTx).
func (s *Store) Release(ctx context.Context, id string) error {
	return s.inTx(ctx, func(tx pgx.Tx) error {
		_, err := s.ReleaseTx(ctx, tx, id, StatusReleased)
		return err
	})
}

// ReleaseTx releases inside an existing transaction, ending in the given
// final status (released or expired). It reports whether stock was released.
func (s *Store) ReleaseTx(ctx context.Context, tx pgx.Tx, id, final string) (bool, error) {
	res, lines, err := getReservation(ctx, tx, id, true)
	if err != nil {
		return false, err
	}
	switch res.Status {
	case StatusCommitted:
		return false, ErrCommitted
	case StatusReleased, StatusExpired:
		return false, nil
	}
	for _, l := range lines {
		tag, err := tx.Exec(ctx, `
			UPDATE stock_levels SET reserved = reserved - $3, updated_at = now()
			WHERE item_id = $1 AND warehouse_id = $2`, l.itemID, res.warehouseID, l.qty)
		if err != nil {
			return false, err
		}
		if tag.RowsAffected() != 1 {
			return false, fmt.Errorf("release %s: no stock row for %s", id, l.sku)
		}
		if _, err := insertMovement(ctx, tx, l.itemID, res.warehouseID, MovementRelease, l.qty, "order:"+res.OrderID, final); err != nil {
			return false, err
		}
		if err := refreshLowStock(ctx, tx, l.itemID, res.warehouseID); err != nil {
			return false, err
		}
	}
	_, err = tx.Exec(ctx, `UPDATE reservations SET status = $2, updated_at = now() WHERE id = $1`, id, final)
	return err == nil, err
}

// ActiveReservationForOrder returns the id of the order's active
// reservation, or ErrNotFound.
func (s *Store) ActiveReservationForOrder(ctx context.Context, tx pgx.Tx, orderID string) (string, error) {
	var id string
	err := tx.QueryRow(ctx,
		`SELECT id FROM reservations WHERE order_id = $1 AND status = 'active'`, orderID).Scan(&id)
	if isNoRows(err) {
		return "", ErrNotFound
	}
	return id, err
}

// CommitTx turns a reservation into shipped stock: on_hand and reserved both
// drop by the reserved quantities and reservation.committed is queued.
// Committing twice is a no-op. A reservation that was already released or
// expired cannot be committed; ErrNotFound is returned so the caller can
// decide what to do with the shipment.
func (s *Store) CommitTx(ctx context.Context, tx pgx.Tx, id, shipmentID, correlationID string) (committed bool, err error) {
	res, lines, err := getReservation(ctx, tx, id, true)
	if err != nil {
		return false, err
	}
	switch res.Status {
	case StatusCommitted:
		return false, nil
	case StatusReleased, StatusExpired:
		return false, fmt.Errorf("reservation %s is %s: %w", id, res.Status, ErrNotFound)
	}
	for _, l := range lines {
		tag, err := tx.Exec(ctx, `
			UPDATE stock_levels
			SET on_hand = on_hand - $3, reserved = reserved - $3, updated_at = now()
			WHERE item_id = $1 AND warehouse_id = $2`, l.itemID, res.warehouseID, l.qty)
		if err != nil {
			return false, err
		}
		if tag.RowsAffected() != 1 {
			return false, fmt.Errorf("commit %s: no stock row for %s", id, l.sku)
		}
		if _, err := insertMovement(ctx, tx, l.itemID, res.warehouseID, MovementCommit, -l.qty, "shipment:"+shipmentID, ""); err != nil {
			return false, err
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE reservations SET status = 'committed', shipment_id = NULLIF($2, '')::uuid, updated_at = now()
		WHERE id = $1`, id, shipmentID); err != nil {
		return false, err
	}
	err = enqueue(ctx, tx, events.TypeReservationCommitted, events.ReservationCommittedData{
		ReservationID: res.ID,
		OrderID:       res.OrderID,
		ShipmentID:    shipmentID,
		WarehouseCode: res.WarehouseCode,
	}, correlationID)
	if err != nil {
		return false, err
	}
	for _, l := range lines {
		if err := refreshLowStock(ctx, tx, l.itemID, res.warehouseID); err != nil {
			return false, err
		}
	}
	return true, nil
}

// CommitActiveForOrderTx commits the order's active reservation for a
// shipment whose event named another reservation, staleID, that CommitTx
// refused with ErrNotFound: core-api reserves again after an expiry or a
// release, and shipping may still carry the id of the earlier reservation.
//
// It returns the reservation the shipment is committed against. committed is
// false when that reservation was already committed for this shipment by an
// earlier event. ErrNotFound means there is nothing to commit and nothing
// changed: the order has no active reservation, the active reservation
// belongs to another customer than customerID (not checked when customerID
// is empty), or staleID is a reservation of another order.
func (s *Store) CommitActiveForOrderTx(ctx context.Context, tx pgx.Tx, staleID, orderID, customerID, shipmentID, correlationID string) (id string, committed bool, err error) {
	var staleOrder string
	err = tx.QueryRow(ctx, `SELECT order_id::text FROM reservations WHERE id = $1`, staleID).Scan(&staleOrder)
	switch {
	case isNoRows(err):
		// unknown id: the order alone decides
	case err != nil:
		return "", false, err
	case staleOrder != orderID:
		return "", false, fmt.Errorf("reservation %s belongs to order %s, not %s: %w", staleID, staleOrder, orderID, ErrNotFound)
	}

	// At most one reservation per order is active or committed.
	var status, owner string
	var shipment *string
	err = tx.QueryRow(ctx, `
		SELECT id, status, customer_id::text, shipment_id::text FROM reservations
		WHERE order_id = $1 AND status IN ('active', 'committed')`, orderID).Scan(&id, &status, &owner, &shipment)
	if isNoRows(err) {
		return "", false, ErrNotFound
	}
	if err != nil {
		return "", false, err
	}
	if customerID != "" && owner != customerID {
		return "", false, fmt.Errorf("reservation %s of order %s belongs to another customer: %w", id, orderID, ErrNotFound)
	}
	if status == StatusCommitted {
		if shipmentID != "" && shipment != nil && strings.EqualFold(*shipment, shipmentID) {
			return id, false, nil
		}
		return "", false, ErrNotFound
	}
	// CommitTx checks the status again under the row lock.
	committed, err = s.CommitTx(ctx, tx, id, shipmentID, correlationID)
	if err != nil {
		return "", false, err
	}
	return id, committed, nil
}

// RestockVoidedTx reverses the commit of the reservation behind a voided
// shipment: the goods never left the warehouse, so on_hand goes back up by
// the reserved quantities and the reservation ends as released.
//
// The committed reservation is found through the order (or through the
// shipment when the event carries no order id). If it recorded a shipment at
// commit it must be the voided one; a reservation committed without a
// shipment id is matched on the order alone. It reports the reservation that
// was restocked; ok is false, and nothing changes, when there is no such
// committed reservation (still active, already released or expired, already
// restocked, unknown, or committed for another shipment).
func (s *Store) RestockVoidedTx(ctx context.Context, tx pgx.Tx, shipmentID, orderID string) (reservationID string, ok bool, err error) {
	var id string
	if orderID != "" {
		err = tx.QueryRow(ctx,
			`SELECT id FROM reservations WHERE order_id = $1 AND status = 'committed'`, orderID).Scan(&id)
	} else {
		err = tx.QueryRow(ctx,
			`SELECT id FROM reservations WHERE shipment_id = $1 AND status = 'committed' LIMIT 1`, shipmentID).Scan(&id)
	}
	if isNoRows(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	// The status is checked again under the row lock: a concurrent void of
	// the same shipment waits here and then sees the reservation released.
	res, lines, err := getReservation(ctx, tx, id, true)
	if err != nil {
		return "", false, err
	}
	if res.Status != StatusCommitted {
		return "", false, nil
	}
	if res.ShipmentID != nil && *res.ShipmentID != shipmentID {
		return "", false, nil
	}
	reference := "shipment:" + shipmentID
	if res.ShipmentID == nil {
		reference = "order:" + res.OrderID
	}
	for _, l := range lines {
		tag, err := tx.Exec(ctx, `
			UPDATE stock_levels SET on_hand = on_hand + $3, updated_at = now()
			WHERE item_id = $1 AND warehouse_id = $2`, l.itemID, res.warehouseID, l.qty)
		if err != nil {
			return "", false, err
		}
		if tag.RowsAffected() != 1 {
			return "", false, fmt.Errorf("restock %s: no stock row for %s", id, l.sku)
		}
		if _, err := insertMovement(ctx, tx, l.itemID, res.warehouseID, MovementRestock, l.qty, reference, "shipment voided"); err != nil {
			return "", false, err
		}
		if err := refreshLowStock(ctx, tx, l.itemID, res.warehouseID); err != nil {
			return "", false, err
		}
	}
	if _, err := tx.Exec(ctx,
		`UPDATE reservations SET status = $2, updated_at = now() WHERE id = $1`, id, StatusReleased); err != nil {
		return "", false, err
	}
	return id, true, nil
}

// ExpireDue releases active reservations whose expiry has passed and queues
// reservation.expired for each. It returns how many were expired.
func (s *Store) ExpireDue(ctx context.Context, now time.Time, batch int) (int, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id FROM reservations
		WHERE status = 'active' AND expires_at < $1
		ORDER BY expires_at
		LIMIT $2`, now, batch)
	if err != nil {
		return 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range ids {
		err := s.inTx(ctx, func(tx pgx.Tx) error {
			released, err := s.ReleaseTx(ctx, tx, id, StatusExpired)
			if err != nil || !released {
				return err
			}
			var orderID string
			if err := tx.QueryRow(ctx, `SELECT order_id FROM reservations WHERE id = $1`, id).Scan(&orderID); err != nil {
				return err
			}
			n++
			return enqueue(ctx, tx, events.TypeReservationExpired, events.ReservationExpiredData{
				ReservationID: id,
				OrderID:       orderID,
			}, "")
		})
		if err != nil && err != ErrCommitted {
			return n, fmt.Errorf("expire %s: %w", id, err)
		}
	}
	return n, nil
}

func (s *Store) ListReservations(ctx context.Context, f ReservationFilter) ([]Reservation, int, error) {
	limit, offset := f.clamp()
	const where = `
		FROM reservations r
		JOIN warehouses w ON w.id = r.warehouse_id
		WHERE ($1 = '' OR r.customer_id = NULLIF($1, '')::uuid)
		  AND ($2 = '' OR r.status = $2)
		  AND ($3 = '' OR r.order_id = NULLIF($3, '')::uuid)`
	var total int
	if err := s.pool.QueryRow(ctx, `SELECT count(*)`+where, f.CustomerID, f.Status, f.OrderID).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.pool.Query(ctx, `SELECT `+reservationColumns+where+`
		ORDER BY r.created_at DESC, r.id
		LIMIT $4 OFFSET $5`, f.CustomerID, f.Status, f.OrderID, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	items, err := pgx.CollectRows(rows, scanReservation)
	if err != nil {
		return nil, 0, err
	}
	for i := range items {
		lines, err := loadLines(ctx, s.pool, items[i].ID)
		if err != nil {
			return nil, 0, err
		}
		items[i].Lines = apiLines(lines)
	}
	return items, total, nil
}
