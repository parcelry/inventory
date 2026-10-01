CREATE INDEX stock_movements_warehouse_idx ON stock_movements (warehouse_id, created_at DESC);
CREATE INDEX processed_events_processed_at_idx ON processed_events (processed_at);
