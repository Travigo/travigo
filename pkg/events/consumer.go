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
	"github.com/travigo/travigo/pkg/dataaggregator/source/journeyplanner"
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
	if c.Subscriptions == nil {
		return nil
	}
	// Skip payload decoding when no one follows this type of event.
	var header struct{ Type ctdf.EventType }
	if err := json.Unmarshal([]byte(payload), &header); err != nil {
		return err
	}
	c.Subscriptions.mu.RLock()
	interested := len(c.Subscriptions.byEventType[header.Type]) > 0
	c.Subscriptions.mu.RUnlock()
	if !interested {
		return nil
	}
	var event ctdf.Event
	if err := json.Unmarshal([]byte(payload), &event); err != nil {
		return err
	}
	body, _ := event.Body.(map[string]any)
	run := body
	if nested, ok := body["RealtimeJourney"].(map[string]any); ok {
		run = nested
	}
	schedule, _ := run["Journey"].(map[string]any)
	ref, _ := schedule["PrimaryIdentifier"].(string)
	subscriptions := c.Subscriptions.matchingRules(event.Type, ref)
	if len(subscriptions) == 0 {
		return nil
	}
	log.Debug().Str("type", string(event.Type)).Msg("Received event")

	eventID := fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))
	// Passengers following the same connection share the live lookup.
	delayChecks := make(map[[2]ctdf.MonitorLeg]delayCheck)
	var failures error
	for _, userEventSubscription := range subscriptions {
		if expiry := userEventSubscription.ExpiresAt; expiry != nil && !time.Now().Before(*expiry) {
			continue
		}
		if body["MonitorOnly"] == true && len(userEventSubscription.MonitorLegs) == 0 {
			continue
		}
		output, err := expr.Run(userEventSubscription.Program, event)
		if err != nil {
			failures = errors.Join(failures, err)
			continue
		}

		// If expression matches to true then send the notification
		if output == true {
			matched := event
			risk := false
			if len(userEventSubscription.MonitorLegs) > 0 {
				var key [2]ctdf.MonitorLeg
				copy(key[:], userEventSubscription.MonitorLegs)
				check, ok := delayChecks[key]
				if !ok {
					check, err = monitorDelay(event, userEventSubscription.MonitorLegs)
					delayChecks[key] = check
					if err != nil {
						failures = errors.Join(failures, err)
					}
				}
				if check.seconds <= 0 {
					continue
				}
				risk = check.risk
				matched.Body = map[string]any{"RealtimeJourney": body["RealtimeJourney"], "DelaySeconds": check.seconds}
			}
			if !userEventSubscription.MonitorArrival.IsZero() {
				if err := extendDelayedMonitor(userEventSubscription, matched); err != nil {
					failures = errors.Join(failures, err)
				}
			}
			notificationData := GetNotificationData(&matched, userEventSubscription)
			if risk {
				notificationData.Title = "Connection at risk"
				notificationData.Message = "Your incoming service may arrive too late for your connection. Open your trip for alternatives."
			}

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

type delayCheck struct {
	seconds float64
	risk    bool
}

// Recheck the passenger's actual endpoints against current predictions.
// The queued whole-journey maximum may be at a stop beyond their destination.
func monitorDelay(event ctdf.Event, legs []ctdf.MonitorLeg) (delayCheck, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	status, err := journeyplanner.MonitorStatus(ctx, legs, time.Now())
	if errors.Is(err, journeyplanner.ErrInvalidTrip) {
		return delayCheck{}, nil
	}
	if err != nil {
		return delayCheck{}, err
	}
	leg := status[0]
	if leg.Cancelled || leg.Journey.RealtimeJourney == nil || leg.Arrival.Before(time.Now()) {
		return delayCheck{}, nil
	}
	body, _ := event.Body.(map[string]any)
	seconds := segmentDelay(body, leg)
	if seconds <= 0 {
		return delayCheck{}, nil
	}
	risk := len(status) > 1 && !status[1].Cancelled && status[1].MissedConnection && status[1].Departure.After(time.Now())
	return delayCheck{seconds: seconds, risk: risk}, nil
}

func segmentDelay(body map[string]any, leg journeyplanner.LegStatus) float64 {
	// Older workers omit the per-call delta. Restrict these events to a
	// demonstrable delay at one of the two endpoints.
	changes, ok := body["DelayChanges"].([]any)
	if !ok {
		return max(leg.Departure.Sub(leg.ScheduledDeparture).Seconds(), leg.Arrival.Sub(leg.ScheduledArrival).Seconds())
	}
	board, alight := leg.LiveStopIndexes()
	if board < 0 || alight <= board {
		return 0
	}
	var seconds float64
	for _, change := range changes {
		pair, ok := change.([]any)
		if !ok || len(pair) != 2 {
			continue
		}
		index, ok := pair[0].(float64)
		if !ok || index < float64(2*board) || index >= float64(2*alight) {
			continue
		}
		delay, _ := pair[1].(float64)
		seconds = max(seconds, delay)
	}
	return seconds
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
