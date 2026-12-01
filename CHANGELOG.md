# Changelog

## 2.11.2 – 2026-12-01
- `shipment.created` naming a released, expired or unknown reservation commits the order's active reservation instead of being dropped; `reservation.committed` carries the id that was committed.

## 2.11.1 – 2026-12-01
- Worker consumes `shipment.voided`: a committed reservation whose shipment is voided is restocked (`on_hand` restored, `restock` ledger movement) and ends as `released`.
- New ledger movement type `restock` (migration 0015).

## 2.11.0 – 2026-11-24
- Worker serves `/healthz` and `/readyz` on `WORKER_HEALTH_ADDR`.
- Handler calls are bounded to 30 s so a hung connection cannot stall the queue.
- Image runs as numeric UID 65532.

## 2.10.0 – 2026-10-06
- `GET /v1/movements` accepts `?warehouse=`.
- Index on `stock_movements (warehouse_id, created_at)`.

## 2.9.1 – 2026-08-19
- Receipts lock stock rows in the same order as reservations (deadlock under load).

## 2.9.0 – 2026-07-02
- `stock.low` is sent once per low-stock episode instead of on every scan.
- Low-stock scan picks up reorder point changes.

## 2.8.0 – 2026-05-12
- Failed messages are retried with an attempt header and dead-lettered after 5 deliveries.

## 2.7.0 – 2026-03-17
- `POST /internal/reservations` for an order whose reservation is already committed returns that reservation.
- Published outbox rows and old `processed_events` rows are pruned.

## 2.6.0 – 2026-01-20
- `GET /internal/skus` returns dimensions.
- Request id middleware; `X-Request-Id` is echoed.

## 2.5.0 – 2025-11-04
- Ledger column `kind` renamed to `movement_type`; old hold/unhold/ship values migrated.

## 2.4.0 – 2025-09-09
- Service JWT auth on `/internal`. `X-Internal-Token` keeps working.

## 2.3.0 – 2025-07-15
- One live reservation per order enforced by a unique index.

## 2.2.0 – 2025-05-27
- Events go through a transactional outbox.

## 2.1.0 – 2025-04-08
- `reservation.expired` and the expiry sweeper.
- Reservation TTL is configured in minutes (`RESERVATION_TTL_MINUTES`).

## 2.0.0 – 2025-02-18
- Reservations redesigned: one reservation per order, always from a single
  warehouse, all-or-nothing. Replaces per-line stock holds.
- `GET /v1/stock` replaces `GET /v1/stock-levels` (kept as an alias).
- Envelope v2 for published events.

## 1.4.0 – 2024-11-12
- Item dimensions from product events.

## 1.3.0 – 2024-09-03
- Idempotent consumer (`processed_events`).

## 1.2.0 – 2024-06-18
- Stock holds for orders.

## 1.1.0 – 2024-04-09
- Movement ledger, adjustments.

## 1.0.0 – 2024-02-20
- First release outside the monolith: warehouses, items, stock levels, receipts.
