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
			if len(events) != 5 {
				mt.Fatalf("expected one extra batched query, got %d total", len(events))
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
			if err := resolveJourneyAssociations(mt.Context(), journey, date); err != nil {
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
