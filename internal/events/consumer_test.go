package events

import (
	"errors"
	"fmt"
	"testing"

	amqp "github.com/rabbitmq/amqp091-go"
)

func TestAttemptHeader(t *testing.T) {
	cases := []struct {
		h    amqp.Table
		want int
	}{
		{nil, 1},
		{amqp.Table{}, 1},
		{amqp.Table{attemptHeader: int32(3)}, 3},
		{amqp.Table{attemptHeader: int64(4)}, 4},
		{amqp.Table{attemptHeader: "junk"}, 1},
	}
	for _, c := range cases {
		if got := attempt(c.h); got != c.want {
			t.Errorf("attempt(%v) = %d, want %d", c.h, got, c.want)
		}
	}
}

func TestOnFailureRetriesUpToMaxDeliveries(t *testing.T) {
	h := amqp.Table{}
	boom := errors.New("boom")
	deliveries := 1
	for {
		act, next := onFailure(h, boom)
		if act == actionDeadLetter {
			break
		}
		if next != deliveries+1 {
			t.Fatalf("next attempt = %d after %d deliveries", next, deliveries)
		}
		h[attemptHeader] = int32(next)
		deliveries++
		if deliveries > 20 {
			t.Fatal("never dead-lettered")
		}
	}
	if deliveries != MaxDeliveries {
		t.Errorf("dead-lettered after %d deliveries, want %d", deliveries, MaxDeliveries)
	}
}

func TestOnFailurePermanentErrorSkipsRetries(t *testing.T) {
	err := fmt.Errorf("bad payload: %w", ErrPermanent)
	if act, _ := onFailure(nil, err); act != actionDeadLetter {
		t.Error("permanent errors must be dead-lettered on first delivery")
	}
}

func TestRetryDelayGrows(t *testing.T) {
	if retryDelay(2) <= 0 || retryDelay(5) <= retryDelay(2) {
		t.Errorf("unexpected delays: %v %v", retryDelay(2), retryDelay(5))
	}
}
