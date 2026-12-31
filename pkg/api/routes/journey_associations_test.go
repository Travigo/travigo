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
	"github.com/travigo/travigo/pkg/redis_client"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func workingCalendar(day string) *ctdf.Availability {
	return &ctdf.Availability{Match: []ctdf.AvailabilityRule{{Type: ctdf.AvailabilityDayOfWeek, Value: day}}}
}

func TestJourneyWorkingDetail(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("dated working", func(mt *mtest.T) {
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

		// Synthetic candidates on the example URL; no claim about the live feed.
		const id = "gb-rail-P95444:261214:P"
		wed, tue := workingCalendar("Wednesday"), workingCalendar("Tuesday")
		excluded := workingCalendar("Wednesday")
		excluded.Exclude = []ctdf.AvailabilityRule{{Type: ctdf.AvailabilityDate, Value: "2026-12-16"}}
		links := []ctdf.JourneyAssociation{
			{JourneyRefs: []string{"before"}, Rules: []ctdf.JourneyAssociationRule{{Availability: tue, DayOffset: 1, Continuation: true, Priority: 1}}},
			{Next: true, JourneyRefs: []string{"permanent", "overlay"}, Rules: []ctdf.JourneyAssociationRule{{Availability: wed, Continuation: true, Priority: 1}}},
			{Next: true, JourneyRefs: []string{"irrelevant"}, Rules: []ctdf.JourneyAssociationRule{{Availability: tue, Continuation: true, Priority: 1}}},
		}
		for _, query := range []string{"&view=web", "&view=web&path_format=calls", ""} {
			mt.ClearEvents()
			reply(mt, "journeys", bson.D{
				{Key: "primaryidentifier", Value: id}, {Key: "otheridentifiers", Value: bson.M{"TrainUID": "P95444"}},
				{Key: "workingassociations", Value: links}, {Key: "availability", Value: wed}, {Key: "calls", Value: bson.A{}},
			})
			reply(mt, "journeys",
				bson.D{{Key: "primaryidentifier", Value: "before"}, {Key: "availability", Value: tue}},
				bson.D{{Key: "primaryidentifier", Value: "permanent"}, {Key: "availability", Value: excluded}},
				bson.D{{Key: "primaryidentifier", Value: "overlay"}, {Key: "availability", Value: wed}},
			)
			if query != "" {
				reply(mt, "service_alerts")
			}
			reply(mt, "journeys") // no Darwin amendment
			reply(mt, "operators")
			reply(mt, "services")
			response, err := app.Test(httptest.NewRequest("GET", "/core/journeys/"+id+"?date=2026-12-16"+query, nil))
			if err != nil {
				mt.Fatal(err)
			}
			var got map[string]any
			err = json.NewDecoder(response.Body).Decode(&got)
			response.Body.Close()
			if err != nil || response.StatusCode != 200 {
				mt.Fatalf("GET: %d %v %v", response.StatusCode, err, got)
			}
			if got["PreviousJourneyRef"] != "before" || got["PreviousJourneyDate"] != "2026-12-15" || got["NextJourneyRef"] != "overlay" || got["NextJourneyDate"] != "2026-12-16" || got["WorkingAssociations"] != nil {
				mt.Fatalf("wrong response for %q: %v", query, got)
			}
			events := mt.GetAllStartedEvents()
			expectedCommands := 5
			if query != "" {
				expectedCommands++
			}
			if len(events) != expectedCommands {
				mt.Fatalf("expected only the batched calendar and optional alert queries, got %d total", len(events))
			}
			ids, err := events[1].Command.Lookup("filter", "primaryidentifier", "$in").Array().Values()
			if err != nil || len(ids) != 3 || ids[0].StringValue() != "before" || ids[1].StringValue() != "overlay" || ids[2].StringValue() != "permanent" {
				mt.Fatalf("calendar query: %s", events[1].Command)
			}
		}
	})
}

