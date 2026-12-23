package events

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/adjust/rmq/v5"
	"github.com/expr-lang/expr"
	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/consumer"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/redis_client"
	"go.mongodb.org/mongo-driver/bson"
)

type EventsBatchConsumer struct {
	NotifyQueue   rmq.Queue
	Subscriptions *notificationSubscriptionCache
}

func NewEventsBatchConsumer() *EventsBatchConsumer {
	notifyQueue, err := redis_client.QueueConnection.OpenQueue("notify-queue")
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to start notify queue")
	}

	subscriptions := newEventSubscriptionCache()
	if err := subscriptions.Reload(context.Background()); err != nil {
		log.Error().Err(err).Msg("Failed to load event subscriptions")
	}
	subscriptions.StartBackgroundReload(eventSubscriptionRefreshInterval)

	return &EventsBatchConsumer{
		NotifyQueue:   notifyQueue,
		Subscriptions: subscriptions,
	}
}

func (c *EventsBatchConsumer) Consume(batch rmq.Deliveries) {
	for _, delivery := range batch {
		consumer.FinishNotification(delivery, c.process(delivery.Payload()))
	}
}

func (c *EventsBatchConsumer) process(payload string) error {
	var header struct {
		Type ctdf.EventType
	}
	if err := json.Unmarshal([]byte(payload), &header); err != nil {
		return err
	}
	var subscriptions []ctdf.UserNotificationSubscription
	if c.Subscriptions != nil {
		subscriptions = c.Subscriptions.ForEventType(header.Type)
	}
	if len(subscriptions) == 0 {
		return nil
	}

	var event ctdf.Event
	if err := json.Unmarshal([]byte(payload), &event); err != nil {
		return err
	}
	log.Debug().Str("type", string(event.Type)).Msg("Received event")

	// Performance Review [Set Q] [PR090] [P2]: Subscriptions are grouped
	// by event type. Journey/stop targeting can narrow this further before
	// evaluating expressions if subscriber counts grow.

	eventID := fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))
	var failures error
	for _, userEventSubscription := range subscriptions {
		if expiry := userEventSubscription.ExpiresAt; expiry != nil && !time.Now().Before(*expiry) {
			continue
		}
		output, err := expr.Run(userEventSubscription.Program, event)
		if err != nil {
			failures = errors.Join(failures, err)
			continue
		}

		// If expression matches to true then send the notification
		if output == true {
			if !userEventSubscription.MonitorArrival.IsZero() {
				if err := extendDelayedMonitor(userEventSubscription, event); err != nil {
					failures = errors.Join(failures, err)
				}
			}
			notificationData := GetNotificationData(&event, userEventSubscription)

			notification := ctdf.Notification{
				EventID:    eventID,
				TargetUser: userEventSubscription.UserID,
				Type:       ctdf.NotificationTypePush, // TODO currently only supported method
				Title:      notificationData.Title,
				Message:    notificationData.Message,
				URL:        notificationTargetURL(&event, userEventSubscription),
			}

			notificationBytes, err := json.Marshal(notification)
			if err == nil {
				err = consumer.RetryNotification(func() error { return c.NotifyQueue.PublishBytes(notificationBytes) })
			}
			if err != nil {
				failures = errors.Join(failures, err)
			}
		}
	}
	return failures
}

// Keep background alerts alive while the app is closed. Use the scheduled
// end, so replaying the same delay cannot extend a trip repeatedly.
func extendDelayedMonitor(rule ctdf.UserNotificationSubscription, event ctdf.Event) error {
	body, _ := event.Body.(map[string]any)
	seconds, _ := body["DelaySeconds"].(float64)
	if seconds <= 0 || seconds > 86400 || rule.ExpiresAt == nil {
		return nil
	}
	end := rule.MonitorArrival.Add(time.Duration(seconds)*time.Second + time.Hour)
	if !end.After(*rule.ExpiresAt) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	filter := bson.M{"_id": rule.PrimaryIdentifier, "scheduledend": rule.MonitorArrival, "legs": bson.M{"$elemMatch": bson.M{"journeyref": rule.Values.JourneyRef, "servicedate": rule.ServiceDate}}}
	res, err := database.GetCollection("user_journey_monitors").UpdateOne(ctx, filter, bson.M{"$max": bson.M{"expiresat": end}})
	if err == nil && res.ModifiedCount > 0 {
		redis_client.Client.Publish(ctx, redis_client.NotificationSubscriptionsChanged, rule.PrimaryIdentifier)
	}
	return err
}
