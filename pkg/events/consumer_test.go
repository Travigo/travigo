package events

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/adjust/rmq/v5"
	"github.com/alicebob/miniredis/v2"
	"github.com/expr-lang/expr"
	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/realtime/realtimestore"
	"github.com/travigo/travigo/pkg/redis_client"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestPublishedJourneySnapshotsPreserveNotifications(t *testing.T) {
	useNotificationTestDataSource(t)
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	connection := rmq.NewTestConnection()
	oldClient, oldConnection := redis_client.Client, redis_client.QueueConnection
	redis_client.Client, redis_client.QueueConnection = client, connection
	t.Cleanup(func() {
		redis_client.Client, redis_client.QueueConnection = oldClient, oldConnection
		_ = client.Close()
	})

	day := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	clock := time.Date(0, 1, 1, 12, 0, 0, 0, time.UTC)
	journey := &ctdf.RealtimeJourney{
		PrimaryIdentifier: "realtime", JourneyRunDate: day,
		Journey: &ctdf.Journey{
			PrimaryIdentifier: "schedule", DestinationDisplay: "London", DepartureTime: clock,
			Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{
				OriginStopRef: "origin", DestinationStopRef: "dest",
				OriginDepartureTime: clock, DestinationArrivalTime: clock.Add(10 * time.Minute),
				Track:           []ctdf.Location{{Type: "Point", Coordinates: []float64{0, 51}}},
				DestinationStop: &ctdf.Stop{PrimaryName: "Full stop document"},
			}),
		},
		Stops: map[string]*ctdf.RealtimeJourneyStops{
			"dest@1": {StopRef: "dest", JourneyStopIndex: 1, ArrivalTime: day.Add(12*time.Hour + 10*time.Minute)},
		},
	}
	ctx := context.Background()
	if err := realtimestore.SaveRealtimeJourney(ctx, journey); err != nil {
		t.Fatal(err)
	}
	journey.ActivelyTracked, journey.Cancelled, journey.SuppressFromDepartures = true, true, true
	journey.ReplacedByJourneyRef = "replacement"
	journey.VehicleLocationDescription = "Approaching Cambridge"
	journey.NextStopRef, journey.NextStopIndex = "dest", 1
	journey.NextStop = &ctdf.Stop{PrimaryName: "Cambridge"}
	journey.Stops["dest@1"].Platform = "2"
	journey.Stops["dest@1"].ArrivalTime = day.Add(12*time.Hour + 15*time.Minute)
	if err := realtimestore.SaveRealtimeJourney(ctx, journey); err != nil {
		t.Fatal(err)
	}
	journey.Stops["dest@1"].Platform = "3"
	if err := realtimestore.SaveRealtimeJourney(ctx, journey); err != nil {
		t.Fatal(err)
	}
	if len(journey.Journey.Calls[0].Outgoing.Track) == 0 || journey.Journey.Calls[1].Stop == nil {
		t.Fatal("event compaction changed the live journey")
	}

	fullJSON, err := json.Marshal(journey)
	if err != nil {
		t.Fatal(err)
	}
	var fullBody map[string]interface{}
	if err := json.Unmarshal(fullJSON, &fullBody); err != nil {
		t.Fatal(err)
	}
	fullJourney := fullBody["Journey"].(map[string]interface{})
	delete(fullJourney, "Calls")
	fullJourney["Path"] = []interface{}{
		map[string]interface{}{"OriginStopRef": "origin", "DestinationStopRef": "dest"},
	}
	notifications := rmq.NewTestQueue("notify")
	consumer := &EventsBatchConsumer{NotifyQueue: notifications, Subscriptions: newEventSubscriptionCache()}
	seen := map[ctdf.EventType]bool{}
	for _, payload := range connection.GetDeliveries("events-queue") {
		var compact ctdf.Event
		if err := json.Unmarshal([]byte(payload), &compact); err != nil {
			t.Fatal(err)
		}
		seen[compact.Type] = true
		subscription := ctdf.UserNotificationSubscription{
			EventType: compact.Type, UserID: "user",
			Values: ctdf.UserNotificationSubscriptionValues{JourneyRef: "schedule", PlatformStopRefs: []string{"dest"}},
		}
		if err := subscription.Compile(); err != nil {
			t.Fatal(err)
		}
		matches, err := expr.Run(subscription.Program, compact)
		if err != nil || matches != true {
			t.Fatalf("compact %s no longer matches: %v (%v)", compact.Type, matches, err)
		}
		full := compact
		if nested, ok := compact.Body.(map[string]interface{})["RealtimeJourney"]; ok && nested != nil {
			body := map[string]interface{}{}
			for key, value := range compact.Body.(map[string]interface{}) {
				body[key] = value
			}
			body["RealtimeJourney"] = fullBody
			full.Body = body
		} else {
			full.Body = fullBody
		}
		if got, want := GetNotificationData(&compact, subscription), GetNotificationData(&full, subscription); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s notification changed: got %+v, want %+v", compact.Type, got, want)
		}
		if got, want := notificationTargetURL(&compact, subscription), notificationTargetURL(&full, subscription); got != want {
			t.Fatalf("%s link changed: %s != %s", compact.Type, got, want)
		}
		consumer.Subscriptions.byEventType[compact.Type] = []ctdf.UserNotificationSubscription{subscription}
		fullPayload, err := json.Marshal(full)
		if err != nil {
			t.Fatal(err)
		}
		compactDelivery, legacyDelivery := rmq.NewTestDeliveryString(payload), rmq.NewTestDeliveryString(string(fullPayload))
		consumer.Consume(rmq.Deliveries{compactDelivery, legacyDelivery})
		if compactDelivery.State != rmq.Acked || legacyDelivery.State != rmq.Acked {
			t.Fatal("compact or legacy event was not acknowledged")
		}
	}
	if len(seen) != 9 || len(notifications.LastDeliveries) != 18 {
		t.Fatalf("covered %d event types and sent %d notifications, want 9 and 18", len(seen), len(notifications.LastDeliveries))
	}

	unsubscribed := rmq.NewTestDeliveryString(`{"Type":"unused","Body":{"large":"ignored"}}`)
	consumer.Consume(rmq.Deliveries{unsubscribed})
	if unsubscribed.State != rmq.Acked || len(notifications.LastDeliveries) != 18 {
		t.Fatal("unsubscribed event was not discarded and acknowledged")
	}
}

