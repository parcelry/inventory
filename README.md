# inventory

Warehouse stock for Parcelry: what each customer has on hand, where, and how
it got there. Extracted from the `wms` module of the monolith.

## Commands

- `inventory serve` – HTTP API on `HTTP_ADDR` (default `:8080`)
- `inventory migrate` – apply the SQL migrations in `migrations/`

## Running locally

You need Go and Postgres 16.

```sh
export PG_DSN=postgres://inventory:inventory@localhost:5432/inventory?sslmode=disable
export JWT_SECRET=dev-only-change-me
export INTERNAL_API_TOKEN=dev-only-internal-token
make migrate
make run
```

## Tests

```sh
make test       # unit tests
make test-ci    # everything in containers, uses docker-compose.ci.yml
```