func TestJourneyWorkingMissingAndAmbiguous(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("only unambiguous directions", func(mt *mtest.T) {
		useMockReferences(mt)
		wed := workingCalendar("Wednesday")
		date, _ := time.Parse(ctdf.YearMonthDayFormat, "2026-12-16")
		journey := &ctdf.Journey{Availability: wed, PreviousJourneyRef: "fixed"}
		resolve := func() {
			if err := resolveJourneyAssociations(mt.Context(), journey, date, false); err != nil {
				mt.Fatal(err)
			}
		}
		resolve()
		if journey.PreviousJourneyRef != "fixed" || len(mt.GetAllStartedEvents()) != 0 {
			mt.Fatal("changed a fixed association")
		}
		rules := []ctdf.JourneyAssociationRule{{Availability: wed, Continuation: true, Priority: 1}}
		journey.WorkingAssociations = []ctdf.JourneyAssociation{
			{JourneyRefs: []string{"p", "p"}, Rules: rules},
			{Next: true, JourneyRefs: []string{"x", "y"}, Rules: rules},
		}
		journey.Availability = workingCalendar("Monday")
		resolve()
		if journey.PreviousJourneyRef != "" || len(mt.GetAllStartedEvents()) != 0 {
			mt.Fatal("inactive source must not load associations")
		}
		journey.Availability = wed
		reply(mt, "journeys", bson.D{{Key: "primaryidentifier", Value: "p"}, {Key: "availability", Value: wed}}, bson.D{{Key: "primaryidentifier", Value: "x"}, {Key: "availability", Value: wed}}, bson.D{{Key: "primaryidentifier", Value: "y"}, {Key: "availability", Value: wed}})
		resolve()
		if journey.PreviousJourneyRef != "p" || journey.NextJourneyRef != "" || journey.NextJourneyDate != "" {
			mt.Fatal("did not deduplicate previous or drop ambiguous next")
		}
		reply(mt, "journeys")
		resolve()
		if journey.PreviousJourneyRef != "" || journey.PreviousJourneyDate != "" || journey.NextJourneyRef != "" {
			mt.Fatal("missing targets retained stale references")
		}
	})
}