func TestBackgroundDelayExtendsMonitorFromScheduledEnd(t *testing.T) {
	mock := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mock.Run("final leg", func(mt *mtest.T) {
		old := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		defer func() { database.Instance = old }()
		day := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
		trip := ctdf.JourneyMonitor{ID: "monitor-id", ScheduledEnd: day, ExpiresAt: day.Add(time.Hour), Legs: []ctdf.MonitorLeg{{JourneyRef: "first"}, {JourneyRef: "last", ServiceDate: "2026-12-23"}}}
		mt.AddMockResponses(mtest.CreateSuccessResponse(bson.E{Key: "n", Value: 1}, bson.E{Key: "nModified", Value: 0}))
		for _, rule := range trip.Subscriptions() {
			if rule.MonitorArrival.IsZero() {
				continue
			}
			if rule.EventType != ctdf.EventTypeRealtimeJourneyDelayed || rule.Values.JourneyRef != "last" {
				mt.Fatal("wrong delay rule")
			}
			if err := extendDelayedMonitor(rule, ctdf.Event{Body: map[string]any{"DelaySeconds": float64(5400)}}); err != nil {
				mt.Fatal(err)
			}
		}
		event := mt.GetStartedEvent()
		if event == nil {
			mt.Fatal("no extension")
		}
		update := event.Command.Lookup("updates", "0", "u", "$max", "expiresat")
		if update.DateTime() != day.Add(150*time.Minute).UnixMilli() {
			mt.Fatalf("expiry %v", update)
		}
	})
}

