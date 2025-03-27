// Package jobs holds the periodic background jobs of the worker.
package jobs

import (
	"context"
	"log/slog"
	"time"

	"github.com/parcelry/inventory/internal/store"
)

// Job is one periodic task.
type Job struct {
	Name     string
	Interval time.Duration
	Run      func(ctx context.Context) error
}

// Loop runs the job immediately and then every Interval until ctx is done.
// Errors are logged; the next tick tries again.
func (j Job) Loop(ctx context.Context) {
	t := time.NewTicker(j.Interval)
	defer t.Stop()
	for {
		if err := j.Run(ctx); err != nil && ctx.Err() == nil {
			slog.Error("job failed", "job", j.Name, "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Publisher sends an outbox message to the broker and waits for the confirm.
type Publisher interface {
	Publish(ctx context.Context, routingKey, messageID string, body []byte) error
}

// OutboxStore is the store surface used by the jobs.
type OutboxStore interface {
	DrainOutbox(ctx context.Context, batch int, publish func(context.Context, store.OutboxMessage) error) (int, error)
	PruneOutbox(ctx context.Context, olderThan time.Duration) (int64, error)
	PruneProcessedEvents(ctx context.Context, olderThan time.Duration) (int64, error)
}

// OutboxPublisher drains the outbox to RabbitMQ.
func OutboxPublisher(s OutboxStore, p Publisher, interval time.Duration) Job {
	return Job{Name: "outbox-publisher", Interval: interval, Run: func(ctx context.Context) error {
		for {
			n, err := s.DrainOutbox(ctx, 50, func(ctx context.Context, m store.OutboxMessage) error {
				return p.Publish(ctx, m.Type, m.ID, m.Payload)
			})
			if n > 0 {
				slog.Info("published outbox events", "count", n)
			}
			if err != nil || n < 50 {
				return err
			}
		}
	}}
}

// Sweeper is the store surface used by the reservation sweeper.
type Sweeper interface {
	ExpireDue(ctx context.Context, now time.Time, batch int) (int, error)
}

// ReservationSweeper expires active reservations past their expiry.
func ReservationSweeper(s Sweeper, interval time.Duration) Job {
	return Job{Name: "reservation-sweeper", Interval: interval, Run: func(ctx context.Context) error {
		n, err := s.ExpireDue(ctx, time.Now(), 200)
		if n > 0 {
			slog.Info("expired reservations", "count", n)
		}
		return err
	}}
}

// LowStockScanner is the store surface used by the low-stock scan.
type LowStockScanner interface {
	ScanLowStock(ctx context.Context, batch int) (int, error)
}

// LowStockScan re-checks stock rows against their reorder points.
func LowStockScan(s LowStockScanner, interval time.Duration) Job {
	return Job{Name: "low-stock-scan", Interval: interval, Run: func(ctx context.Context) error {
		n, err := s.ScanLowStock(ctx, 500)
		if n > 0 {
			slog.Info("low-stock scan updated rows", "count", n)
		}
		return err
	}}
}

// Cleanup removes published outbox rows after 7 days and event dedupe rows
// after 30 days.
func Cleanup(s OutboxStore) Job {
	return Job{Name: "cleanup", Interval: time.Hour, Run: func(ctx context.Context) error {
		if _, err := s.PruneOutbox(ctx, 7*24*time.Hour); err != nil {
			return err
		}
		_, err := s.PruneProcessedEvents(ctx, 30*24*time.Hour)
		return err
	}}
}
