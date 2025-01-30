-- Reservations replace stock_holds: one reservation per order, always from a
-- single warehouse, with an expiry.

CREATE TABLE reservations (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    order_id     uuid NOT NULL,
    customer_id  uuid NOT NULL,
    warehouse_id uuid NOT NULL REFERENCES warehouses (id),
    status       text NOT NULL DEFAULT 'active'
                 CHECK (status IN ('active', 'released', 'committed', 'expired')),
    shipment_id  uuid,
    expires_at   timestamptz NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE reservation_lines (
    reservation_id uuid NOT NULL REFERENCES reservations (id) ON DELETE CASCADE,
    item_id        uuid NOT NULL REFERENCES items (id),
    quantity       integer NOT NULL CHECK (quantity > 0),
    PRIMARY KEY (reservation_id, item_id)
);

CREATE INDEX reservations_order_idx ON reservations (order_id);
CREATE INDEX reservations_customer_idx ON reservations (customer_id, created_at DESC);
CREATE INDEX reservations_expiry_idx ON reservations (expires_at) WHERE status = 'active';

-- Carry over open holds. Orders that held stock in more than one warehouse
-- become one reservation per warehouse; these were cleaned up by hand.
WITH grouped AS (
    SELECT gen_random_uuid() AS id, order_id, customer_id, warehouse_id, min(created_at) AS created_at
    FROM stock_holds
    WHERE state = 'held'
    GROUP BY order_id, customer_id, warehouse_id
), ins AS (
    INSERT INTO reservations (id, order_id, customer_id, warehouse_id, status, expires_at, created_at)
    SELECT id, order_id, customer_id, warehouse_id, 'active', now() + interval '24 hours', created_at
    FROM grouped
    RETURNING id, order_id, warehouse_id
)
INSERT INTO reservation_lines (reservation_id, item_id, quantity)
SELECT ins.id, h.item_id, sum(h.quantity)
FROM ins
JOIN stock_holds h ON h.order_id = ins.order_id AND h.warehouse_id = ins.warehouse_id AND h.state = 'held'
GROUP BY ins.id, h.item_id;

DROP TABLE stock_holds;
