package store

import (
	"context"
	"fmt"
	"sort"

	"github.com/jackc/pgx/v5"

	"github.com/parcelry/inventory/internal/events"
	"github.com/parcelry/inventory/internal/reservation"
)

func (s *Store) ListStock(ctx context.Context, f StockFilter) ([]StockLevel, int, error) {
	limit, offset := f.clamp()
	const where = `
		FROM stock_levels sl
		JOIN items i ON i.id = sl.item_id
		JOIN warehouses w ON w.id = sl.warehouse_id
		WHERE ($1 = '' OR i.customer_id = NULLIF($1, '')::uuid)
		  AND ($2 = '' OR i.item_code = $2)
		  AND ($3 = '' OR w.code = $3)`
	var total int
	if err := s.pool.QueryRow(ctx, `SELECT count(*)`+where, f.CustomerID, f.SKU, f.Warehouse).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT i.customer_id, i.item_code, w.code, sl.on_hand, sl.reserved, sl.on_hand - sl.reserved, i.reorder_point`+
		where+`
		ORDER BY i.item_code, w.code, i.customer_id
		LIMIT $4 OFFSET $5`, f.CustomerID, f.SKU, f.Warehouse, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	items, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (StockLevel, error) {
		var l StockLevel
		err := r.Scan(&l.CustomerID, &l.SKU, &l.WarehouseCode, &l.OnHand, &l.Reserved, &l.Available, &l.ReorderPoint)
		return l, err
	})
	return items, total, err
}

// Availability sums available stock across warehouses for each requested SKU.
// Unknown SKUs are reported with 0.
func (s *Store) Availability(ctx context.Context, customerID string, skus []string) ([]Availability, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT i.item_code, COALESCE(sum(sl.on_hand - sl.reserved), 0)::int
		FROM items i
		LEFT JOIN stock_levels sl ON sl.item_id = i.id
		LEFT JOIN warehouses w ON w.id = sl.warehouse_id
		WHERE i.customer_id = $1 AND i.item_code = ANY($2::text[]) AND COALESCE(w.active, true)
		GROUP BY i.item_code`, customerID, skus)
	if err != nil {
		return nil, err
	}
	found := map[string]int{}
	var code string
	var n int
	if _, err := pgx.ForEachRow(rows, []any{&code, &n}, func() error {
		found[code] = n
		return nil
	}); err != nil {
		return nil, err
	}
	out := make([]Availability, 0, len(skus))
	seen := map[string]bool{}
	for _, sku := range skus {
		if seen[sku] {
			continue
		}
		seen[sku] = true
		out = append(out, Availability{SKU: sku, Available: found[sku]})
	}
	return out, nil
}

func warehouseID(ctx context.Context, q querier, code string) (string, error) {
	var id string
	err := q.QueryRow(ctx, `SELECT id FROM warehouses WHERE code = $1`, code).Scan(&id)
	if isNoRows(err) {
		return "", ErrUnknownWarehouse
	}
	return id, err
}

// itemIDs resolves SKU codes to item ids for one customer.
func itemIDs(ctx context.Context, q querier, customerID string, skus []string) (map[string]string, error) {
	rows, err := q.Query(ctx,
		`SELECT item_code, id FROM items WHERE customer_id = $1 AND item_code = ANY($2::text[])`,
		customerID, skus)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	var code, id string
	_, err = pgx.ForEachRow(rows, []any{&code, &id}, func() error {
		out[code] = id
		return nil
	})
	return out, err
}

func insertMovement(ctx context.Context, tx pgx.Tx, itemID, whID, typ string, qty int, reference, reason string) (string, error) {
	var id string
	err := tx.QueryRow(ctx, `
		INSERT INTO stock_movements (item_id, warehouse_id, movement_type, quantity, reference, reason)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING id`, itemID, whID, typ, qty, reference, reason).Scan(&id)
	return id, err
}

