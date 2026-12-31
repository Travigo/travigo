package departuregraph

import (
	"bytes"
	"context"
	"os"

	"github.com/klauspost/compress/zstd"
	"path/filepath"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
)

func newDatedPlannerGraph(t *testing.T) (*Graph, *graphData) {
	t.Helper()
	g := New(nil, Config{Enabled: true})
	d := g.current.Load()
	if err := d.loadTopology(context.Background(), planningTopologyLoader{stops: []*ctdf.Stop{
		{PrimaryIdentifier: "before"}, {PrimaryIdentifier: "origin"}, {PrimaryIdentifier: "dest"},
	}}); err != nil {
		t.Fatal(err)
	}
	return g, d
}

func datedPlannerLeg(from, to string, departure, arrival int32) *ctdf.JourneyPathItem {
	return &ctdf.JourneyPathItem{
		OriginStopRef: from, DestinationStopRef: to,
		OriginDepartureTime: serviceTime(departure * 60), DestinationArrivalTime: serviceTime(arrival * 60),
	}
}

func datedPlannerTrip(t *testing.T, d *graphData, date time.Time, id, timezone, format string, legs ...*ctdf.JourneyPathItem) {
	t.Helper()
	if !d.addJourney(makeDayKey(date), &ctdf.Journey{
		PrimaryIdentifier: id, DepartureTimezone: timezone, DataSource: &ctdf.DataSourceReference{OriginalFormat: format},
		Calls: ctdf.JourneyCallsFromLegs(legs...),
	}) {
		t.Fatalf("could not add %s", id)
	}
}

func datedPlannerResult(t *testing.T, g *Graph, start time.Time, ref, date string, departure time.Time) {
	t.Helper()
	result, err := g.Plan(context.Background(), PlanRequest{
		OriginRefs: []string{"origin"}, DestinationRefs: []string{"dest"}, StartDateTime: start, Count: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Plans) != 1 || len(result.Plans[0].Legs) != 1 {
		t.Fatalf("expected one direct result: %+v", result)
	}
	leg := result.Plans[0].Legs[0]
	if leg.JourneyRef != ref || leg.ServiceDate != date || !leg.StartTime.Equal(departure) {
		t.Fatalf("leg = %+v, want %s on %s departing %s", leg, ref, date, departure)
	}
}

func TestPlannerDatesOvernightBoardingOnPreviousServiceDay(t *testing.T) {
	g, d := newDatedPlannerGraph(t)
	previous := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	today := previous.AddDate(0, 0, 1)
	// The CIF-style run crosses midnight before the boarding stop, with
	// unextended clock values; the GTFS run explicitly encodes 24:45.
	datedPlannerTrip(t, d, previous, "wrapped", "Europe/London", "cif",
		datedPlannerLeg("before", "origin", 23*60+50, 20),
		datedPlannerLeg("origin", "dest", 25, 40))
	datedPlannerTrip(t, d, previous, "overflow", "Europe/London", "gtfs-schedule",
		datedPlannerLeg("origin", "dest", 24*60+45, 25*60))
	datedPlannerTrip(t, d, today, "morning", "Europe/London", "cif",
		datedPlannerLeg("origin", "dest", 6*60, 7*60))
	d.completeScan([]time.Time{previous, today})
	datedPlannerResult(t, g, today.Add(5*time.Minute), "wrapped", "2026-12-15", today.Add(25*time.Minute))
	datedPlannerResult(t, g, today.Add(35*time.Minute), "overflow", "2026-12-15", today.Add(45*time.Minute))
}

func TestPlannerDatesUseOperatingZoneAndDSTRules(t *testing.T) {
	for _, tc := range []struct {
		name, format                string
		month                       time.Month
		day, clockHour, wantUTCHour int
	}{
		{"summer wall", "cif", time.July, 15, 9, 8},
		{"spring wall", "cif", time.March, 29, 9, 8},
		{"autumn wall", "cif", time.October, 25, 9, 9},
		{"spring gtfs", "gtfs-schedule", time.March, 29, 0, -1},
		{"autumn gtfs", "gtfs-schedule", time.October, 25, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, d := newDatedPlannerGraph(t)
			day := time.Date(2026, tc.month, tc.day, 0, 0, 0, 0, time.UTC)
			datedPlannerTrip(t, d, day, "london", "Europe/London", tc.format,
				datedPlannerLeg("origin", "dest", int32(tc.clockHour*60+10), int32(tc.clockHour*60+20)))
			// Another service with the exact same stop pattern and raw clock
			// in a different zone must never share London's search threshold.
			datedPlannerTrip(t, d, day, "later", "America/New_York", tc.format,
				datedPlannerLeg("origin", "dest", int32(tc.clockHour*60+10), int32(tc.clockHour*60+20)))
			d.completeScan([]time.Time{day})
			want := day.Add(time.Duration(tc.wantUTCHour)*time.Hour + 10*time.Minute)
			start := want.Add(-5 * time.Minute)
			datedPlannerResult(t, g, start, "london", day.Format(ctdf.YearMonthDayFormat), want)
			datedPlannerResult(t, g, start.In(time.FixedZone("display", 14*60*60)), "london", day.Format(ctdf.YearMonthDayFormat), want)
		})
	}
}

