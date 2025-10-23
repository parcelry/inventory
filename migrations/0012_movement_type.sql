-- 0004 named the column "kind" and used the old hold/unhold/ship vocabulary.
-- Bring the ledger in line with reservations.
ALTER TABLE stock_movements DROP CONSTRAINT stock_movements_kind_check;
ALTER TABLE stock_movements RENAME COLUMN kind TO movement_type;

UPDATE stock_movements SET movement_type = 'reserve' WHERE movement_type = 'hold';
UPDATE stock_movements SET movement_type = 'release' WHERE movement_type = 'unhold';
UPDATE stock_movements SET movement_type = 'commit'  WHERE movement_type = 'ship';

ALTER TABLE stock_movements ADD CONSTRAINT stock_movements_movement_type_check
    CHECK (movement_type IN ('receipt', 'adjustment', 'reserve', 'release', 'commit'));
