package store

import (
	"context"

	"github.com/jackc/pgx/v5"
)

const skuColumns = `id, customer_id, item_code, product_id, name, weight_grams,
	length_mm, width_mm, height_mm, active, reorder_point, created_at, updated_at`

func scanSKU(row pgx.CollectableRow) (SKU, error) {
	var s SKU
	err := row.Scan(&s.ID, &s.CustomerID, &s.SKU, &s.ProductID, &s.Name, &s.WeightGrams,
		&s.LengthMM, &s.WidthMM, &s.HeightMM, &s.Active, &s.ReorderPoint, &s.CreatedAt, &s.UpdatedAt)
	s.CreatedAt, s.UpdatedAt = s.CreatedAt.UTC(), s.UpdatedAt.UTC()
	return s, err
}

func (s *Store) ListWarehouses(ctx context.Context) ([]Warehouse, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id, code, name, city, country, active FROM warehouses ORDER BY code`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Warehouse, error) {
		var w Warehouse
		err := r.Scan(&w.ID, &w.Code, &w.Name, &w.City, &w.Country, &w.Active)
		return w, err
	})
}

// ListSKUs lists SKUs, optionally restricted to one customer.
func (s *Store) ListSKUs(ctx context.Context, customerID string, page Page) ([]SKU, int, error) {
	limit, offset := page.clamp()
	var total int
	err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM items WHERE ($1 = '' OR customer_id = NULLIF($1, '')::uuid)`,
		customerID).Scan(&total)
	if err != nil {
		return nil, 0, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+skuColumns+`
		FROM items
		WHERE ($1 = '' OR customer_id = NULLIF($1, '')::uuid)
		ORDER BY item_code, customer_id
		LIMIT $2 OFFSET $3`, customerID, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	items, err := pgx.CollectRows(rows, scanSKU)
	return items, total, err
}

// GetSKU returns one SKU by code. With an empty customerID the code must be
// unique across customers, otherwise ErrAmbiguousSKU is returned.
func (s *Store) GetSKU(ctx context.Context, customerID, sku string) (SKU, error) {
	return getSKU(ctx, s.pool, customerID, sku)
}

func getSKU(ctx context.Context, q querier, customerID, sku string) (SKU, error) {
	rows, err := q.Query(ctx, `
		SELECT `+skuColumns+`
		FROM items
		WHERE item_code = $2 AND ($1 = '' OR customer_id = NULLIF($1, '')::uuid)
		ORDER BY customer_id
		LIMIT 2`, customerID, sku)
	if err != nil {
		return SKU{}, err
	}
	found, err := pgx.CollectRows(rows, scanSKU)
	if err != nil {
		return SKU{}, err
	}
	switch len(found) {
	case 0:
		return SKU{}, ErrNotFound
	case 1:
		return found[0], nil
	}
	return SKU{}, ErrAmbiguousSKU
}

// SetReorderPoint updates the reorder point of one SKU.
func (s *Store) SetReorderPoint(ctx context.Context, customerID, sku string, reorderPoint int) (SKU, error) {
	var out SKU
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		cur, err := getSKU(ctx, tx, customerID, sku)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			UPDATE items SET reorder_point = $2, updated_at = now()
			WHERE id = $1
			RETURNING `+skuColumns, cur.ID, reorderPoint)
		if err != nil {
			return err
		}
		out, err = pgx.CollectExactlyOneRow(rows, scanSKU)
		return err
	})
	return out, err
}

// SKUsByCode returns the customer's SKUs matching the given codes. Unknown
// codes are omitted.
func (s *Store) SKUsByCode(ctx context.Context, customerID string, skus []string) ([]SKU, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+skuColumns+`
		FROM items
		WHERE customer_id = $1 AND item_code = ANY($2::text[])
		ORDER BY item_code`, customerID, skus)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanSKU)
}

// UpsertProduct creates or updates a SKU from a product event. The reorder
// point is owned by this service and is left untouched.
func (s *Store) UpsertProduct(ctx context.Context, tx pgx.Tx, p ProductUpsert) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO items (customer_id, item_code, product_id, name, weight_grams, length_mm, width_mm, height_mm, active)
		VALUES ($1, $2, NULLIF($3, '')::uuid, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (customer_id, item_code) DO UPDATE SET
			product_id   = COALESCE(EXCLUDED.product_id, items.product_id),
			name         = EXCLUDED.name,
			weight_grams = EXCLUDED.weight_grams,
			length_mm    = EXCLUDED.length_mm,
			width_mm     = EXCLUDED.width_mm,
			height_mm    = EXCLUDED.height_mm,
			active       = EXCLUDED.active,
			updated_at   = now()`,
		p.CustomerID, p.SKU, p.ProductID, p.Name, p.WeightGrams, p.LengthMM, p.WidthMM, p.HeightMM, p.Active)
	return err
}
