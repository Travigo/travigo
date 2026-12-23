package notify

import (
	"encoding/json"
	"errors"

	"github.com/adjust/rmq/v5"
	"github.com/travigo/travigo/pkg/consumer"
	"github.com/travigo/travigo/pkg/ctdf"
)

type NotifyBatchConsumer struct {
	PushManager *PushManager
}

func NewNotifyBatchConsumer(pushManager *PushManager) *NotifyBatchConsumer {
	return &NotifyBatchConsumer{PushManager: pushManager}
}

func (c *NotifyBatchConsumer) Consume(batch rmq.Deliveries) {
	for _, delivery := range batch {
		var n ctdf.Notification
		err := json.Unmarshal([]byte(delivery.Payload()), &n)
		if err == nil {
			if n.Type != ctdf.NotificationTypePush || n.TargetUser == "" {
				err = errors.New("invalid push notification")
			} else {
				err = c.PushManager.SendPush(n)
			}
		}
		consumer.FinishNotification(delivery, err)
	}
}
