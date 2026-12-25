package events

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataaggregator"
	"github.com/travigo/travigo/pkg/dataaggregator/query"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/redis_client"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

const eventSubscriptionRefreshInterval = 5 * time.Minute

type notificationSubscriptionCache struct {
	mu          sync.RWMutex
	byEventType map[ctdf.EventType][]ctdf.UserNotificationSubscription
	byJourney   map[ctdf.EventType]map[string][]int
}

func newEventSubscriptionCache() *notificationSubscriptionCache {
	return &notificationSubscriptionCache{
		byEventType: map[ctdf.EventType][]ctdf.UserNotificationSubscription{},
	}
}

func (c *notificationSubscriptionCache) StartBackgroundReload(interval time.Duration) {
	go func() {
		var changes <-chan *redis.Message
		if redis_client.Client != nil {
			pubsub := redis_client.Client.Subscribe(context.Background(), redis_client.NotificationSubscriptionsChanged)
			defer pubsub.Close()
			changes = pubsub.Channel()
		}
		for {
			wait := interval
			untilNextDay := durationUntilNextLocalDay(time.Now())
			if untilNextDay < wait {
				wait = untilNextDay
			}

			timer := time.NewTimer(wait)
		waitForRefresh:
			for {
				select {
				case <-timer.C:
					break waitForRefresh
				case change, ok := <-changes:
					if !ok {
						changes = nil
						continue
					}
					if err := c.reloadSubscription(change.Payload); err != nil {
						log.Error().Err(err).Msg("Failed to refresh changed notification subscription")
					}
				}
			}
			if err := c.Reload(context.Background()); err != nil {
				log.Error().Err(err).Msg("Failed to reload event subscriptions")
			}
		}
	}()
}

// Re-read just the changed rule. A full reload also replans all commutes.
func (c *notificationSubscriptionCache) reloadSubscription(id string) error {
	if id == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if strings.HasPrefix(id, "monitor-") {
		var trip ctdf.JourneyMonitor
		err := database.GetCollection("user_journey_monitors").FindOne(ctx, bson.M{"_id": id, "expiresat": bson.M{"$gt": time.Now()}}).Decode(&trip)
		if err != nil && err != mongo.ErrNoDocuments {
			return err
		}
		c.replaceSubscription(id, compileEventSubscriptions(trip.Subscriptions()))
		return nil
	}
	var sub ctdf.UserNotificationSubscription
	err := database.GetCollection("user_notification_subscriptions").FindOne(ctx, bson.M{"primaryidentifier": id}).Decode(&sub)
	if err != nil && err != mongo.ErrNoDocuments {
		return err
	}
	var compiled map[ctdf.EventType][]ctdf.UserNotificationSubscription
	if err == nil {
		compiled = compileEventSubscriptionsForDay([]ctdf.UserNotificationSubscription{sub}, time.Now().Weekday())
	}
	c.replaceSubscription(id, compiled)
	return nil
}

func (c *notificationSubscriptionCache) replaceSubscription(id string, compiled map[ctdf.EventType][]ctdf.UserNotificationSubscription) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for eventType, subscriptions := range c.byEventType {
		c.byEventType[eventType] = slices.DeleteFunc(subscriptions, func(s ctdf.UserNotificationSubscription) bool { return s.PrimaryIdentifier == id })
	}
	for eventType, subscriptions := range compiled {
		c.byEventType[eventType] = append(c.byEventType[eventType], subscriptions...)
	}
	c.indexJourneys()
}

func durationUntilNextLocalDay(now time.Time) time.Duration {
	nextDay := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, now.Location())
	return nextDay.Sub(now)
}

