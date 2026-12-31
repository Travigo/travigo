package gtfs

import (
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
)

func TestOvernightRunBeforeMidnight(t *testing.T) {
	// The original integration fixture starts at 23:32 in Warsaw on the 26th.
	trip := &ctdf.Journey{
		DataSource:        &ctdf.DataSourceReference{OriginalFormat: "gtfs-schedule"},
		DepartureTimezone: "Europe/Warsaw",
		DepartureTime:     ctdf.ServiceTimeAt(23, 32, 0),
		Availability:      &ctdf.Availability{Match: []ctdf.AvailabilityRule{{Type: ctdf.AvailabilityDate, Value: "2026-12-26"}}},
		Calls: []ctdf.JourneyCall{
			{Departure: ctdf.ServiceTimeAt(23, 32, 0)},
			{Arrival: ctdf.ServiceTimeAt(24, 12, 0), Departure: ctdf.ServiceTimeAt(24, 13, 0)},
			{Arrival: ctdf.ServiceTimeAt(26, 26, 0)},
		},
	}
	expiry := time.Date(2026, 12, 27, 2, 26, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		now    time.Time
		retain bool
	}{
		{"not-yet-departed", time.Date(2026, 12, 26, 22, 15, 0, 0, time.UTC), false},
		{"departed-before-local-midnight", time.Date(2026, 12, 26, 22, 50, 0, 0, time.UTC), true},
		{"running-after-local-midnight", time.Date(2026, 12, 26, 23, 41, 0, 0, time.UTC), true},
		{"past-grace", expiry, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			day, end := overnightRun(trip, tc.now)
			if tc.retain {
				if day.Format(time.DateOnly) != "2026-12-26" || !end.Equal(expiry) {
					t.Fatalf("got service date %v expiry %v; want 2026-12-26 expiry %v", day, end, expiry)
				}
			} else if !end.IsZero() {
				t.Fatalf("unexpectedly retained service %v until %v", day, end)
			}
		})
	}
}

func TestOvernightRunCurrentDateControls(t *testing.T) {
	now := time.Date(2026, 12, 26, 22, 50, 0, 0, time.UTC)
	departure := ctdf.ServiceTimeAt(22, 0, 0)
	for _, tc := range []struct {
		name            string
		first, end      ctdf.ServiceTime
		exclude, retain bool
	}{
		{"finished-daytime", departure, ctdf.ServiceTimeAt(22, 55, 0), false, false},
		{"grace-across-midnight", departure, ctdf.ServiceTimeAt(23, 20, 0), false, true},
		{"missing-origin", ctdf.ServiceTime{}, ctdf.ServiceTimeAt(26, 26, 0), false, false},
		{"excluded-service-date", departure, ctdf.ServiceTimeAt(26, 26, 0), true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trip := &ctdf.Journey{DataSource: &ctdf.DataSourceReference{OriginalFormat: "gtfs-schedule"}, DepartureTimezone: "Europe/Warsaw", DepartureTime: tc.first, Availability: &ctdf.Availability{Match: []ctdf.AvailabilityRule{{Type: ctdf.AvailabilityDate, Value: "2026-12-26"}}}, Calls: []ctdf.JourneyCall{{Departure: departure}, {Arrival: tc.end}}}
			if tc.exclude {
				trip.Availability.Exclude = trip.Availability.Match
			}
			day, expiry := overnightRun(trip, now)
			if (!expiry.IsZero()) != tc.retain {
				t.Fatalf("retained %v until %v; want retained=%v", day, expiry, tc.retain)
			}
		})
	}
}
