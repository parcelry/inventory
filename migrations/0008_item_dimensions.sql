ALTER TABLE items
    ADD COLUMN length_mm integer NOT NULL DEFAULT 0,
    ADD COLUMN width_mm  integer NOT NULL DEFAULT 0,
    ADD COLUMN height_mm integer NOT NULL DEFAULT 0;