func (c *notificationSubscriptionCache) Reload(ctx context.Context) error {
	userNotificationSubscriptionCollection := database.GetCollection("user_notification_subscriptions")
	cursor, err := userNotificationSubscriptionCollection.Find(ctx, bson.M{})
	if err != nil {
		return err
	}
	defer cursor.Close(ctx)

	subscriptions := []ctdf.UserNotificationSubscription{}
	for cursor.Next(ctx) {
		var subscription ctdf.UserNotificationSubscription
		if err := cursor.Decode(&subscription); err != nil {
			log.Error().Err(err).Msg("Failed to decode UserNotificationSubscription")
			continue
		}

		subscriptions = append(subscriptions, subscription)
	}
	if err := cursor.Err(); err != nil {
		return err
	}

	monitors, err := database.GetCollection("user_journey_monitors").Find(ctx, bson.M{"expiresat": bson.M{"$gt": time.Now()}})
	if err != nil {
		return err
	}
	defer monitors.Close(ctx)
	for monitors.Next(ctx) {
		var trip ctdf.JourneyMonitor
		if err := monitors.Decode(&trip); err != nil {
			return err
		}
		subscriptions = append(subscriptions, trip.Subscriptions()...)
	}
	if err := monitors.Err(); err != nil {
		return err
	}
	compiledSubscriptions := compileEventSubscriptionsForDay(subscriptions, time.Now().Weekday())
	commuteSubscriptions, err := compileCommuteSubscriptions(ctx, time.Now())
	if err != nil {
		return err
	}
	for eventType, subscriptions := range commuteSubscriptions {
		compiledSubscriptions[eventType] = append(compiledSubscriptions[eventType], subscriptions...)
	}

	c.mu.Lock()
	c.byEventType = compiledSubscriptions
	c.indexJourneys()
	c.mu.Unlock()

	log.Info().
		Int("subscriptions", countCompiledEventSubscriptions(compiledSubscriptions)).
		Int("event_types", len(compiledSubscriptions)).
		Msg("Reloaded event subscriptions")

	return nil
}

func compileCommuteSubscriptions(ctx context.Context, now time.Time) (map[ctdf.EventType][]ctdf.UserNotificationSubscription, error) {
	cursor, err := database.GetCollection("user_commutes").Find(ctx, bson.M{})
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)

	commutes := []ctdf.UserCommute{}
	if err := cursor.All(ctx, &commutes); err != nil {
		return nil, err
	}
	compiled := map[ctdf.EventType][]ctdf.UserNotificationSubscription{}
	for _, commute := range commutes {
		for _, subscription := range subscriptionsForCommute(ctx, commute, now) {
			if err := subscription.Compile(); err != nil {
				log.Error().Err(err).Str("commute", commute.PrimaryIdentifier).Str("event_type", string(subscription.EventType)).Msg("Failed to compile commute notification")
				continue
			}
			compiled[subscription.EventType] = append(compiled[subscription.EventType], subscription)
		}
	}
	return compiled, nil
}

func commuteMatchesDay(commute ctdf.UserCommute, now time.Time, location *time.Location) bool {
	if location != nil {
		now = now.In(location)
	}
	for _, day := range commute.DaysOfWeek {
		if day == now.Weekday().String() {
			return true
		}
	}
	return false
}

