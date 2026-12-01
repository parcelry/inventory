# inventory

Stock and reservations for Parcelry warehouses. The service knows what every
customer has on hand in each warehouse, reserves stock for orders, and commits
a reservation once the shipment label exists.

It is one Go binary with three subcommands:

| command             | what it does                                           |
|---------------------|--------------------------------------------------------|
| `inventory serve`   | HTTP API on `HTTP_ADDR`                                |
| `inventory worker`  | RabbitMQ consumer, outbox publisher, background jobs   |
| `inventory migrate` | applies the embedded SQL migrations and exits          |

Image: `ghcr.io/parcelry/inventory` (entrypoint `/inventory`, default command `serve`).

## Running locally

You need Go 1.23, Postgres 16 and RabbitMQ 3.13.

```sh
cp .env.example .env        # then export the variables
make migrate
make run                    # API on :8080
make run-worker             # in a second terminal
```

## Configuration

| variable                  | default | notes                                               |
|---------------------------|---------|-----------------------------------------------------|
| `PG_DSN`                  | –       | `postgres://user:pass@host:5432/db?sslmode=disable` |
| `AMQP_URL`                | –       | worker only                                         |
| `JWT_SECRET`              | –       | shared with core-api, verifies user tokens          |
| `SERVICE_AUTH_SECRET`     | –       | verifies service tokens on `/internal`              |
| `INTERNAL_API_TOKEN`      | –       | static token for callers that have no service JWT   |
| `HTTP_ADDR`               | `:8080` |                                                     |
| `RESERVATION_TTL_HOURS`   | `24`    | how long a reservation is held before it expires    |
| `LOG_LEVEL`               | `info`  | `debug`, `info`, `warn`, `error`                    |

## API

All responses are JSON. Errors look like
`{"error": {"code": "snake_case", "message": "..."}}`. List endpoints take
`?limit=` (default 50, max 200) and `?offset=` and return `{"items": [...], "total": n}`.

### Public (`/v1`, user JWT from core-api)

Merchant users only see their own customer's rows. Staff see everything and
can narrow down with `?customer_id=`.

| method | path                    | notes                                              |
|--------|-------------------------|----------------------------------------------------|
| GET    | `/v1/warehouses`        |                                                    |
| GET    | `/v1/skus`              |                                                    |
| GET    | `/v1/skus/{sku}`        |                                                    |
| PATCH  | `/v1/skus/{sku}`        | `{"reorder_point": 10}`                            |
| GET    | `/v1/stock`             | `?sku=&warehouse=`                                 |
| POST   | `/v1/receipts`          | staff; `{customer_id, warehouse_code, reference, lines:[{sku, quantity}]}` |
| POST   | `/v1/adjustments`       | staff; `{customer_id, warehouse_code, sku, delta, reason}` |
| GET    | `/v1/movements`         | `?sku=&warehouse=`; the stock ledger               |
| GET    | `/v1/reservations`      | `?status=&order_id=`                               |

SKUs are not created through this API. They follow the product catalogue in
core-api via `product.created` / `product.updated` events.

### Internal (`/internal`, service token)

| method | path                           | notes                                         |
|--------|--------------------------------|-----------------------------------------------|
| POST   | `/internal/reservations`       | `{order_id, customer_id, lines, preferred_warehouse?}` |
| DELETE | `/internal/reservations/{id}`  | release                                       |
| GET    | `/internal/availability`       | `?customer_id=&sku=a,b`                       |
| GET    | `/internal/skus`               | `?customer_id=&sku=a,b`                       |

`POST /internal/reservations` reserves every line from one warehouse or
nothing at all. Warehouses are tried in code order, `preferred_warehouse`
first. Calling it again for the same order returns the existing reservation
with `200`. When no warehouse can cover the order the answer is `409
insufficient_stock` with the short lines in `error.details`.

### Health

`GET /healthz` is liveness. `GET /readyz` also checks the database.

## Reservations

A reservation moves through `active` → `committed`, or `active` → `released` /
`expired`. A committed reservation whose shipment is voided ends as `released`.

- **reserve** raises `reserved` on the stock rows of the chosen warehouse.
- **commit** happens when shipping publishes `shipment.created`: `on_hand` and
  `reserved` both drop, and `reservation.committed` is published.
  If the reservation the event names is unknown, released or expired and the
  event's order has an active reservation (core-api reserved again), that one
  is committed instead: `reservation.committed` carries its id and the worker
  logs a warning with both ids. Without an active reservation for the order
  nothing is committed and the worker logs `cannot commit reservation`.
- **release** (core-api cancelling an order) gives the stock back. A committed
  reservation cannot be released: `DELETE /internal/reservations/{id}` answers
  `409`.
- **restock** happens when shipping publishes `shipment.voided` for a
  committed reservation (the label was voided before the carrier picked the
  parcel up): `on_hand` goes back up by the reserved quantities in the
  reservation's warehouse and the reservation becomes `released`. The
  reservation is matched on the shipment id stored at commit, or on the order
  id if none was stored. A void for a reservation that is not committed
  changes nothing. Reserving again for the order creates a new reservation.
- A reservation that is still active after `RESERVATION_TTL_HOURS` is released
  by the sweeper, and `reservation.expired` is published so core-api can put
  the order on hold again.

Every change to a stock row is written to the movement ledger
(`receipt`, `adjustment`, `reserve`, `release`, `commit`, `restock`).

## Events

Consumed from queue `inventory.events` on exchange `parcelry.events`:

| event               | effect                                   |
|---------------------|------------------------------------------|
| `product.created`   | upsert SKU                               |
| `product.updated`   | upsert SKU                               |
| `shipment.created`  | commit the reservation                   |
| `shipment.voided`   | restock the reservation if committed     |
| `order.cancelled`   | release the reservation if still active  |

Published: `reservation.committed`, `reservation.expired`, `stock.low`.

Outgoing events are written to the `outbox` table in the same transaction as
the stock change and published by the worker, so a broker outage delays events
but does not lose them. Incoming events are de-duplicated on the envelope `id`
(`processed_events`). A message that keeps failing is moved to
`inventory.events.dead` after 5 attempts.

## Database

Migrations live in `migrations/` as `NNNN_name.sql`, are embedded in the
binary and applied in order by `inventory migrate`. Applied versions are
recorded in `schema_migrations`. Never edit a migration that has shipped; add
a new one.

## Tests

```sh
make test                # unit tests
make test-integration    # also runs the store tests, needs Postgres (TEST_PG_DSN)
make test-ci             # everything in containers, uses docker-compose.ci.yml
```

## Releases

Pushing to `main` builds `ghcr.io/parcelry/inventory:main` and
`:sha-<short sha>`. Pushing a `vX.Y.Z` tag builds `:X.Y.Z`. See
[CHANGELOG.md](CHANGELOG.md).
