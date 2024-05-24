package store

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/parcelry/inventory/internal/reservation"
)

// Hold is stock held for one order line in one warehouse.
type Hold struct {
	ID            string `json:"id"`
	OrderID       string `json:"order_id"`
	SKU           string `json:"sku"`
	WarehouseCode string `json:"warehouse_code"`
	Quantity      int    `json:"quantity"`
	State         string `json:"state"`
}

type HoldInput struct {
	OrderID    string
	CustomerID string
	Lines      []reservation.Line
	// Split allows lines to be held in different warehouses.
	Split bool
}

// HoldStock holds each line in the first warehouse (by code) that has enough
// available. Without Split every line must come from the same warehouse.
func (s *Store) HoldStock(ctx context.Context, in HoldInput) ([]Hold, error) {
	var out []Hold
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		skus := make([]string, len(in.Lines))
		for i, l := range in.Lines {
			skus[i] = l.SKU
		}
		ids, err := itemIDs(ctx, tx, in.CustomerID, skus)
		if err != nil {
			return err
		}
		chosen := ""
		for _, l := range in.Lines {
			itemID, ok := ids[l.SKU]
			if !ok {
				return &UnknownSKUError{SKU: l.SKU}
			}
			var whID, whCode string
			err := tx.QueryRow(ctx, `
				SELECT w.id, w.code
				FROM stock_levels sl JOIN warehouses w ON w.id = sl.warehouse_id
				WHERE sl.item_id = $1 AND sl.on_hand - sl.reserved >= $2
				  AND ($3 = '' OR w.code = $3)
				ORDER BY w.code
				LIMIT 1
				FOR UPDATE OF sl`, itemID, l.Quantity, chosen).Scan(&whID, &whCode)
			if isNoRows(err) {
				return &InsufficientStockError{Details: []reservation.Shortfall{{SKU: l.SKU, Requested: l.Quantity}}}
			}
			if err != nil {
				return err
			}
			if !in.Split {
				chosen = whCode
			}
			if _, err := tx.Exec(ctx, `
				UPDATE stock_levels SET reserved = reserved + $3, updated_at = now()
				WHERE item_id = $1 AND warehouse_id = $2`, itemID, whID, l.Quantity); err != nil {
				return err
			}
			h := Hold{OrderID: in.OrderID, SKU: l.SKU, WarehouseCode: whCode, Quantity: l.Quantity, State: "held"}
			err = tx.QueryRow(ctx, `
				INSERT INTO stock_holds (order_id, customer_id, item_id, warehouse_id, quantity)
				VALUES ($1, $2, $3, $4, $5)
				RETURNING id`, in.OrderID, in.CustomerID, itemID, whID, l.Quantity).Scan(&h.ID)
			if err != nil {
				return err
			}
			if _, err := insertMovement(ctx, tx, itemID, whID, "hold", -l.Quantity, "order:"+in.OrderID, ""); err != nil {
				return err
			}
			out = append(out, h)
		}
		return nil
	})
	return out, err
}

// ReleaseHolds gives back everything still held for an order.
func (s *Store) ReleaseHolds(ctx context.Context, orderID string) error {
	return s.inTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			UPDATE stock_holds SET state = 'released', updated_at = now()
			WHERE order_id = $1 AND state = 'held'
			RETURNING item_id, warehouse_id, quantity`, orderID)
		if err != nil {
			return err
		}
		type held struct {
			item, wh string
			qty      int
		}
		holds, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (held, error) {
			var h held
			err := r.Scan(&h.item, &h.wh, &h.qty)
			return h, err
		})
		if err != nil {
			return err
		}
		for _, h := range holds {
			if _, err := tx.Exec(ctx, `
				UPDATE stock_levels SET reserved = reserved - $3, updated_at = now()
				WHERE item_id = $1 AND warehouse_id = $2`, h.item, h.wh, h.qty); err != nil {
				return err
			}
			if _, err := insertMovement(ctx, tx, h.item, h.wh, "unhold", h.qty, "order:"+orderID, ""); err != nil {
				return err
			}
		}
		return nil
	})
}
