package events

import (
	"errors"
	"testing"

	"github.com/adjust/rmq/v5"
	"github.com/expr-lang/expr"
	"github.com/travigo/travigo/pkg/ctdf"
)

type unavailableNotifyQueue struct {
	rmq.Queue
	attempts int
}

func (q *unavailableNotifyQueue) PublishBytes(...[]byte) error {
	q.attempts++
	return errors.New("queue unavailable")
}

func TestFailedPublishRejectsOnlyItsEvent(t *testing.T) {
	queue := &unavailableNotifyQueue{}
	c := EventsBatchConsumer{NotifyQueue: queue, Subscriptions: newEventSubscriptionCache()}
	program, err := expr.Compile("true")
	if err != nil {
		t.Fatal(err)
	}
	c.Subscriptions.byEventType[ctdf.EventTypeServiceAlertCreated] = []ctdf.UserNotificationSubscription{{UserID: "user", Program: program}}
	failed := rmq.NewTestDeliveryString(`{"Type":"ServiceAlertCreated","Body":{"Title":"Diversion","Text":"Road closed","AlertType":"Warning"}}`)
	skipped := rmq.NewTestDeliveryString(`{"Type":"RealtimeJourneyCreated"}`)
	c.Consume(rmq.Deliveries{failed, skipped})
	if queue.attempts != 3 || failed.State != rmq.Rejected || skipped.State != rmq.Acked {
		t.Fatalf("attempts=%d failed=%v skipped=%v", queue.attempts, failed.State, skipped.State)
	}
}
