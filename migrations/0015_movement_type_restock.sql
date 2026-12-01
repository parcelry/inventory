-- 'restock' puts committed stock back on hand when the shipment is voided
-- before the carrier picks it up.
ALTER TABLE stock_movements DROP CONSTRAINT stock_movements_movement_type_check;
ALTER TABLE stock_movements ADD CONSTRAINT stock_movements_movement_type_check
    CHECK (movement_type IN ('receipt', 'adjustment', 'reserve', 'release', 'commit', 'restock'));
