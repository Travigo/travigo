package events

import (
	"strconv"
	"testing"
	"time"

	"github.com/expr-lang/expr"
	"github.com/travigo/travigo/pkg/ctdf"
)

func TestCompileEventSubscriptionsForDayFiltersSubscriptions(t *testing.T) {
	subscriptions := []ctdf.UserNotificationSubscription{
		{
			UserID:     "monday-user",
			EventType:  ctdf.EventTypeServiceAlertCreated,
			DaysOfWeek: []string{"Monday"},
			Values: ctdf.UserNotificationSubscriptionValues{
				ServiceAlertTypes: []string{string(ctdf.ServiceAlertTypeWarning)},
			},
		},
		{
			UserID:     "tuesday-user",
			EventType:  ctdf.EventTypeServiceAlertCreated,
			DaysOfWeek: []string{"Tuesday"},
			Values: ctdf.UserNotificationSubscriptionValues{
				ServiceAlertTypes: []string{string(ctdf.ServiceAlertTypeWarning)},
			},
		},
		{
			UserID:    "every-day-user",
			EventType: ctdf.EventTypeServiceAlertCreated,
			Values: ctdf.UserNotificationSubscriptionValues{
				ServiceAlertTypes: []string{string(ctdf.ServiceAlertTypeWarning)},
			},
		},
	}

	compiledSubscriptions := compileEventSubscriptionsForDay(subscriptions, time.Monday)
	compiled := compiledSubscriptions[ctdf.EventTypeServiceAlertCreated]

	if len(compiled) != 2 {
		t.Fatalf("compiled Monday subscriptions = %d, want 2", len(compiled))
	}
	for _, subscription := range compiled {
		if subscription.UserID == "tuesday-user" {
			t.Fatal("Tuesday-only subscription was compiled on Monday")
		}
	}
}

func TestDurationUntilNextLocalDay(t *testing.T) {
	location := time.FixedZone("test", 0)
	now := time.Date(2026, time.August, 16, 23, 30, 0, 0, location)

	if got, want := durationUntilNextLocalDay(now), 30*time.Minute; got != want {
		t.Fatalf("durationUntilNextLocalDay() = %s, want %s", got, want)
	}
}

func TestCompileEventSubscriptionsGroupsByEventType(t *testing.T) {
	subscriptions := []ctdf.UserNotificationSubscription{
		{
			UserID:    "user-1",
			EventType: ctdf.EventTypeServiceAlertCreated,
			Values: ctdf.UserNotificationSubscriptionValues{
				ServiceAlertTypes: []string{string(ctdf.ServiceAlertTypeWarning)},
			},
		},
		{
			UserID:    "user-2",
			EventType: ctdf.EventTypeServiceAlertCreated,
			Values: ctdf.UserNotificationSubscriptionValues{
				ServiceAlertTypes: []string{string(ctdf.ServiceAlertTypeServiceSuspended)},
			},
		},
		{
			UserID:    "user-3",
			EventType: ctdf.EventTypeRealtimeJourneyCreated,
			Values: ctdf.UserNotificationSubscriptionValues{
				JourneyRef: "journey-1",
			},
		},
	}

	compiledSubscriptions := compileEventSubscriptions(subscriptions)

	if count := countCompiledEventSubscriptions(compiledSubscriptions); count != 3 {
		t.Fatalf("expected 3 compiled subscriptions, got %d", count)
	}
	if count := len(compiledSubscriptions[ctdf.EventTypeServiceAlertCreated]); count != 2 {
		t.Fatalf("expected 2 service alert subscriptions, got %d", count)
	}
	if count := len(compiledSubscriptions[ctdf.EventTypeRealtimeJourneyCreated]); count != 1 {
		t.Fatalf("expected 1 realtime journey subscription, got %d", count)
	}
}

func TestEventSubscriptionCacheForEventTypeReturnsCopy(t *testing.T) {
	compiledSubscriptions := compileEventSubscriptions([]ctdf.UserNotificationSubscription{
		{
			UserID:    "user-1",
			EventType: ctdf.EventTypeServiceAlertCreated,
			Values: ctdf.UserNotificationSubscriptionValues{
				ServiceAlertTypes: []string{string(ctdf.ServiceAlertTypeWarning)},
			},
		},
	})
	cache := newEventSubscriptionCache()
	cache.byEventType = compiledSubscriptions

	subscriptions := cache.ForEventType(ctdf.EventTypeServiceAlertCreated)
	if len(subscriptions) != 1 {
		t.Fatalf("expected 1 subscription, got %d", len(subscriptions))
	}

	subscriptions[0].UserID = "changed"

	subscriptions = cache.ForEventType(ctdf.EventTypeServiceAlertCreated)
	if subscriptions[0].UserID != "user-1" {
		t.Fatalf("expected cached subscription to be unchanged, got %s", subscriptions[0].UserID)
	}
}

