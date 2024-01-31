CREATE TABLE receipts (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    customer_id  uuid NOT NULL,
    warehouse_id uuid NOT NULL REFERENCES warehouses (id),
    reference    text NOT NULL DEFAULT '',
    created_by   text NOT NULL DEFAULT '',
    created_at   timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE receipt_lines (
    receipt_id uuid NOT NULL REFERENCES receipts (id) ON DELETE CASCADE,
    item_id    uuid NOT NULL REFERENCES items (id),
    quantity   integer NOT NULL CHECK (quantity > 0),
    PRIMARY KEY (receipt_id, item_id)
);

CREATE INDEX receipts_customer_idx ON receipts (customer_id, created_at DESC);
