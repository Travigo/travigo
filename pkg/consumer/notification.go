package consumer

import (
	"time"

	"github.com/adjust/rmq/v5"
	"github.com/rs/zerolog/log"
)

// Retry only the failed operation, never the rest of a batch or fan-out.
func RetryNotification(operation func() error) error {
	for attempt := 0; ; attempt++ {
		err := operation()
		if err == nil || attempt == 2 {
			return err
		}
		time.Sleep(250 * time.Millisecond << attempt)
	}
}

// Keep exhausted deliveries in RMQ's rejected queue for inspection/replay.
func FinishNotification(delivery rmq.Delivery, failure error) {
	var err error
	if failure != nil {
		log.Error().Err(failure).Msg("Rejecting notification delivery")
		err = delivery.Reject()
	} else {
		err = delivery.Ack()
	}
	if err != nil {
		log.Error().Err(err).Msg("Failed to settle notification delivery")
	}
}