// CreateReceipt books received goods into a warehouse.
func (s *Store) CreateReceipt(ctx context.Context, in ReceiptInput) (Receipt, error) {
	lines := reservation.Merge(in.Lines)
	var out Receipt
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		whID, err := warehouseID(ctx, tx, in.WarehouseCode)
		if err != nil {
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
		for _, l := range lines {
			if _, ok := ids[l.SKU]; !ok {
				return &UnknownSKUError{SKU: l.SKU}
			}
		}

		out = Receipt{
			CustomerID:    in.CustomerID,
			WarehouseCode: in.WarehouseCode,
			Reference:     in.Reference,
			CreatedBy:     in.CreatedBy,
			Lines:         lines,
		}
		err = tx.QueryRow(ctx, `
			INSERT INTO receipts (customer_id, warehouse_id, reference, created_by)
			VALUES ($1, $2, $3, $4)
			RETURNING id, created_at`, in.CustomerID, whID, in.Reference, in.CreatedBy).Scan(&out.ID, &out.CreatedAt)
		if err != nil {
			return err
		}
		out.CreatedAt = out.CreatedAt.UTC()

		// Touch stock rows in item id order, the same order reservations lock
		// them in.
		byItem := append([]reservation.Line(nil), lines...)
		sort.Slice(byItem, func(a, b int) bool { return ids[byItem[a].SKU] < ids[byItem[b].SKU] })
		for _, l := range byItem {
			itemID := ids[l.SKU]
			if _, err := tx.Exec(ctx,
				`INSERT INTO receipt_lines (receipt_id, item_id, quantity) VALUES ($1, $2, $3)`,
				out.ID, itemID, l.Quantity); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO stock_levels (item_id, warehouse_id, on_hand)
				VALUES ($1, $2, $3)
				ON CONFLICT (item_id, warehouse_id)
				DO UPDATE SET on_hand = stock_levels.on_hand + EXCLUDED.on_hand, updated_at = now()`,
				itemID, whID, l.Quantity); err != nil {
				return err
			}
			if _, err := insertMovement(ctx, tx, itemID, whID, MovementReceipt, l.Quantity, in.Reference, ""); err != nil {
				return err
			}
			if err := refreshLowStock(ctx, tx, itemID, whID); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

// Adjust applies a signed correction to on-hand stock. It fails with
// ErrNegativeStock if available stock would drop below zero.
func (s *Store) Adjust(ctx context.Context, in AdjustInput) (Adjustment, error) {
	out := Adjustment{
		CustomerID:    in.CustomerID,
		SKU:           in.SKU,
		WarehouseCode: in.WarehouseCode,
		Delta:         in.Delta,
		Reason:        in.Reason,
	}
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		whID, err := warehouseID(ctx, tx, in.WarehouseCode)
		if err != nil {
			return err
		}
		ids, err := itemIDs(ctx, tx, in.CustomerID, []string{in.SKU})
		if err != nil {
			return err
		}
		itemID, ok := ids[in.SKU]
		if !ok {
			return &UnknownSKUError{SKU: in.SKU}
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO stock_levels (item_id, warehouse_id) VALUES ($1, $2)
			ON CONFLICT (item_id, warehouse_id) DO NOTHING`, itemID, whID); err != nil {
			return err
		}
		var onHand, reserved int
		err = tx.QueryRow(ctx, `
			SELECT on_hand, reserved FROM stock_levels
			WHERE item_id = $1 AND warehouse_id = $2
			FOR UPDATE`, itemID, whID).Scan(&onHand, &reserved)
		if err != nil {
			return err
		}
		if onHand+in.Delta-reserved < 0 {
			return ErrNegativeStock
		}
		onHand += in.Delta
		if _, err := tx.Exec(ctx, `
			UPDATE stock_levels SET on_hand = $3, updated_at = now()
			WHERE item_id = $1 AND warehouse_id = $2`, itemID, whID, onHand); err != nil {
			return err
		}
		out.MovementID, err = insertMovement(ctx, tx, itemID, whID, MovementAdjustment, in.Delta, "", in.Reason)
		if err != nil {
			return err
		}
		out.OnHand, out.Reserved, out.Available = onHand, reserved, onHand-reserved
		return refreshLowStock(ctx, tx, itemID, whID)
	})
	return out, err
}