func subscriptionsForCommute(ctx context.Context, commute ctdf.UserCommute, now time.Time) []ctdf.UserNotificationSubscription {
	origin, originErr := dataaggregator.Lookup[*ctdf.Stop](query.Stop{Identifier: commute.OriginRef})
	destination, destinationErr := dataaggregator.Lookup[*ctdf.Stop](query.Stop{Identifier: commute.DestinationRef})
	if originErr != nil || destinationErr != nil || origin == nil || destination == nil {
		log.Warn().Err(firstError(originErr, destinationErr)).Str("commute", commute.PrimaryIdentifier).Msg("Skipping commute with unavailable stop")
		return nil
	}
	location := time.Local
	if destination.Timezone != "" {
		if loaded, err := time.LoadLocation(destination.Timezone); err == nil {
			location = loaded
		}
	}
	if !commuteMatchesDay(commute, now, location) {
		return nil
	}
	arrivalBy, arrivalErr := commuteTimeOnDate(now, location, commute.ArrivalAtDestinationTime)
	returnDeparture, returnErr := commuteTimeOnDate(now, location, commute.ReturnDepartureTime)
	if arrivalErr != nil || returnErr != nil {
		log.Warn().Err(firstError(arrivalErr, returnErr)).Str("commute", commute.PrimaryIdentifier).Msg("Skipping commute with invalid clock time")
		return nil
	}
	// Performance Review [Set Q] [PR091] [P2]: Each subscription reload replans both directions for
	// every active commute; arrive-by planning can invoke several graph searches.
	// Cache legs by commute, service date, and timetable version, refreshing changed
	// or relevant upcoming commutes and revalidating disruption-sensitive data.
	// Use a bounded background work budget and keep the previous usable subscription
	// snapshot during refresh; measure planner load as saved commutes grow.
	queries := []query.JourneyPlan{
		{Context: ctx, OriginStop: origin, DestinationStop: destination, Count: 1, StartDateTime: arrivalBy.Add(-12 * time.Hour), ArrivalByDateTime: arrivalBy, MaxChanges: 3, MaxJourneyDuration: 12 * time.Hour, MaxTransferDistanceMetres: 1000, MaxExpandedLabels: 200000, MaxSearchDuration: 10 * time.Second},
		{Context: ctx, OriginStop: destination, DestinationStop: origin, Count: 1, StartDateTime: returnDeparture, MaxChanges: 3, MaxJourneyDuration: 12 * time.Hour, MaxTransferDistanceMetres: 1000, MaxExpandedLabels: 200000, MaxSearchDuration: 10 * time.Second},
	}
	plans := make([]ctdf.JourneyPlan, 0, 2)
	for _, commuteQuery := range queries {
		result, err := dataaggregator.Lookup[*ctdf.JourneyPlanResults](commuteQuery)
		if err != nil {
			log.Warn().Err(err).Str("commute", commute.PrimaryIdentifier).Msg("Failed to resolve commute route")
			continue
		}
		if result != nil && len(result.JourneyPlans) > 0 {
			plans = append(plans, result.JourneyPlans[0])
		}
	}
	return subscriptionsForCommutePlans(commute, plans)
}

func commuteTimeOnDate(now time.Time, location *time.Location, value string) (time.Time, error) {
	clock, err := time.Parse("15:04", value)
	if err != nil {
		return time.Time{}, err
	}
	localNow := now.In(location)
	return time.Date(localNow.Year(), localNow.Month(), localNow.Day(), clock.Hour(), clock.Minute(), 0, 0, location), nil
}

func subscriptionsForCommutePlans(commute ctdf.UserCommute, plans []ctdf.JourneyPlan) []ctdf.UserNotificationSubscription {
	values := ctdf.UserNotificationSubscriptionValues{ServiceAlertTypes: ctdf.AllServiceAlertTypes()}
	for _, plan := range plans {
		for _, item := range plan.RouteItems {
			if item.Type != ctdf.JourneyPlanRouteItemTypeJourney || item.Journey == nil {
				continue
			}
			values.JourneyRefs = append(values.JourneyRefs, item.Journey.PrimaryIdentifier)
			values.ServiceRefs = append(values.ServiceRefs, item.Journey.ServiceRef)
			values.PlatformStopRefs = append(values.PlatformStopRefs, item.OriginStopRef)
			values.StopRefs = append(values.StopRefs, item.OriginStopRef, item.DestinationStopRef)
			for _, call := range item.Journey.Calls {
				values.StopRefs = append(values.StopRefs, call.StopRef)
			}
		}
	}
	values.StopRefs = uniqueStrings(values.StopRefs)
	values.ServiceRefs = uniqueStrings(values.ServiceRefs)
	values.JourneyRefs = uniqueStrings(values.JourneyRefs)
	values.PlatformStopRefs = uniqueStrings(values.PlatformStopRefs)
	if len(values.JourneyRefs) == 0 && len(values.StopRefs) == 0 && len(values.ServiceRefs) == 0 {
		return nil
	}
	newSubscription := func(eventType ctdf.EventType) ctdf.UserNotificationSubscription {
		return ctdf.UserNotificationSubscription{PrimaryIdentifier: commute.PrimaryIdentifier, UserID: commute.UserID, EventType: eventType, Values: values}
	}
	return []ctdf.UserNotificationSubscription{
		newSubscription(ctdf.EventTypeServiceAlertCreated),
		newSubscription(ctdf.EventTypeRealtimeJourneyCancelled),
		newSubscription(ctdf.EventTypeRealtimeJourneyOverlayCreated),
		newSubscription(ctdf.EventTypeRealtimeJourneyDelayed),
		newSubscription(ctdf.EventTypeRealtimeJourneyPlatformSet),
		newSubscription(ctdf.EventTypeRealtimeJourneyPlatformChanged),
	}
}

