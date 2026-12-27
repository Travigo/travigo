package gtfs

import (
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
)

func TestOvernightRun(t *testing.T) {
	// At 00:41 in Kraków, UTC is still on the previous date.
	now := time.Date(2026, 12, 26, 23, 41, 0, 0, time.UTC)
	j := &ctdf.Journey{
		DataSource:        &ctdf.DataSourceReference{OriginalFormat: "gtfs-schedule"},
		DepartureTimezone: "Europe/Warsaw",
		Availability:      &ctdf.Availability{Match: []ctdf.AvailabilityRule{{Type: ctdf.AvailabilityDate, Value: "2026-12-26"}}},
		Calls: []ctdf.JourneyCall{
			{Departure: time.Date(0, 1, 2, 1, 32, 0, 0, time.UTC)},
			{Arrival: time.Date(0, 1, 2, 2, 26, 0, 0, time.UTC)},
		},
	}
	day, expiry := overnightRun(j, now)
	want := time.Date(2026, 12, 27, 2, 26, 0, 0, time.UTC)
	if day.Format(time.DateOnly) != "2026-12-26" || !expiry.Equal(want) {
		t.Fatalf("service date %v, expiry %v", day, expiry)
	}
	if _, end := overnightRun(j, want); !end.IsZero() {
		t.Fatal("retained run after delay allowance")
	}
	j.Availability.Exclude = j.Availability.Match
	if _, end := overnightRun(j, now); !end.IsZero() {
		t.Fatal("retained excluded service")
	}
}