func TestPlannerServiceDayWithSkippedMidnight(t *testing.T) {
	loc, err := time.LoadLocation("America/Santiago")
	if err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 9, 6, 0, 0, 0, 0, time.UTC)
	g, d := newDatedPlannerGraph(t)
	datedPlannerTrip(t, d, day, "santiago", loc.String(), "gtfs-schedule", datedPlannerLeg("origin", "dest", 9*60, 9*60+15))
	d.completeScan([]time.Time{day})
	want := day.Add(12 * time.Hour)
	datedPlannerResult(t, g, want.Add(-time.Minute), "santiago", "2026-09-06", want)
	for i, date := range rollingDates(want.In(loc), 1, 1) {
		if date.Day() != 5+i {
			t.Fatalf("rolling day %d = %v", i, date)
		}
	}
}

func TestPlannerRestoresPreviouslyUnwrappedCheckpoint(t *testing.T) {
	_, d := newDatedPlannerGraph(t)
	day := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	datedPlannerTrip(t, d, day, "wrapped", "Europe/London", "cif",
		datedPlannerLeg("before", "origin", 23*60+50, 20), datedPlannerLeg("origin", "dest", 25, 40))
	d.completeScan([]time.Time{day})
	var encoded bytes.Buffer
	if err := d.writeSnapshot(&encoded); err != nil {
		t.Fatal(err)
	}
	var legacy snapshotFile
	if err := decodeSnapshot(&encoded, &legacy); err != nil {
		t.Fatal(err)
	}
	legacy.DatedServiceClocks = false
	legacy.PathTimes[0].DestinationArrival -= serviceDaySeconds
	legacy.PathTimes[1].OriginDeparture -= serviceDaySeconds
	legacy.PathTimes[1].DestinationArrival -= serviceDaySeconds
	for i, entry := range legacy.FlatDepartures {
		if entry.pathIndex() == 1 {
			legacy.FlatDepartures[i], _ = packDepartureEntry(entry.journey(), 1, 25*60)
		}
	}
	path := filepath.Join(t.TempDir(), "old.zst")
	writePlannerLegacySnapshot(t, path, legacy)
	restored := New(nil, Config{Enabled: true, SnapshotPath: path})
	if err := restored.restore(path); err != nil {
		t.Fatal(err)
	}
	tomorrow := day.AddDate(0, 0, 1)
	datedPlannerResult(t, restored, tomorrow.Add(5*time.Minute), "wrapped", "2026-12-15", tomorrow.Add(25*time.Minute))
}

func writePlannerLegacySnapshot(t *testing.T, path string, snapshot snapshotFile) {
	t.Helper()
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := zstd.NewWriter(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := encodeSnapshot(writer, snapshot); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestGraphBoardRetainsClockConvention(t *testing.T) {
	loc, err := time.LoadLocation("Europe/London")
	if err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 3, 29, 0, 0, 0, 0, loc)
	_, d := newDatedPlannerGraph(t)
	for _, format := range []string{"cif", "gtfs-schedule"} {
		datedPlannerTrip(t, d, day, format, loc.String(), format, datedPlannerLeg("origin", "dest", 30, 45))
	}
	d.completeScan([]time.Time{day})
	stops := []string{"origin"}
	journeys := d.materializeStop(makeDayKey(day), stops)
	board := ctdf.GenerateBoardFromJourneysForServiceDate(journeys, stops, day.UTC(), day.Add(-time.Hour), false, nil, ctdf.BoardTypeDeparture)
	want := map[string]time.Time{"gtfs-schedule": day.Add(-30 * time.Minute), "cif": day.Add(30 * time.Minute)}
	if len(board) != len(want) {
		t.Fatalf("expected both clock conventions, got %v", board)
	}
	for _, entry := range board {
		id := entry.Journey.PrimaryIdentifier
		if entry.ServiceDate != ctdf.DateOf(day) || !entry.Time.Equal(want[id]) {
			t.Fatalf("%s on %s = %v, want %v", id, entry.ServiceDate, entry.Time, want[id])
		}
	}
	// A GTFS-only cutoff would discard the upcoming 00:30 wall clock.
	window := d.materializeStopWindow(makeDayKey(day), stops, day.Add(15*time.Minute), 10)
	for _, j := range window {
		if j.PrimaryIdentifier == "cif" {
			return
		}
	}
	t.Fatal("early candidate cutoff dropped the upcoming local departure")
}

func TestColdBoardWindowUnwrapsMidnight(t *testing.T) {
	day := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	journey := &ctdf.Journey{Calls: ctdf.JourneyCallsFromLegs(
		datedPlannerLeg("before", "origin", 23*60+50, 20),
		datedPlannerLeg("origin", "dest", 25, 40),
	)}
	got := filterJourneyWindow([]*ctdf.Journey{journey}, []string{"origin"}, day, day.Add(24*time.Hour), 1)
	if len(got) != 1 {
		t.Fatal("cold window omitted the 00:25 call on day two")
	}
}

func TestGraphKeepsMissingArrivalAtMidnightDeparture(t *testing.T) {
	_, d := newDatedPlannerGraph(t)
	day := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	datedPlannerTrip(t, d, day, "midnight", "UTC", "gtfs-schedule", datedPlannerLeg("origin", "dest", 0, 10))
	first := d.materializeJourney(0).Calls[0]
	if !first.Arrival.IsZero() || first.Departure != ctdf.NewServiceTime(0) {
		t.Fatalf("arrival %v, departure %v", first.Arrival, first.Departure)
	}
}
