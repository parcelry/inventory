-- Initial schema, carried over from the monolith's wms tables.

CREATE TABLE warehouses (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    code       text NOT NULL UNIQUE,
    name       text NOT NULL,
    city       text NOT NULL,
    country    char(2) NOT NULL,
    active     boolean NOT NULL DEFAULT true,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE items (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    customer_id   uuid NOT NULL,
    item_code     text NOT NULL,
    product_id    uuid,
    name          text NOT NULL DEFAULT '',
    weight_grams  integer NOT NULL DEFAULT 0,
    active        boolean NOT NULL DEFAULT true,
    reorder_point integer NOT NULL DEFAULT 0 CHECK (reorder_point >= 0),
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now(),
    UNIQUE (customer_id, item_code)
);

CREATE TABLE stock_levels (
    item_id      uuid NOT NULL REFERENCES items (id),
    warehouse_id uuid NOT NULL REFERENCES warehouses (id),
    on_hand      integer NOT NULL DEFAULT 0 CHECK (on_hand >= 0),
    reserved     integer NOT NULL DEFAULT 0 CHECK (reserved >= 0),
    updated_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (item_id, warehouse_id),
    CONSTRAINT stock_levels_reserved_le_on_hand CHECK (reserved <= on_hand)
);
