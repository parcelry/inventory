package jobs

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/parcelry/inventory/internal/store"
)

type fakeOutbox struct {
	pending []store.OutboxMessage
}

func (f *fakeOutbox) DrainOutbox(ctx context.Context, batch int, publish func(context.Context, store.OutboxMessage) error) (int, error) {
	n := 0
	for len(f.pending) > 0 && n < batch {
		if err := publish(ctx, f.pending[0]); err != nil {
			return n, err
		}
		f.pending = f.pending[1:]
		n++
	}
	return n, nil
}
func (f *fakeOutbox) PruneOutbox(context.Context, time.Duration) (int64, error) { return 0, nil }
func (f *fakeOutbox) PruneProcessedEvents(context.Context, time.Duration) (int64, error) {
	return 0, nil
}

type fakePublisher struct {
	keys   []string
	failAt int
}

func (p *fakePublisher) Publish(_ context.Context, key, _ string, _ []byte) error {
	if p.failAt > 0 && len(p.keys)+1 == p.failAt {
		return errors.New("broker down")
	}
	p.keys = append(p.keys, key)
	return nil
}

func TestOutboxPublisherDrainsEverything(t *testing.T) {
	ob := &fakeOutbox{}
	for i := 0; i < 120; i++ {
		ob.pending = append(ob.pending, store.OutboxMessage{ID: "x", Type: "stock.low"})
	}
	pub := &fakePublisher{}
	if err := OutboxPublisher(ob, pub, time.Second).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(pub.keys) != 120 || len(ob.pending) != 0 {
		t.Errorf("published %d, pending %d", len(pub.keys), len(ob.pending))
	}
}

func TestOutboxPublisherStopsOnError(t *testing.T) {
	ob := &fakeOutbox{pending: []store.OutboxMessage{{Type: "a"}, {Type: "b"}, {Type: "c"}}}
	pub := &fakePublisher{failAt: 2}
	if err := OutboxPublisher(ob, pub, time.Second).Run(context.Background()); err == nil {
		t.Fatal("expected error")
	}
	if len(pub.keys) != 1 || len(ob.pending) != 2 {
		t.Errorf("published %d, pending %d", len(pub.keys), len(ob.pending))
	}
}

func TestLoopRunsUntilCancelled(t *testing.T) {
	var runs atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	j := Job{Name: "t", Interval: 5 * time.Millisecond, Run: func(context.Context) error {
		if runs.Add(1) == 3 {
			cancel()
		}
		return errors.New("logged, not fatal")
	}}
	done := make(chan struct{})
	go func() { j.Loop(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("loop did not stop")
	}
	if runs.Load() < 3 {
		t.Errorf("runs = %d", runs.Load())
	}
}
