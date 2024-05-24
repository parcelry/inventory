-- One hold row per order line. An order can hold stock in several warehouses.
CREATE TABLE stock_holds (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    order_id     uuid NOT NULL,
    customer_id  uuid NOT NULL,
    item_id      uuid NOT NULL REFERENCES items (id),
    warehouse_id uuid NOT NULL REFERENCES warehouses (id),
    quantity     integer NOT NULL CHECK (quantity > 0),
    state        text NOT NULL DEFAULT 'held' CHECK (state IN ('held', 'released', 'shipped')),
    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX stock_holds_order_idx ON stock_holds (order_id);
