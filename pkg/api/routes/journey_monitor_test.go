package routes

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gofiber/fiber/v2"
	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataaggregator/source/journeyplanner"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/realtime/journeyperformance"
	"github.com/travigo/travigo/pkg/realtime/realtimestore"
	"github.com/travigo/travigo/pkg/redis_client"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func TestInvalidArrivalQueries(t *testing.T) {
	app := fiber.New()
	app.Get("/:origin/:destination", getPlanBetweenStops)
	for _, q := range []string{"bad", "2026-12-20T18:00:00Z&datetime=2026-12-20T17:00:00Z", "2026-12-20T18:00:00Z&max_journey_duration_minutes=1441"} {
		resp, err := app.Test(httptest.NewRequest("GET", "/a/b?arrive_by="+q, nil))
		if err != nil || resp.StatusCode != 400 {
			t.Fatalf("%s: %v %v", q, resp, err)
		}
		resp.Body.Close()
	}
}
func TestMonitorAccountLifecycle(t *testing.T) {
	uri := os.Getenv("TRAVIGO_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("set TRAVIGO_TEST_MONGODB_URI")
	}
	ctx := context.Background()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Disconnect(ctx)
	db := client.Database(fmt.Sprintf("monitor_test_%d", time.Now().UnixNano()))
	defer db.Drop(ctx)
	old, oldRedis := database.Instance, redis_client.Client
	database.Instance = &database.MongoInstance{Client: client, Database: db}
	redis_client.Client = redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	defer func() { redis_client.Client.Close(); database.Instance, redis_client.Client = old, oldRedis }()
	day := time.Now().UTC().AddDate(0, 0, 1).Format(time.DateOnly)
	at := ctdf.ServiceTimeAt(12, 0, 0)
	for collection, records := range map[string][]any{
		"operators": {ctdf.Operator{PrimaryIdentifier: "op", PrimaryName: "Example Travel"}},
		"services": {
			ctdf.Service{PrimaryIdentifier: "service-bus", OtherIdentifiers: []string{"bus"}, ServiceName: "X5", TransportType: ctdf.TransportTypeBus, OperatorRef: "op"},
			ctdf.Service{PrimaryIdentifier: "train", ServiceName: "Airport Express", TransportType: ctdf.TransportTypeRail, OperatorRef: "op"},
		},
		"stops": {ctdf.Stop{PrimaryIdentifier: "a", PrimaryName: "Start"}, ctdf.Stop{PrimaryIdentifier: "b", PrimaryName: "Change"}, ctdf.Stop{PrimaryIdentifier: "c", PrimaryName: "End"}},
	} {
		if _, err := db.Collection(collection).InsertMany(ctx, records); err != nil {
			t.Fatal(err)
		}
	}
	var legs []ctdf.MonitorLeg
	for i, ref := range []string{"bus", "train"} {
		start := at.Add(time.Duration(i) * 32 * time.Minute)
		origin, dest := string(rune('a'+i)), string(rune('b'+i))
		j := ctdf.Journey{PrimaryIdentifier: ref, ServiceRef: ref, DepartureTimezone: "UTC", DepartureTime: start, Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{OriginStopRef: origin, DestinationStopRef: dest, OriginDepartureTime: start, DestinationArrivalTime: start.Add(30 * time.Minute)})}
		if _, err := db.Collection(database.JourneysCollectionName).InsertOne(ctx, j); err != nil {
			t.Fatal(err)
		}
		runDate, _ := time.Parse(time.DateOnly, day)
		live := &ctdf.RealtimeJourney{PrimaryIdentifier: "live-" + ref, Journey: &j, JourneyRunDate: ctdf.DateOf(runDate), ModificationDateTime: time.Now(), VehicleRef: "vehicle-" + ref, TimeoutDurationMinutes: 60}
		if err := realtimestore.SaveRealtimeJourney(ctx, live); err != nil {
			t.Fatal(err)
		}
		if ref == "train" {
			if err := realtimestore.UpdateRailDetailedAllocation(ctx, live.PrimaryIdentifier, ctdf.JourneyDetailedRail{Trains: []ctdf.RailTrain{{ID: "720522", FleetID: "720"}, {ID: "720123", FleetID: "720"}}}); err != nil {
				t.Fatal(err)
			}
		}
		legs = append(legs, ctdf.MonitorLeg{JourneyRef: ref, ServiceDate: day, Origin: origin, Destination: dest, Alight: 1, ChangeSeconds: i * 180})
	}
	app := fiber.New()
	user := "first"
	app.Use(func(c *fiber.Ctx) error { c.Locals("account_userid", user); return c.Next() })
	JourneyMonitorRouter(app.Group("/trip"))
	check := func(method string, status int, historyID ...string) {
		t.Helper()
		b, _ := json.Marshal(ctdf.JourneyMonitor{Legs: legs})
		target := "/trip/"
		if len(historyID) > 0 {
			target += "?historyId=" + historyID[0]
		}
		req := httptest.NewRequest(method, target, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		res, err := app.Test(req, 10000)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != status {
			t.Fatalf("%s returned %d", method, res.StatusCode)
		}
		if status == 200 {
			var body struct{ Legs []journeyplanner.LegStatus }
			if err := json.NewDecoder(res.Body).Decode(&body); err != nil || len(body.Legs) != 2 || !body.Legs[1].MissedConnection || body.Legs[0].Arrival.Hour() != 12 {
				t.Fatalf("status %+v %v", body, err)
			}
		}
	}
	history := func(want int) []historyEntry {
		t.Helper()
		res, err := app.Test(httptest.NewRequest("GET", "/trip/history", nil))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var entries []historyEntry
		if err := json.NewDecoder(res.Body).Decode(&entries); err != nil || len(entries) != want || res.StatusCode != 200 {
			t.Fatalf("history want %d got %+v %v", want, entries, err)
		}
		return entries
	}
	check("PUT", 200)
	check("PUT", 200)
	original := history(1)[0]
	firstLeg := original.Legs[0]
	if firstLeg.ScheduleFingerprint == "" || firstLeg.ScheduledArrival.IsZero() {
		t.Fatal("missing timetable identity")
	}
	when := firstLeg.ScheduledArrival
	observation := journeyperformance.ObservedStop{CallIndex: 1, StopRef: "b", ScheduleFingerprint: firstLeg.ScheduleFingerprint, Arrival: &journeyperformance.StopTime{ScheduledAt: when, ActualAt: when.Add(4 * time.Minute), EvidenceClass: journeyperformance.EvidenceForecast}}
	if _, err := db.Collection(journeyperformance.CollectionName).InsertOne(ctx, journeyperformance.RunPerformance{RunID: "bus:" + day, ObservedStops: map[string]journeyperformance.ObservedStop{journeyperformance.CallKey(1, firstLeg.ScheduleFingerprint): observation}}); err != nil {
		t.Fatal(err)
	}
	if got := history(1)[0].Legs[0].Arrival; got == nil || got.Evidence != "forecast" || !got.At.Equal(observation.Arrival.ActualAt) {
		t.Fatalf("observation: %+v", got)
	}
	stored, err := db.Collection("user_journey_history").FindOne(ctx, bson.M{"_id": original.ID}).Raw()
	if err != nil {
		t.Fatal(err)
	}
	first := stored.Lookup("legs", "0").Document()
	if first.Lookup("origin").Type != 0 || first.Lookup("destination").Type != 0 || first.Lookup("board").AsInt64() != 0 || first.Lookup("alight").AsInt64() != 1 {
		t.Fatalf("unexpected snapshot stops: %v", first)
	}
	if _, err := db.Collection("user_journey_monitors").UpdateOne(ctx, bson.M{"userid": user}, bson.M{"$set": bson.M{"expiresat": time.Now().Add(-time.Minute)}}); err != nil {
		t.Fatal(err)
	}
	check("GET", 204)
	history(1)
	bus, train := original.Legs[0], original.Legs[1]
	if bus.JourneyRef != "bus" || bus.TransportType != ctdf.TransportTypeBus || bus.OperatorName != "Example Travel" || bus.OriginName != "Start" || bus.DestinationName != "Change" || bus.VehicleRef != "vehicle-bus" || train.DestinationName != "End" || len(train.Trains) != 2 || train.Trains[0] != (historyTrain{Class: "720", Unit: "720522"}) {
		t.Fatalf("snapshot %+v", original)
	}
	amended := ctdf.Journey{PrimaryIdentifier: "darwin-amendment:" + day + ":bus", Expiry: time.Now().Add(time.Hour), DepartureTime: at, Calls: ctdf.JourneyCallsFromLegs(
		&ctdf.JourneyPathItem{OriginStopRef: "a", DestinationStopRef: "extra", OriginDepartureTime: at, DestinationArrivalTime: at.Add(10 * time.Minute)},
		&ctdf.JourneyPathItem{OriginStopRef: "extra", DestinationStopRef: "b", OriginDepartureTime: at.Add(11 * time.Minute), DestinationArrivalTime: at.Add(30 * time.Minute)},
	)}
	if _, err := db.Collection(database.JourneysCollectionName).InsertOne(ctx, amended); err != nil {
		t.Fatal(err)
	}
	legs[0].AmendedPath = true
	legs[0].Alight = 2
	check("PUT", 200)
	check("GET", 200)
	legs[0].Alight = 100
	check("PUT", 422)
	check("GET", 200)
	stale, err := app.Test(httptest.NewRequest("DELETE", "/trip/?historyId="+original.ID, nil))
	if err != nil {
		t.Fatal(err)
	}
	stale.Body.Close()
	if stale.StatusCode != 409 {
		t.Fatalf("stale undo returned %d", stale.StatusCode)
	}
	check("GET", 200)
	check("DELETE", 409)
	check("GET", 200)
	current := history(2)[0]
	if current.Legs[0].Arrival != nil || current.Legs[0].ScheduleFingerprint == firstLeg.ScheduleFingerprint {
		t.Fatal("amendment reused old call evidence")
	}
	check("DELETE", 204, current.ID+"&keepHistory=true")
	check("GET", 204)
	history(2)
	legs[0].Alight = 2
	check("PUT", 200)
	history(2)
	user = "second"
	history(0)
	check("GET", 204)
	check("DELETE", 204)
	user = "first"
	check("GET", 200)
	if err := redis_client.Client.Close(); err != nil {
		t.Fatal(err)
	}
	check("GET", 503)
	if _, err := db.Collection(database.JourneysCollectionName).DeleteMany(ctx, bson.M{}); err != nil {
		t.Fatal(err)
	}
	check("DELETE", 204, current.ID)
	check("GET", 204)
	if _, err := db.Collection("services").DeleteMany(ctx, bson.M{}); err != nil {
		t.Fatal(err)
	}
	got := history(1)[0]
	if got.Legs[0].ServiceRef != "service-bus" || got.Legs[0].ServiceName != "X5" || got.Legs[1].ServiceRef != "train" || got.Legs[1].ServiceName != "Airport Express" {
		t.Fatalf("missing service snapshot after deletion: %+v", got.Legs)
	}
	if got.ID != original.ID || got.Legs[0].VehicleRef != "vehicle-bus" {
		t.Fatalf("previous trip lost: %+v", got)
	}

	// A stale tab can still undo its own snapshot after TTL cleanup.
	undoExpired := func() {
		t.Helper()
		res, err := app.Test(httptest.NewRequest("DELETE", "/trip/?historyId="+original.ID, nil))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 204 {
			t.Fatalf("expired undo returned %d", res.StatusCode)
		}
	}
	user = "second"
	undoExpired()
	user = "first"
	history(1)
	undoExpired()
	history(0)

	// Pagination is stable even if all saved timestamps are identical.
	savedAt := time.Now().UTC().Truncate(time.Millisecond)
	for i := range 51 {
		entry := historyEntry{ID: fmt.Sprintf("%064d", i), UserID: user, SavedAt: savedAt, Legs: []historyLeg{{ScheduledArrival: savedAt.Add(-time.Hour)}}}
		if _, err := db.Collection("user_journey_history").InsertOne(ctx, entry); err != nil {
			t.Fatal(err)
		}
	}
	page := history(50)
	last := page[49]
	response, err := app.Test(httptest.NewRequest("GET", "/trip/history?after="+last.ID+"&savedAt="+last.SavedAt.Format(time.RFC3339Nano), nil))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var rest []historyEntry
	if err := json.NewDecoder(response.Body).Decode(&rest); err != nil || len(rest) != 1 || rest[0].ID != fmt.Sprintf("%064d", 0) {
		t.Fatalf("next page %+v %v", rest, err)
	}
	mutate := func(method, path string, want int) {
		t.Helper()
		res, err := app.Test(httptest.NewRequest(method, "/trip/history/"+path, nil))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != want {
			t.Fatalf("%s %s: %d", method, path, res.StatusCode)
		}
	}
	user = "second"
	mutate("PUT", last.ID+"/completed", 404)
	mutate("DELETE", "all", 204)
	user = "first"
	mutate("PUT", last.ID+"/completed", 200)
	if !history(50)[49].Completed {
		t.Fatal("missing completed trip")
	}
	mutate("DELETE", last.ID, 204)
	history(50)
	mutate("DELETE", "all?before=bad", 400)
	mutate("DELETE", "all", 204)
	history(0)
}
