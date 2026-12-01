# Runbook

Owner: `@parcelry/wms-team` (#wms-oncall).

## Orders stuck on hold with stock on the shelf

1. Check what the service thinks is available:
   `GET /v1/stock?customer_id=<id>&sku=<sku>` with a staff token.
2. If `reserved` is high, list the active reservations:
   `GET /v1/reservations?status=active&customer_id=<id>`.
3. Reservations whose order was cancelled should have been released by the
   `order.cancelled` event. If the worker was down they are released by the
   sweeper once they expire.

If the order was cancelled after its reservation was committed, the
`order.cancelled` event changes nothing. The stock comes back when shipping
voids the label and publishes `shipment.voided`: the ledger then shows a
`restock` movement with reference `shipment:<id>` and the reservation is
`released`.

A reservation is never split over two warehouses. An order for 6 units with
5 in AMS1 and 5 in LEJ1 is short even though 10 are available in total.

## Worker logs `cannot commit reservation`

A `shipment.created` named a reservation that is unknown, released or expired,
and its order has no active reservation to commit instead. Nothing was
committed and no `reservation.committed` was published, so the shipment waits.
List the order's reservations with `GET /v1/reservations?order_id=<id>`. The
event is acked and is not processed again: once core-api has reserved the
order again, shipping has to publish a new `shipment.created`.

A warning `shipment names a stale reservation` needs no action: the order's
active reservation was committed in place of the one the event named.

## Messages in `inventory.events.dead`

`parcelry.dlx` is a fanout exchange, so this queue also receives messages
dead-lettered from the other services' queues. Look at the `x-death` header
to see which queue a message came from.

Messages that inventory itself gave up on carry the header
`x-parcelry-attempt: 5`. To replay one, fix the cause and publish the body to
`parcelry.events` again with its original event type as the routing key. The
consumer skips events it has already processed.

## Events are not going out

The worker logs `published outbox events` when it drains the outbox. To see
the backlog:

```sql
SELECT event_type, count(*), min(created_at)
FROM outbox
WHERE published_at IS NULL
GROUP BY 1;
```

Rows stay unpublished while RabbitMQ is unreachable and go out when it is
back. Published rows are deleted after 7 days.

## Stock looks wrong

The ledger is the source of truth for how a stock row got to its numbers:
`GET /v1/movements?customer_id=<id>&sku=<sku>`. Correct a miscount with
`POST /v1/adjustments` and a reason; do not update `stock_levels` by hand.

## Callers still using `X-Internal-Token`

The API logs `legacy X-Internal-Token used` with the caller's user agent for
every such request, and the total on shutdown.