func TestSubscriptionsForCommutePlansWatchRouteStopsJourneysAndPlatforms(t *testing.T) {
	commute := ctdf.UserCommute{PrimaryIdentifier: "commute-1", UserID: "user-1"}
	plans := []ctdf.JourneyPlan{{RouteItems: []ctdf.JourneyPlanRouteItem{{
		Type: ctdf.JourneyPlanRouteItemTypeJourney, OriginStopRef: "origin", DestinationStopRef: "destination",
		Journey: &ctdf.Journey{PrimaryIdentifier: "journey-1", ServiceRef: "service-1", Calls: ctdf.JourneyCallsFromLegs(
			&ctdf.JourneyPathItem{OriginStopRef: "origin", DestinationStopRef: "via"},
			&ctdf.JourneyPathItem{OriginStopRef: "via", DestinationStopRef: "destination"},
		)},
	}}}}

	subscriptions := subscriptionsForCommutePlans(commute, plans)
	if len(subscriptions) != 6 {
		t.Fatalf("commute subscriptions = %d, want 6", len(subscriptions))
	}
	for _, subscription := range subscriptions {
		if subscription.UserID != "user-1" || len(subscription.Values.JourneyRefs) != 1 || subscription.Values.JourneyRefs[0] != "journey-1" {
			t.Fatalf("unexpected commute subscription: %#v", subscription)
		}
	}
	platform := subscriptions[4]
	if len(platform.Values.PlatformStopRefs) != 1 || platform.Values.PlatformStopRefs[0] != "origin" {
		t.Fatalf("platform stops = %#v, want only boarding stop", platform.Values.PlatformStopRefs)
	}
}

func TestRefreshIndividualSubscription(t *testing.T) {
	cache := newEventSubscriptionCache()
	sub := ctdf.UserNotificationSubscription{PrimaryIdentifier: "rule", EventType: ctdf.EventTypeRealtimeJourneyCancelled, ServiceDate: "2026-12-19",
		Values: ctdf.UserNotificationSubscriptionValues{JourneyRef: "rail:42"}}
	other := sub
	other.PrimaryIdentifier = "other"
	cache.byEventType = compileEventSubscriptionsForDay([]ctdf.UserNotificationSubscription{sub, other}, time.Saturday)
	sub.EventType = ctdf.EventTypeRealtimeJourneyCreated
	for i := 0; i < 2; i++ {
		cache.replaceSubscription("rule", compileEventSubscriptionsForDay([]ctdf.UserNotificationSubscription{sub}, time.Saturday))
	}
	if old := cache.ForEventType(other.EventType); len(old) != 1 || old[0].PrimaryIdentifier != "other" {
		t.Fatal(old)
	}
	if fresh := cache.ForEventType(sub.EventType); len(fresh) != 1 || fresh[0].Program == nil {
		t.Fatal(fresh)
	}
	cache.replaceSubscription("rule", nil)
	if len(cache.ForEventType(sub.EventType)) != 0 {
		t.Fatal("deleted rule still cached")
	}
}

func TestNotificationURLUsesSelectedRun(t *testing.T) {
	rule := ctdf.UserNotificationSubscription{ServiceDate: "2026-12-19", Values: ctdf.UserNotificationSubscriptionValues{JourneyRef: "rail:42"}}
	if got := notificationTargetURL(&ctdf.Event{Type: ctdf.EventTypeServiceAlertCreated}, rule); got != "/journeys/rail:42?date=2026-12-19" {
		t.Fatal(got)
	}
}

func BenchmarkMonitorMatching(b *testing.B) {
	cache := newEventSubscriptionCache()
	kind := ctdf.EventTypeRealtimeJourneyDelayed
	for i := range 1000 {
		rule := ctdf.UserNotificationSubscription{EventType: kind, Values: ctdf.UserNotificationSubscriptionValues{JourneyRef: strconv.Itoa(i)}}
		if err := rule.Compile(); err != nil {
			b.Fatal(err)
		}
		cache.byEventType[kind] = append(cache.byEventType[kind], rule)
	}
	event := ctdf.Event{Type: kind, Body: map[string]any{"Journey": map[string]any{"PrimaryIdentifier": "123"}}}
	cache.indexJourneys()
	b.ResetTimer()
	for b.Loop() {
		for _, rule := range cache.matchingRules(kind, "123") {
			if _, err := expr.Run(rule.Program, event); err != nil {
				b.Fatal(err)
			}
		}
	}
}
