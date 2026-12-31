package routes

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gofiber/fiber/v2"
	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataaggregator"
	"github.com/travigo/travigo/pkg/dataaggregator/source/databaselookup"
	"github.com/travigo/travigo/pkg/realtime/realtimestore"
	"github.com/travigo/travigo/pkg/redis_client"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestProviderNeutralWorkingDatedRoute(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("independent generic provider and timetable", func(mt *mtest.T) {
		useMockReferences(mt)
		server := miniredis.RunT(mt.T)
		client := redis.NewClient(&redis.Options{Addr: server.Addr()})
		defer client.Close()
		oldClient := redis_client.Client
		redis_client.Client = client
		defer func() { redis_client.Client = oldClient }()
		oldAggregator := dataaggregator.GlobalAggregator
		dataaggregator.GlobalAggregator = dataaggregator.Aggregator{}
		dataaggregator.GlobalAggregator.RegisterSource(databaselookup.Source{})
		defer func() { dataaggregator.GlobalAggregator = oldAggregator }()
		app := fiber.New()
		app.Get("/core/journeys/:identifier", getJourney)

		const owner, target, previous = "gb-rail-P95449:261214:P", "gb-rail-SYN002:261214:P", "gb-rail-SYN000:261214:P"
		date, _ := time.Parse(ctdf.YearMonthDayFormat, "2026-12-16")
		tomorrow := date.AddDate(0, 0, 1)
		todayStr := date.Format(ctdf.YearMonthDayFormat)
		tomorrowStr := tomorrow.Format(ctdf.YearMonthDayFormat)
		now := time.Now().Add(-time.Minute)
		// No RID, TrainUID, or Darwin mapping is involved for either endpoint.
		status := &ctdf.RealtimeJourney{PrimaryIdentifier: "mock-operator-status", JourneyRunDate: ctdf.DateOf(tomorrow), Cancelled: true, ModificationDateTime: now,
			Journey: &ctdf.Journey{PrimaryIdentifier: target}}
		raw, err := json.Marshal(status)
		if err != nil {
			mt.Fatal(err)
		}
		server.Set("realtime-journey:details/"+status.PrimaryIdentifier, string(raw))
		server.Set("realtime-journey:mapping:travigo-journeyid:"+target, status.PrimaryIdentifier)
		schedule := func(ref string, day time.Time) bson.D {
			return bson.D{
				{Key: "primaryidentifier", Value: ref},
				{Key: "departuretime", Value: time.Date(0, 1, 1, 0, 13, 0, 0, time.UTC)},
				{Key: "departuretimezone", Value: "Europe/London"}, {Key: "destinationdisplay", Value: "Cambridge"},
				{Key: "calls", Value: []ctdf.JourneyCall{{StopRef: "brighton", Start: true}}},
				{Key: "availability", Value: workingCalendar(day.Weekday().String())},
			}
		}
		from := realtimestore.WorkingRun{Ref: owner, Date: todayStr}
		to := realtimestore.WorkingRun{Ref: target, Date: tomorrowStr}
		saveFact := func(id string, from, to realtimestore.WorkingRun, loc string, removed bool, tick int) {
			if err := realtimestore.SaveWorkingFact(mt.Context(), realtimestore.WorkingFact{
				Provider: "mock-operator", SourceID: id, From: from, To: to, Location: loc, Withdrawn: removed,
				ObservedAt: now.Add(time.Duration(tick) * time.Second), ValidUntil: now.Add(time.Hour),
			}, time.Now()); err != nil {
				mt.Fatal(err)
			}
		}
		saveFact("follows", from, realtimestore.WorkingRun{}, "BRGHTN", false, 0)
		saveFact("previous", realtimestore.WorkingRun{Ref: previous, Date: todayStr}, from, "CAMBDGE", false, 0)
		request := func(only bool, active, removed, conflict bool) map[string]any {
			reply(mt, "journeys", bson.D{
				{Key: "primaryidentifier", Value: owner}, {Key: "previousjourneyref", Value: "older-timetable"},
				{Key: "availability", Value: workingCalendar("Wednesday")}, {Key: "calls", Value: bson.A{}},
			})
			if !only {
				reply(mt, "operators")
				reply(mt, "services")
			}
			docs := []bson.D{schedule(previous, date)}
			if active && !conflict {
				docs = append(docs, schedule(target, tomorrow))
			}
			reply(mt, "journeys", docs...)
			reply(mt, "stops", bson.D{{Key: "primaryidentifier", Value: "brighton"}, {Key: "primaryname", Value: "Brighton"}})
			reply(mt, "service_alerts")
			url := "/core/journeys/" + owner + "?date=" + todayStr + "&view=web"
			if only {
				url += "&realtime_only=true"
			}
			res, err := app.Test(httptest.NewRequest("GET", url, nil))
			if err != nil {
				mt.Fatal(err)
			}
			defer res.Body.Close()
			var body map[string]any
			if err := json.NewDecoder(res.Body).Decode(&body); err != nil || res.StatusCode != 200 {
				mt.Fatalf("GET: %d %v %+v", res.StatusCode, err, body)
			}
			realtime := body
			if !only {
				if body["PreviousJourneyRef"] != "older-timetable" {
					mt.Fatalf("timetable link must remain distinct: %+v", body)
				}
				v, ok := body["RealtimeJourney"].(map[string]any)
				if !ok {
					mt.Fatalf("missing realtime overlay: %+v", body)
				}
				realtime = v
			}
			if realtime["PreviousJourneyRef"] != previous || realtime["PreviousJourneyDate"] != todayStr {
				mt.Fatalf("missing previous: %+v", realtime)
			}
			if active && !conflict {
				next, ok := realtime["NextWorking"].(map[string]any)
				if !ok || realtime["NextJourneyRef"] != target || realtime["NextJourneyDate"] != tomorrowStr ||
					next["ScheduledDeparture"] != tomorrowStr+"T00:13:00Z" || next["Origin"] != "Brighton" {
					mt.Fatalf("invalid overnight summary: %+v", realtime)
				}
				live, _ := next["Live"].(map[string]any)
				if live["Status"] != "cancelled" {
					mt.Fatalf("target train cancellation lost: %+v", next)
				}
			} else if realtime["NextJourneyRef"] != nil {
				mt.Fatalf("unexpected next working: %+v", realtime)
			}
			if removed {
				tombstones, _ := realtime["RemovedWorkings"].([]any)
				if len(tombstones) != 2 {
					mt.Fatalf("expected both precisely scoped withdrawals: %+v", realtime)
				}
				expected := map[string]string{target: "BRGHTN", "other-ref": "OTHER"}
				for _, row := range tombstones {
					match, _ := row.(map[string]any)
					ref, _ := match["JourneyRef"].(string)
					if expected[ref] == "" || match["JourneyDate"] != tomorrowStr || match["Location"] != expected[ref] {
						mt.Fatalf("incorrect withdrawal: %+v", match)
					}
					delete(expected, ref)
				}
			}
			return realtime
		}
		request(false, false, false, false) // canonical pending assertion
		saveFact("follows", from, to, "BRGHTN", false, 1)
		request(false, true, false, false)
		request(true, true, false, false) // existing polling endpoint, no new requests
		other := realtimestore.WorkingRun{Ref: "other-ref", Date: tomorrowStr}
		saveFact("conflict", from, other, "OTHER", false, 2)
		request(false, true, false, true) // independent previous survives
		saveFact("conflict", from, realtimestore.WorkingRun{}, "OTHER", true, 3)
		saveFact("follows", from, to, "BRGHTN", true, 3)
		request(false, false, true, false)
	})
}
