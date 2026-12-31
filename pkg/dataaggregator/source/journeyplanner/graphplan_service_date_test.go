package journeyplanner

import (
	"context"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/departuregraph"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestGraphRealtimeRequiresMatchingServiceDateAndKeepsOvernightClock(t *testing.T) {
	date := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	journey := &ctdf.Journey{DepartureTimezone: "Europe/London", Calls: ctdf.JourneyCallsFromLegs(
		&ctdf.JourneyPathItem{OriginStopRef: "origin", DestinationStopRef: "dest"},
	)}
	live := &ctdf.RealtimeJourney{JourneyRunDate: ctdf.DateOf(date)}
	live.SetRealtimeStop(&ctdf.RealtimeJourneyStops{StopRef: "origin", DepartureTime: time.Date(0, 1, 2, 0, 30, 0, 0, time.UTC)})
	live.SetRealtimeStop(&ctdf.RealtimeJourneyStops{StopRef: "dest", JourneyStopIndex: 1, ArrivalTime: time.Date(1, 1, 1, 0, 50, 0, 0, time.UTC)})
	journey.RealtimeJourney = live

	if scheduled := graphJourneyOnServiceDate(journey, "2026-12-16"); scheduled.RealtimeJourney != nil || journey.RealtimeJourney == nil {
		t.Fatal("a previous run leaked into the next one, or the shared journey was mutated")
	}
	item := ctdf.JourneyPlanRouteItem{
		Journey:     graphJourneyOnServiceDate(journey, "2026-12-15"),
		ServiceDate: ctdf.DateOf(date), OriginStopRef: "origin", DestinationStopRef: "dest",
		StartTime: date.Add(24*time.Hour + 25*time.Minute), ArrivalTime: date.Add(24*time.Hour + 45*time.Minute),
	}
	if !applyRealtimeLegTimes(&item, 0, 1) {
		t.Fatal("valid overnight occurrence was rejected")
	}
	if !item.StartTime.Equal(date.Add(24*time.Hour+30*time.Minute)) || !item.ArrivalTime.Equal(date.Add(24*time.Hour+50*time.Minute)) {
		t.Fatalf("wrong overnight realtime times: %s to %s", item.StartTime, item.ArrivalTime)
	}
	live.JourneyRunDate = ctdf.ServiceDate{}
	if graphJourneyOnServiceDate(journey, "2026-12-15").RealtimeJourney != nil {
		t.Fatal("undated prediction should not attach to a dated trip")
	}
}

func TestGraphCancellationChecksEachLegServiceDate(t *testing.T) {
	mock := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mock.Run("date scoped identifiers", func(mt *mtest.T) {
		oldDB := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = oldDB })
		// Whichever query the map sends first, only the effective day can
		// accept this alert identifier. Inspect both submitted predicates.
		alert := bson.D{{Key: "matchedidentifiers", Value: bson.A{"DAYINSTANCEOF:2026-12-15:shared"}}}
		for range 2 {
			mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+".service_alerts", mtest.FirstBatch, alert))
		}
		now := time.Date(2026, 12, 16, 0, 5, 0, 0, time.UTC)
		result := departuregraph.PlanResponse{Plans: []departuregraph.Plan{{Legs: []departuregraph.PlanLeg{
			{JourneyRef: "shared", ServiceDate: "2026-12-15"}, {JourneyRef: "shared", ServiceDate: "2026-12-16"},
		}}}}
		cancelled, err := graphCancelledJourneys(context.Background(), result, now, now)
		if err != nil {
			mt.Fatal(err)
		}
		if _, found := cancelled["2026-12-15"]["shared"]; !found {
			mt.Fatal("previous-day cancellation missed")
		}
		if _, found := cancelled["2026-12-16"]["shared"]; found {
			mt.Fatal("previous-day cancellation leaked into the next run")
		}
	})
}

func TestGraphLegUsesDatedAmendment(t *testing.T) {
	base := &ctdf.Journey{PrimaryIdentifier: "train"}
	change := &ctdf.Journey{PrimaryIdentifier: "change", Expiry: time.Now().Add(time.Hour), Calls: ctdf.JourneyCallsFromLegs(
		&ctdf.JourneyPathItem{OriginStopRef: "added", DestinationStopRef: "dest", OriginDepartureTime: ctdf.ServiceTimeAt(10, 0, 0), DestinationArrivalTime: ctdf.ServiceTimeAt(11, 0, 0)},
	)}
	schedules := map[string]*ctdf.Journey{"train": base, "change": change}
	start := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	leg := departuregraph.PlanLeg{
		JourneyRef: "train", AmendmentRef: "change", OriginStopRef: "added", DestinationStopRef: "dest",
		JourneyDestinationStopIndex: 1, StartTime: start, ArrivalTime: start.Add(time.Hour),
	}
	got := graphLegJourney(schedules, leg, "2026-12-15", nil)
	if got == nil || got.PrimaryIdentifier != "train" || got.ScheduleAmendmentRef != "change" || len(got.Calls) != 2 || len(base.Calls) != 0 {
		t.Fatalf("wrong amended journey: %+v", got)
	}
	leg.StartTime = start.Add(time.Minute)
	if graphLegJourney(schedules, leg, "2026-12-15", nil) != nil {
		t.Fatal("accepted a superseded departure time")
	}
	leg.StartTime = start
	change.Calls[0].StopRef = "different"
	if graphLegJourney(schedules, leg, "2026-12-15", nil) != nil {
		t.Fatal("accepted a superseded call")
	}
	delete(schedules, "change")
	if graphLegJourney(schedules, leg, "2026-12-15", nil) != nil {
		t.Fatal("accepted a withdrawn amendment")
	}
}
