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
	"github.com/travigo/travigo/pkg/redis_client"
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
	at := time.Date(1, 1, 1, 12, 0, 0, 0, time.UTC)
	var legs []ctdf.MonitorLeg
	for i, ref := range []string{"bus", "train"} {
		start := at.Add(time.Duration(i) * 32 * time.Minute)
		origin, dest := string(rune('a'+i)), string(rune('b'+i))
		j := ctdf.Journey{PrimaryIdentifier: ref, ServiceRef: "s", DepartureTimezone: "UTC", DepartureTime: start, Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{OriginStopRef: origin, DestinationStopRef: dest, OriginDepartureTime: start, DestinationArrivalTime: start.Add(30 * time.Minute)})}
		if _, err := db.Collection(database.JourneysCollectionName).InsertOne(ctx, j); err != nil {
			t.Fatal(err)
		}
		legs = append(legs, ctdf.MonitorLeg{JourneyRef: ref, ServiceDate: day, Origin: origin, Destination: dest, Alight: 1, ChangeSeconds: i * 180})
	}
	app := fiber.New()
	user := "first"
	app.Use(func(c *fiber.Ctx) error { c.Locals("account_userid", user); return c.Next() })
	JourneyMonitorRouter(app.Group("/trip"))
	check := func(method string, status int) {
		t.Helper()
		b, _ := json.Marshal(ctdf.JourneyMonitor{Legs: legs})
		req := httptest.NewRequest(method, "/trip/", bytes.NewReader(b))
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
	check("PUT", 200)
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
	user = "second"
	check("GET", 204)
	check("DELETE", 204)
	user = "first"
	check("GET", 200)
	if err := redis_client.Client.Close(); err != nil {
		t.Fatal(err)
	}
	check("GET", 503)
	check("DELETE", 204)
	check("GET", 204)
}