func TestJourneyWorkingRealtimeDetail(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("live fields only for matching runs", func(mt *mtest.T) {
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

		location, err := time.LoadLocation("Europe/London")
		if err != nil {
			mt.Fatal(err)
		}
		now := time.Now()
		departure := now.In(location).Truncate(time.Minute).Add(30 * time.Minute)
		clock := ctdf.ServiceTimeAt(departure.Hour(), departure.Minute(), 0)
		day := departure.Format(ctdf.YearMonthDayFormat)
		matches := workingCalendar(departure.Weekday().String())
		const source = "gb-rail-P57642:261214:P"
		const target = "gb-rail-P57629:261214:P"
		for _, tc := range []struct {
			name, want string
			change     func(*ctdf.RealtimeJourney)
		}{
			{"unavailable", "", nil},
			{"delayed", "expected", func(rt *ctdf.RealtimeJourney) {}},
			{"on time not labelled delayed", "", func(rt *ctdf.RealtimeJourney) { rt.Stops["ely"].DepartureTime = departure }},
			{"live cancelled", "cancelled", func(rt *ctdf.RealtimeJourney) { rt.Cancelled = true; rt.ActivelyTracked = false }},
			{"different day", "", func(rt *ctdf.RealtimeJourney) {
				rt.Cancelled = true
				rt.JourneyRunDate = ctdf.DateOf(departure.AddDate(0, 0, -1))
			}},
			{"undated", "", func(rt *ctdf.RealtimeJourney) { rt.JourneyRunDate = ctdf.ServiceDate{} }},
			{"stale estimate", "", func(rt *ctdf.RealtimeJourney) { rt.ModificationDateTime = now.Add(-65 * time.Minute) }},
			{"stale cancellation", "", func(rt *ctdf.RealtimeJourney) {
				rt.Cancelled = true
				rt.TimeoutDurationMinutes = 10
				rt.ModificationDateTime = now.Add(-20 * time.Minute)
			}},
			{"dated cancellation alert", "cancelled", func(rt *ctdf.RealtimeJourney) {
				rt.Cancelled = true
				rt.JourneyRunDate = ctdf.DateOf(departure.AddDate(0, 0, -1))
			}},
			{"different date alert", "", nil},
			{"missing origin update", "", func(rt *ctdf.RealtimeJourney) { delete(rt.Stops, "ely") }},
			{"cancelled stop only", "", func(rt *ctdf.RealtimeJourney) { rt.Stops["ely"].Cancelled = true }},
		} {
			mt.Run(tc.name, func(caseMT *mtest.T) {
				useMockReferences(caseMT)
				server.Del("realtime-journey:details/working")
				if tc.change != nil {
					rt := &ctdf.RealtimeJourney{
						PrimaryIdentifier: "working", Journey: &ctdf.Journey{PrimaryIdentifier: target},
						JourneyRunDate: ctdf.DateOf(departure), ActivelyTracked: true, ModificationDateTime: now,
						Stops: map[string]*ctdf.RealtimeJourneyStops{"ely": {StopRef: "ely", DepartureTime: departure.Add(8 * time.Minute), TimeType: ctdf.RealtimeJourneyStopTimeEstimatedFuture}},
					}
					tc.change(rt)
					payload, err := json.Marshal(rt)
					if err != nil {
						caseMT.Fatal(err)
					}
					server.Set("realtime-journey:mapping:travigo-journeyid:"+target, "working")
					server.Set("realtime-journey:details/working", string(payload))
				}
				reply(caseMT, "journeys", bson.D{
					{Key: "primaryidentifier", Value: source}, {Key: "otheridentifiers", Value: bson.M{"TrainUID": "P57642"}},
					{Key: "availability", Value: matches}, {Key: "calls", Value: bson.A{}},
					{Key: "workingassociations", Value: []ctdf.JourneyAssociation{
						{JourneyRefs: []string{target}, Rules: []ctdf.JourneyAssociationRule{{Availability: matches, Priority: 1, Continuation: true}}},
					}},
				})
				reply(caseMT, "journeys", bson.D{
					{Key: "primaryidentifier", Value: target}, {Key: "availability", Value: matches},
					{Key: "departuretime", Value: clock}, {Key: "departuretimezone", Value: "Europe/London"},
					{Key: "destinationdisplay", Value: "London King's Cross"}, {Key: "calls", Value: []ctdf.JourneyCall{{StopRef: "ely", Start: true}}},
				})
				reply(caseMT, "stops", bson.D{{Key: "primaryidentifier", Value: "ely"}, {Key: "primaryname", Value: "Ely"}})
				switch tc.name {
				case "dated cancellation alert", "different date alert":
					alertDay := day
					if tc.name == "different date alert" {
						alertDay = departure.AddDate(0, 0, -1).Format(ctdf.YearMonthDayFormat)
					}
					reply(caseMT, "service_alerts", bson.D{{Key: "matchedidentifiers", Value: []string{"DAYINSTANCEOF:" + alertDay + ":" + target}}, {Key: "validuntil", Value: now.Add(time.Hour)}})
				default:
					reply(caseMT, "service_alerts")
				}
				reply(caseMT, "journeys") // no source route amendment
				reply(caseMT, "operators")
				reply(caseMT, "services")
				res, err := app.Test(httptest.NewRequest("GET", "/core/journeys/"+source+"?date="+day+"&view=web", nil))
				if err != nil {
					caseMT.Fatal(err)
				}
				defer res.Body.Close()
				var got struct {
					PreviousJourneyRef, PreviousJourneyDate string
					PreviousWorking, NextWorking            *ctdf.JourneyWorkingSummary
				}
				if err := json.NewDecoder(res.Body).Decode(&got); err != nil || res.StatusCode != 200 {
					caseMT.Fatalf("GET = %d: %v", res.StatusCode, err)
				}
				w := got.PreviousWorking
				if got.PreviousJourneyRef != target || got.PreviousJourneyDate != day || got.NextWorking != nil ||
					w == nil || w.Origin != "Ely" || w.Destination != "London King's Cross" ||
					w.ScheduledDeparture == nil || !w.ScheduledDeparture.Equal(departure) {
					caseMT.Fatalf("bad scheduled working: %+v (%+v)", got, w)
				}
				if tc.want == "" {
					if w.Live != nil {
						caseMT.Fatalf("unexpected live status: %+v", w.Live)
					}
				} else if w.Live == nil || w.Live.Status != tc.want {
					caseMT.Fatalf("expected %s, got %+v", tc.want, w.Live)
				} else if tc.want == "expected" && (w.Live.Departure == nil || !w.Live.Departure.Equal(departure.Add(8*time.Minute))) {
					caseMT.Fatalf("wrong delayed departure: %+v", w.Live)
				}
				if events := caseMT.GetAllStartedEvents(); len(events) != 7 {
					caseMT.Fatalf("GET should use one work calendar query, one endpoint query and one alert batch: %d commands", len(events))
				}
			})
		}
	})
}

func TestWorkingHistoricalCrossesMidnight(t *testing.T) {
	scheduled, _ := time.Parse(time.RFC3339, "2026-12-15T23:59:00Z")
	actual, _ := time.Parse("15:04", "00:03")
	now := scheduled.Add(10 * time.Minute)
	working := datedWorking{date: "2026-12-15", schedule: &ctdf.Journey{Calls: []ctdf.JourneyCall{{StopRef: "ely"}}}}
	summary := &ctdf.JourneyWorkingSummary{ScheduledDeparture: &scheduled}
	live := &ctdf.RealtimeJourney{
		JourneyRunDate: ctdf.DateOf(scheduled), ModificationDateTime: now, ActivelyTracked: true,
		Stops: map[string]*ctdf.RealtimeJourneyStops{"ely": {StopRef: "ely", DepartureTime: actual, TimeType: ctdf.RealtimeJourneyStopTimeHistorical}},
	}
	workingRealtime(summary, working, live, now)
	if summary.Live == nil || summary.Live.Status != "departed" || summary.Live.Departure == nil ||
		!summary.Live.Departure.Equal(scheduled.Add(4*time.Minute)) {
		t.Fatalf("wrong actual departure from working: %+v", summary.Live)
	}
}
