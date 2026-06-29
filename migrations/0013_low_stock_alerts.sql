-- Set when stock.low has been emitted for the row; cleared once available is
-- back above the reorder point.
ALTER TABLE stock_levels ADD COLUMN low_alerted_at timestamptz;
