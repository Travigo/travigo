package journeyplanner

import (
	"context"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/departuregraph"
)

func TestSkyssPlannerLooksUpEachOperatingDate(t *testing.T) {
	const id = "no-entur-gtfs-schedule-journey-SKY:ServiceJourney:bus"
	const dateOne = "2026-12-16"
	const dateTwo = "2026-12-17"
	one := &ctdf.RealtimeJourney{JourneyRunDate: ctdf.DateOf(graphServiceDate(dateOne, time.UTC)), Cancelled: true}
	two := &ctdf.RealtimeJourney{JourneyRunDate: ctdf.DateOf(graphServiceDate(dateTwo, time.UTC))}
	result := departuregraph.PlanResponse{Plans: []departuregraph.Plan{{Legs: []departuregraph.PlanLeg{
		{JourneyRef: id, ServiceDate: dateOne}, {JourneyRef: id, ServiceDate: dateTwo},
		{JourneyRef: id, ServiceDate: dateOne}, {JourneyRef: "other-provider", ServiceDate: dateOne},
	}}}}
	seen := map[string]int{}
	dates := graphDatedRealtime(context.Background(), result, time.Time{}, func(_ context.Context, ids []string, date time.Time) (map[string]*ctdf.RealtimeJourney, error) {
		if len(ids) != 1 || ids[0] != id {
			t.Fatalf("unexpected dated lookup: %v", ids)
		}
		value := date.Format(ctdf.YearMonthDayFormat)
		seen[value]++
		if value == dateOne {
			return map[string]*ctdf.RealtimeJourney{id: one}, nil
		}
		return map[string]*ctdf.RealtimeJourney{id: two}, nil
	})
	if seen[dateOne] != 1 || seen[dateTwo] != 1 {
		t.Fatalf("did not batch per operating date: %v", seen)
	}
	scheduled := &ctdf.Journey{PrimaryIdentifier: id, RealtimeJourney: two}
	first := graphJourneyWithDatedRealtime(scheduled, dateOne, dates[dateOne][id])
	second := graphJourneyWithDatedRealtime(scheduled, dateTwo, dates[dateTwo][id])
	wrongDay := graphJourneyWithDatedRealtime(scheduled, dateTwo, one)
	if first.RealtimeJourney != one || !first.RealtimeJourney.Cancelled ||
		second.RealtimeJourney != two || second.RealtimeJourney.Cancelled ||
		wrongDay.RealtimeJourney != nil || scheduled.RealtimeJourney != two {
		t.Fatal("dated cancellation leaked to another operating day or changed the shared schedule")
	}
}