func TestConnectionRiskNotification(t *testing.T) {
	mock := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mock.Run("late feeder", func(mt *mtest.T) {
		oldDB, oldRedis := database.Instance, redis_client.Client
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(mt.T).Addr()})
		redis_client.Client = client
		mt.Cleanup(func() { client.Close(); database.Instance = oldDB; redis_client.Client = oldRedis })
		day := time.Now().UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
		date := day.Format(time.DateOnly)
		start := time.Date(1, 1, 1, 12, 0, 0, 0, time.UTC)
		monitor := ctdf.JourneyMonitor{ID: "monitor-1", UserID: "account", ExpiresAt: day.Add(16 * time.Hour)}
		var docs []bson.D
		for i, ref := range []string{"bus", "train"} {
			origin, dest := string(rune('a'+i)), string(rune('b'+i))
			departure := start.Add(time.Duration(i) * 35 * time.Minute)
			j := ctdf.Journey{PrimaryIdentifier: ref, DepartureTime: departure, DepartureTimezone: "UTC", Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{OriginStopRef: origin, DestinationStopRef: dest, OriginDepartureTime: departure, DestinationArrivalTime: departure.Add(30 * time.Minute)})}
			data, err := bson.Marshal(j)
			if err != nil {
				mt.Fatal(err)
			}
			var doc bson.D
			if err := bson.Unmarshal(data, &doc); err != nil {
				mt.Fatal(err)
			}
			docs = append(docs, doc)
			monitor.Legs = append(monitor.Legs, ctdf.MonitorLeg{JourneyRef: ref, ServiceDate: date, Origin: origin, Destination: dest, Alight: 1, ChangeSeconds: 120})
			if i == 0 {
				run := &ctdf.RealtimeJourney{Journey: &j, PrimaryIdentifier: "live", JourneyRunDate: day, ModificationDateTime: time.Now()}
				run.SetRealtimeStop(&ctdf.RealtimeJourneyStops{StopRef: dest, JourneyStopIndex: 1, ArrivalTime: day.Add(12*time.Hour + 34*time.Minute)})
				if err := realtimestore.SaveRealtimeJourney(mt.Context(), run); err != nil {
					mt.Fatal(err)
				}
			}
		}
		notifications := rmq.NewTestQueue("notify")
		cache := newEventSubscriptionCache()
		cache.replaceSubscription(monitor.ID, compileEventSubscriptions(monitor.Subscriptions()))
		consumer := EventsBatchConsumer{NotifyQueue: notifications, Subscriptions: cache}
		for _, index := range []int{2, 1} {
			mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+".journeys", mtest.FirstBatch, docs...), mtest.CreateCursorResponse(0, mt.DB.Name()+".service_alerts", mtest.FirstBatch))
			payload, _ := json.Marshal(ctdf.Event{Type: ctdf.EventTypeRealtimeJourneyDelayed, Body: bson.M{"RealtimeJourney": bson.M{"Journey": bson.M{"PrimaryIdentifier": "bus"}, "JourneyRunDate": day}, "DelayChanges": [][2]int{{index, 240}}, "MonitorOnly": true}})
			if err := consumer.process(string(payload)); err != nil {
				mt.Fatal(err)
			}
			if index == 2 && len(notifications.LastDeliveries) > 0 {
				mt.Fatal("delay beyond passenger destination sent")
			}
		}
		if len(notifications.LastDeliveries) != 1 {
			mt.Fatalf("notifications: %v", notifications.LastDeliveries)
		}
		var n ctdf.Notification
		if err := json.Unmarshal([]byte(notifications.LastDeliveries[0]), &n); err != nil || n.Title != "Connection at risk" || n.TargetUser != "account" {
			mt.Fatalf("%+v %v", n, err)
		}
	})
}