func (s *Store) ListMovements(ctx context.Context, f MovementFilter) ([]Movement, int, error) {
	limit, offset := f.clamp()
	const where = `
		FROM stock_movements m
		JOIN items i ON i.id = m.item_id
		JOIN warehouses w ON w.id = m.warehouse_id
		WHERE ($1 = '' OR i.customer_id = NULLIF($1, '')::uuid)
		  AND ($2 = '' OR i.item_code = $2)
		  AND ($3 = '' OR w.code = $3)`
	var total int
	if err := s.pool.QueryRow(ctx, `SELECT count(*)`+where, f.CustomerID, f.SKU, f.Warehouse).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT m.id, i.customer_id, i.item_code, w.code, m.movement_type, m.quantity, m.reference, m.reason, m.created_at`+
		where+`
		ORDER BY m.created_at DESC, m.id
		LIMIT $4 OFFSET $5`, f.CustomerID, f.SKU, f.Warehouse, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	items, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Movement, error) {
		var m Movement
		err := r.Scan(&m.ID, &m.CustomerID, &m.SKU, &m.WarehouseCode, &m.Type, &m.Quantity, &m.Reference, &m.Reason, &m.CreatedAt)
		m.CreatedAt = m.CreatedAt.UTC()
		return m, err
	})
	return items, total, err
}

// refreshLowStock emits stock.low when a stock row is at or below its reorder
// point and has not been alerted yet, and re-arms the alert once the row is
// back above it. The caller must hold the row lock.
func refreshLowStock(ctx context.Context, tx pgx.Tx, itemID, whID string) error {
	var d events.StockLowData
	var alerted bool
	err := tx.QueryRow(ctx, `
		SELECT i.customer_id, i.item_code, w.code, sl.on_hand - sl.reserved, i.reorder_point, sl.low_alerted_at IS NOT NULL
		FROM stock_levels sl
		JOIN items i ON i.id = sl.item_id
		JOIN warehouses w ON w.id = sl.warehouse_id
		WHERE sl.item_id = $1 AND sl.warehouse_id = $2`, itemID, whID).
		Scan(&d.CustomerID, &d.SKU, &d.WarehouseCode, &d.Available, &d.ReorderPoint, &alerted)
	if err != nil {
		return fmt.Errorf("low stock check: %w", err)
	}
	low := d.Available <= d.ReorderPoint
	switch {
	case low && !alerted:
		if err := enqueue(ctx, tx, events.TypeStockLow, d, ""); err != nil {
			return err
		}
		_, err = tx.Exec(ctx,
			`UPDATE stock_levels SET low_alerted_at = now() WHERE item_id = $1 AND warehouse_id = $2`, itemID, whID)
	case !low && alerted:
		_, err = tx.Exec(ctx,
			`UPDATE stock_levels SET low_alerted_at = NULL WHERE item_id = $1 AND warehouse_id = $2`, itemID, whID)
	}
	return err
}

// ScanLowStock catches rows whose alert state is stale, e.g. after a reorder
// point change. It returns the number of rows it touched.
func (s *Store) ScanLowStock(ctx context.Context, batch int) (int, error) {
	n := 0
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT sl.item_id, sl.warehouse_id
			FROM stock_levels sl
			JOIN items i ON i.id = sl.item_id
			WHERE i.active
			  AND ((sl.on_hand - sl.reserved <= i.reorder_point) <> (sl.low_alerted_at IS NOT NULL))
			ORDER BY sl.item_id, sl.warehouse_id
			LIMIT $1
			FOR UPDATE OF sl SKIP LOCKED`, batch)
		if err != nil {
			return err
		}
		type key struct{ item, wh string }
		keys, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (key, error) {
			var k key
			err := r.Scan(&k.item, &k.wh)
			return k, err
		})
		if err != nil {
			return err
		}
		for _, k := range keys {
			if err := refreshLowStock(ctx, tx, k.item, k.wh); err != nil {
				return err
			}
			n++
		}
		return nil
	})
	return n, err
}
