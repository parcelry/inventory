package events

import (
	"fmt"

	amqp "github.com/rabbitmq/amqp091-go"
)

const (
	Exchange   = "parcelry.events"
	DeadLetter = "parcelry.dlx"
	Queue      = "inventory.events"
	DeadQueue  = Queue + ".dead"
)

// ConsumedTypes are the routing keys bound to the inventory queue.
var ConsumedTypes = []string{
	TypeProductCreated,
	TypeProductUpdated,
	TypeShipmentCreated,
	TypeShipmentVoided,
	TypeOrderCancelled,
}

// DeclareExchanges declares the shared exchanges. Arguments must stay in
// sync with the other services or the broker rejects the declaration.
func DeclareExchanges(ch *amqp.Channel) error {
	if err := ch.ExchangeDeclare(Exchange, amqp.ExchangeTopic, true, false, false, false, nil); err != nil {
		return fmt.Errorf("declare %s: %w", Exchange, err)
	}
	if err := ch.ExchangeDeclare(DeadLetter, amqp.ExchangeFanout, true, false, false, false, nil); err != nil {
		return fmt.Errorf("declare %s: %w", DeadLetter, err)
	}
	return nil
}

// DeclareQueues declares the inventory queue, its dead-letter queue and the bindings.
func DeclareQueues(ch *amqp.Channel) error {
	if _, err := ch.QueueDeclare(Queue, true, false, false, false, amqp.Table{
		"x-dead-letter-exchange": DeadLetter,
	}); err != nil {
		return fmt.Errorf("declare %s: %w", Queue, err)
	}
	if _, err := ch.QueueDeclare(DeadQueue, true, false, false, false, nil); err != nil {
		return fmt.Errorf("declare %s: %w", DeadQueue, err)
	}
	if err := ch.QueueBind(DeadQueue, "", DeadLetter, false, nil); err != nil {
		return fmt.Errorf("bind %s: %w", DeadQueue, err)
	}
	for _, key := range ConsumedTypes {
		if err := ch.QueueBind(Queue, key, Exchange, false, nil); err != nil {
			return fmt.Errorf("bind %s to %s: %w", Queue, key, err)
		}
	}
	return nil
}
