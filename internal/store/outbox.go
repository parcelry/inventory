package store

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/parcelry/inventory/internal/events"
)

// enqueue writes an event to the outbox inside the caller's transaction.
func enqueue(ctx context.Context, tx pgx.Tx, eventType string, data any, correlationID string) error {
	env, err := events.New(eventType, data, correlationID)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(env)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx,
		`INSERT INTO outbox (id, event_type, payload) VALUES ($1, $2, $3)`,
		env.ID, env.Type, payload)
	return err
}

// OutboxMessage is an unpublished event.
type OutboxMessage struct {
	ID      string
	Type    string
	Payload []byte
}

// DrainOutbox hands up to batch unpublished events to publish, oldest first,
// and marks each as published once publish returns nil. Rows are locked with
// SKIP LOCKED so several workers can drain concurrently. It stops at the
// first publish error, keeping what was already published.
func (s *Store) DrainOutbox(ctx context.Context, batch int, publish func(context.Context, OutboxMessage) error) (int, error) {
	n := 0
	var pubErr error
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, event_type, payload
			FROM outbox
			WHERE published_at IS NULL
			ORDER BY created_at, id
			LIMIT $1
			FOR UPDATE SKIP LOCKED`, batch)
		if err != nil {
			return err
		}
		msgs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (OutboxMessage, error) {
			var m OutboxMessage
			err := r.Scan(&m.ID, &m.Type, &m.Payload)
			return m, err
		})
		if err != nil {
			return err
		}
		for _, m := range msgs {
			if pubErr = publish(ctx, m); pubErr != nil {
				_, err := tx.Exec(ctx, `UPDATE outbox SET attempts = attempts + 1 WHERE id = $1`, m.ID)
				return err
			}
			if _, err := tx.Exec(ctx,
				`UPDATE outbox SET published_at = now(), attempts = attempts + 1 WHERE id = $1`, m.ID); err != nil {
				return err
			}
			n++
		}
		return nil
	})
	if err != nil {
		return n, err
	}
	return n, pubErr
}

// PruneOutbox deletes published events older than the given age.
func (s *Store) PruneOutbox(ctx context.Context, olderThan time.Duration) (int64, error) {
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM outbox WHERE published_at IS NOT NULL AND published_at < now() - make_interval(secs => $1)`,
		olderThan.Seconds())
	return tag.RowsAffected(), err
}
