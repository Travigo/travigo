package darwin

import (
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/realtime/journeyperformance"
)

func TestDarwinArrivalEvidence(t *testing.T) {
	now := time.Date(2026, 12, 14, 23, 59, 30, 0, time.UTC)
	run := &ctdf.RealtimeJourney{JourneyRunDate: ctdf.DateOf(now), Journey: &ctdf.Journey{PrimaryIdentifier: "trip", DepartureTimezone: "Europe/London", Calls: []ctdf.JourneyCall{
		{Start: true, StopRef: "a", Departure: ctdf.ServiceTimeAt(23, 0, 0)},
		{End: true, StopRef: "b", Arrival: ctdf.ServiceTimeAt(23, 59, 0)},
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

func TestDarwinPredictionsDatedAtIngestion(t *testing.T) {
	day := time.Date(2026, 7, 11, 0, 0, 0, 0, time.UTC)
	run := &ctdf.RealtimeJourney{JourneyRunDate: ctdf.DateOf(day), Journey: &ctdf.Journey{DepartureTimezone: "Europe/London", Calls: []ctdf.JourneyCall{
		{Start: true, Departure: ctdf.ServiceTimeAt(23, 50, 0)},
		{End: true, Arrival: ctdf.ServiceTimeAt(0, 10, 0)},
	}}}
	estimate := TrainStatusTiming{ET: "00:00"}
	for index, side := range []ctdf.BoardType{ctdf.BoardTypeDeparture, ctdf.BoardTypeArrival} {
		got, err := estimate.instant(run, index, side, day)
		if err != nil || !got.Equal(day.Add(23*time.Hour)) {
			t.Errorf("%s = %v, %v, want local midnight on 12 July", side, got, err)
		}
	}
	actual := TrainStatusTiming{ET: "23:58", AT: "01:30"}
	report := time.Date(2026, 10, 25, 0, 31, 0, 0, time.UTC)
	run.JourneyRunDate = ctdf.DateOf(report.AddDate(0, 0, -1))
	if got, err := actual.instant(run, 1, ctdf.BoardTypeArrival, report); err != nil || !got.Equal(report.Add(-time.Minute)) {
		t.Errorf("actual during repeated hour = %v, %v", got, err)
	}
	run.JourneyRunDate = ctdf.ServiceDate{}
	if got, err := estimate.instant(run, 0, ctdf.BoardTypeDeparture, day.Add(23*time.Hour+time.Minute)); err != nil || !got.Equal(day.Add(23*time.Hour)) {
		t.Errorf("feed timestamp fallback = %v, %v", got, err)
	}
	if got, _ := estimate.instant(run, 0, ctdf.BoardTypeDeparture, time.Time{}); !got.IsZero() {
		t.Errorf("invented an instant without context: %v", got)
	}
}

func TestDarwinEstimateInRepeatedHourAfterMidnight(t *testing.T) {
	report := time.Date(2026, 10, 24, 22, 55, 0, 0, time.UTC) // 23:55 BST
	run := &ctdf.RealtimeJourney{JourneyRunDate: ctdf.DateOf(report), Journey: &ctdf.Journey{
		DepartureTimezone: "Europe/London",
		Calls: []ctdf.JourneyCall{
			{Start: true, Departure: ctdf.ServiceTimeAt(23, 20, 0)},
			{End: true, Arrival: ctdf.ServiceTimeAt(23, 55, 0)},
		},
	}}
	got, err := (&TrainStatusTiming{ET: "01:15"}).instant(run, 1, ctdf.BoardTypeArrival, report)
	if err != nil || !got.Equal(report.Add(80*time.Minute)) {
		t.Fatalf("estimate = %v, %v, want the first 01:15 (BST)", got, err)
	}
}
