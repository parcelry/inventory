-- At most one live reservation per order.
DROP INDEX reservations_order_idx;
CREATE UNIQUE INDEX reservations_live_order_idx ON reservations (order_id)
    WHERE status IN ('active', 'committed');
CREATE INDEX reservations_order_idx ON reservations (order_id, created_at DESC);
