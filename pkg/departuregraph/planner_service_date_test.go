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
