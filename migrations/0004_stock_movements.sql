CREATE TABLE stock_movements (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    item_id      uuid NOT NULL REFERENCES items (id),
    warehouse_id uuid NOT NULL REFERENCES warehouses (id),
    kind         text NOT NULL CHECK (kind IN ('receipt', 'adjustment', 'hold', 'unhold', 'ship')),
    quantity     integer NOT NULL,
    reference    text NOT NULL DEFAULT '',
    reason       text NOT NULL DEFAULT '',
    created_at   timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX stock_movements_item_idx ON stock_movements (item_id, created_at DESC);
