package darwin

import (
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/realtime/journeyperformance"
)

func TestDarwinArrivalEvidence(t *testing.T) {
	now := time.Date(2026, 12, 14, 23, 59, 30, 0, time.UTC)
	run := &ctdf.RealtimeJourney{JourneyRunDate: now, Journey: &ctdf.Journey{PrimaryIdentifier: "trip", DepartureTimezone: "Europe/London", Calls: []ctdf.JourneyCall{
		{Start: true, StopRef: "a", Departure: time.Date(0, 1, 1, 23, 0, 0, 0, time.UTC)},
		{End: true, StopRef: "b", Arrival: time.Date(0, 1, 1, 23, 59, 0, 0, time.UTC)},
	}}}
	obs, ok := darwinArrival(run, 1, &TrainStatusTiming{ET: "00:03"}, now, "dataset")
	if !ok || obs.EvidenceClass != journeyperformance.EvidenceForecast || obs.ActualAt.Day() != 15 {
		t.Fatalf("midnight forecast %+v", obs)
	}
	obs, ok = darwinArrival(run, 1, &TrainStatusTiming{AT: "23:59", ET: "00:03"}, now.Add(time.Minute), "dataset")
	if !ok || obs.EvidenceClass != journeyperformance.EvidenceProviderActual || obs.ActualAt.Day() != 14 {
		t.Fatalf("midnight actual %+v", obs)
	}
}