func uniqueStrings(values []string) []string {
	seen := map[string]bool{}
	result := make([]string, 0, len(values))
	for _, value := range values {
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		result = append(result, value)
	}
	return result
}

func firstError(errors ...error) error {
	for _, err := range errors {
		if err != nil {
			return err
		}
	}
	return nil
}

// Called under the write lock after replacing rules. Retain only offsets
// into each slice, and let the compiled expression check date and platform.
func (c *notificationSubscriptionCache) indexJourneys() {
	c.byJourney = make(map[ctdf.EventType]map[string][]int)
	for kind, rules := range c.byEventType {
		if kind == ctdf.EventTypeServiceAlertCreated {
			continue
		}
		index := make(map[string][]int)
		for i, rule := range rules {
			refs := rule.Values.JourneyRefs
			if ref := rule.Values.JourneyRef; ref != "" {
				index[ref] = append(index[ref], i)
			}
			for _, ref := range refs {
				if ref != "" && ref != rule.Values.JourneyRef && (len(index[ref]) == 0 || index[ref][len(index[ref])-1] != i) {
					index[ref] = append(index[ref], i)
				}
			}
		}
		c.byJourney[kind] = index
	}
}

func (c *notificationSubscriptionCache) ForEventType(eventType ctdf.EventType) []ctdf.UserNotificationSubscription {
	return c.matchingRules(eventType, "")
}

func (c *notificationSubscriptionCache) matchingRules(eventType ctdf.EventType, ref string) []ctdf.UserNotificationSubscription {
	c.mu.RLock()
	defer c.mu.RUnlock()

	subscriptions := c.byEventType[eventType]
	if len(subscriptions) == 0 {
		return nil
	}

	if index := c.byJourney[eventType]; ref != "" && index != nil {
		matches := make([]ctdf.UserNotificationSubscription, 0, len(index[ref]))
		for _, i := range index[ref] {
			matches = append(matches, subscriptions[i])
		}
		return matches
	}
	copiedSubscriptions := make([]ctdf.UserNotificationSubscription, len(subscriptions))
	copy(copiedSubscriptions, subscriptions)

	return copiedSubscriptions
}

func compileEventSubscriptions(subscriptions []ctdf.UserNotificationSubscription) map[ctdf.EventType][]ctdf.UserNotificationSubscription {
	return compileEventSubscriptionsForDay(subscriptions, time.Now().Weekday())
}

func compileEventSubscriptionsForDay(subscriptions []ctdf.UserNotificationSubscription, day time.Weekday) map[ctdf.EventType][]ctdf.UserNotificationSubscription {
	compiledSubscriptions := map[ctdf.EventType][]ctdf.UserNotificationSubscription{}

	for _, subscription := range subscriptions {
		if len(subscription.DaysOfWeek) > 0 && !subscriptionMatchesDay(subscription, day) {
			continue
		}

		err := subscription.Compile()
		if err != nil {
			log.Error().
				Err(err).
				Str("user", subscription.UserID).
				Str("event_type", string(subscription.EventType)).
				Msg("Failed to compile event subscription expression")
			continue
		}

		compiledSubscriptions[subscription.EventType] = append(compiledSubscriptions[subscription.EventType], subscription)
	}

	return compiledSubscriptions
}

func subscriptionMatchesDay(subscription ctdf.UserNotificationSubscription, day time.Weekday) bool {
	for _, configuredDay := range subscription.DaysOfWeek {
		if configuredDay == day.String() {
			return true
		}
	}

	return false
}

func countCompiledEventSubscriptions(subscriptions map[ctdf.EventType][]ctdf.UserNotificationSubscription) int {
	count := 0
	for _, eventSubscriptions := range subscriptions {
		count += len(eventSubscriptions)
	}

	return count
}
