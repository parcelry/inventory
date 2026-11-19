package events

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

const (
	// MaxDeliveries is how many times a message is handed to the handler
	// before it is dead-lettered.
	MaxDeliveries = 5

	attemptHeader = "x-parcelry-attempt"
	prefetch      = 10

	// handlerTimeout bounds one handler call so a hung database connection
	// cannot stall the queue.
	handlerTimeout = 30 * time.Second
)

// Handler processes one event. Returning an error retries the message.
type Handler func(ctx context.Context, env Envelope) error

// ErrPermanent marks a handler error that retrying cannot fix; the message
// is dead-lettered straight away.
var ErrPermanent = errors.New("permanent failure")

type action int

const (
	actionRetry action = iota
	actionDeadLetter
)

// attempt returns the delivery attempt recorded in the message headers (1 for
// a first delivery).
func attempt(h amqp.Table) int {
	switch v := h[attemptHeader].(type) {
	case int:
		return v
	case int16:
		return int(v)
	case int32:
		return int(v)
	case int64:
		return int(v)
	case byte:
		return int(v)
	}
	return 1
}

// onFailure decides what to do with a message whose handler failed.
func onFailure(h amqp.Table, err error) (action, int) {
	n := attempt(h)
	if errors.Is(err, ErrPermanent) || n >= MaxDeliveries {
		return actionDeadLetter, n
	}
	return actionRetry, n + 1
}

func retryDelay(nextAttempt int) time.Duration {
	return time.Duration(nextAttempt-1) * 500 * time.Millisecond
}

// Consumer reads the inventory queue and dispatches to a handler.
type Consumer struct {
	url       string
	handler   Handler
	connected atomic.Bool
}

func NewConsumer(url string, h Handler) *Consumer {
	return &Consumer{url: url, handler: h}
}

// Connected reports whether the consumer currently holds a broker connection.
func (c *Consumer) Connected() bool { return c.connected.Load() }

// Run consumes until ctx is cancelled, reconnecting with backoff.
func (c *Consumer) Run(ctx context.Context) error {
	backoff := time.Second
	for {
		start := time.Now()
		err := c.session(ctx)
		c.connected.Store(false)
		if ctx.Err() != nil {
			return nil
		}
		if time.Since(start) > time.Minute {
			backoff = time.Second
		}
		slog.Error("consumer session ended, reconnecting", "err", err, "backoff", backoff.String())
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

func (c *Consumer) session(ctx context.Context) error {
	conn, err := amqp.DialConfig(c.url, amqp.Config{
		Heartbeat:  10 * time.Second,
		Properties: amqp.Table{"connection_name": "inventory-worker"},
	})
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}
	defer conn.Close()

	ch, err := conn.Channel()
	if err != nil {
		return fmt.Errorf("channel: %w", err)
	}
	if err := DeclareExchanges(ch); err != nil {
		return err
	}
	if err := DeclareQueues(ch); err != nil {
		return err
	}
	if err := ch.Qos(prefetch, 0, false); err != nil {
		return fmt.Errorf("qos: %w", err)
	}
	deliveries, err := ch.Consume(Queue, "inventory-worker", false, false, false, false, nil)
	if err != nil {
		return fmt.Errorf("consume: %w", err)
	}
	c.connected.Store(true)
	slog.Info("consuming", "queue", Queue, "bindings", ConsumedTypes)

	for {
		select {
		case <-ctx.Done():
			// Stop receiving, then let the connection close.
			_ = ch.Cancel("inventory-worker", false)
			return nil
		case d, ok := <-deliveries:
			if !ok {
				return errors.New("delivery channel closed")
			}
			if err := c.handle(ctx, ch, d); err != nil {
				return err
			}
		}
	}
}

// handle processes one delivery. It returns an error only when the channel
// is no longer usable.
func (c *Consumer) handle(ctx context.Context, ch *amqp.Channel, d amqp.Delivery) error {
	env, err := Decode(d.Body)
	if err != nil {
		slog.Error("dead-lettering undecodable message", "err", err, "routing_key", d.RoutingKey)
		return d.Nack(false, false)
	}
	log := slog.With("event_id", env.ID, "event_type", env.Type, "attempt", attempt(d.Headers))

	hctx, cancel := context.WithTimeout(ctx, handlerTimeout)
	herr := c.handler(hctx, env)
	cancel()
	if herr == nil {
		return d.Ack(false)
	}
	if ctx.Err() != nil {
		// Shutting down: put it back untouched.
		return d.Nack(false, true)
	}

	act, next := onFailure(d.Headers, herr)
	if act == actionDeadLetter {
		log.Error("handler failed, dead-lettering", "err", herr)
		return d.Nack(false, false)
	}

	log.Warn("handler failed, will retry", "err", herr, "next_attempt", next)
	select {
	case <-ctx.Done():
		return d.Nack(false, true)
	case <-time.After(retryDelay(next)):
	}

	// Plain requeue carries no delivery count, so re-publish to our own
	// queue with the attempt recorded and ack the original.
	headers := amqp.Table{}
	for k, v := range d.Headers {
		headers[k] = v
	}
	headers[attemptHeader] = int32(next)
	err = ch.PublishWithContext(ctx, "", Queue, false, false, amqp.Publishing{
		ContentType:  d.ContentType,
		DeliveryMode: amqp.Persistent,
		MessageId:    d.MessageId,
		Type:         d.Type,
		AppId:        d.AppId,
		Timestamp:    d.Timestamp,
		Headers:      headers,
		Body:         d.Body,
	})
	if err != nil {
		_ = d.Nack(false, true)
		return fmt.Errorf("republish for retry: %w", err)
	}
	return d.Ack(false)
}
