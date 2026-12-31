package ctdf

import (
	"encoding/json"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/bsontype"
)

func TestServiceDateResolvesProviderClocks(t *testing.T) {
	for _, tc := range []struct {
		zone, date string
		hour       int
		wall, gtfs string
	}{
		{"Europe/London", "2026-03-29", 0, "2026-03-29T00:30:00Z", "2026-03-28T23:30:00Z"},
		{"Europe/London", "2026-10-25", 0, "2026-10-24T23:30:00Z", "2026-10-25T00:30:00Z"},
		{"Europe/London", "2026-03-28", 26, "2026-03-29T01:30:00Z", "2026-03-29T02:30:00Z"},
		{"Europe/London", "2026-10-24", 26, "2026-10-25T02:30:00Z", "2026-10-25T01:30:00Z"},
		{"Asia/Kolkata", "2026-03-29", 25, "2026-03-29T20:00:00Z", "2026-03-29T20:00:00Z"},
	} {
		loc, err := time.LoadLocation(tc.zone)
		if err != nil {
			t.Fatal(err)
		}
		date, err := ParseServiceDate(tc.date)
		if err != nil {
			t.Fatal(err)
		}
		clock := ServiceTimeAt(tc.hour, 30, 0)
		for convention, want := range map[ClockConvention]string{LocalClock: tc.wall, GTFSClock: tc.gtfs} {
			got := date.Resolve(clock, loc, convention)
			if got.Location() != loc || got.UTC().Format(time.RFC3339) != want {
				t.Errorf("%s %s %s convention %d = %v, want %s", tc.zone, date, clock, convention, got, want)
			}
		}
	}
}

func TestServiceDateAcrossSkippedMidnight(t *testing.T) {
	loc, err := time.LoadLocation("America/Santiago")
	if err != nil {
		t.Fatal(err)
	}
	day, err := ParseServiceDate("2026-09-06")
	if err != nil {
		t.Fatal(err)
	}
	// Clocks jump straight from 23:59:59 on the 5th to 01:00 on the 6th.
	start := day.Midnight(loc)
	if DateOf(start) != day || start.Hour() != 1 || start.Add(-time.Second).Day() != 5 {
		t.Fatalf("start of 6 September = %v", start)
	}
	j := &Journey{DepartureTime: ServiceTimeAt(9, 0, 0), DepartureTimezone: loc.String(), DataSource: &DataSourceReference{OriginalFormat: "gtfs-schedule"}}
	if got := ScheduledDepartureOnServiceDate(j, start); !got.Equal(time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)) {
		t.Fatalf("09:00 departure = %v", got)
	}
}

func TestServiceTimeWireCompatibility(t *testing.T) {
	date, err := ParseServiceDate("2026-03-29")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		clock ServiceTime
		wire  string
	}{
		{ServiceTime{}, `"0001-01-01T00:00:00Z"`},
		{NewServiceTime(0), `"0000-01-01T00:00:00Z"`},
		{ServiceTimeAt(25, 30, 0), `"0000-01-02T01:30:00Z"`},
		{ServiceTimeAt(0, 0, 1).Add(250 * time.Millisecond), `"0000-01-01T00:00:01.25Z"`},
	} {
		data, err := json.Marshal(tc.clock)
		if err != nil || string(data) != tc.wire {
			t.Fatalf("marshal %v: %s, %v", tc.clock, data, err)
		}
		var clock ServiceTime
		if err := json.Unmarshal(data, &clock); err != nil || clock != tc.clock {
			t.Fatalf("unmarshal %s: %v, %v", tc.wire, clock, err)
		}
		if date.Resolve(clock, time.UTC, LocalClock).IsZero() != tc.clock.IsZero() {
			t.Fatalf("lost presence of %s", tc.wire)
		}
	}
	var legacy ServiceTime
	if err := json.Unmarshal([]byte(`"0001-01-02T01:30:00Z"`), &legacy); err != nil || legacy != ServiceTimeAt(25, 30, 0) {
		t.Fatalf("legacy Darwin day offset = %v, %v", legacy, err)
	}
}

func TestServiceTimeBSONReadsAndWritesLegacyJourney(t *testing.T) {
	midnight := time.Date(0, 1, 1, 0, 0, 0, 0, time.UTC)
	legacy, err := bson.Marshal(bson.M{"departuretime": midnight, "calls": bson.A{
		bson.M{"start": true, "departure": midnight, "arrival": time.Time{}},
		bson.M{"end": true, "arrival": midnight.Add(25*time.Hour + 30*time.Minute)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var journey Journey
	if err := bson.Unmarshal(legacy, &journey); err != nil {
		t.Fatal(err)
	}
	if journey.DepartureTime != NewServiceTime(0) || !journey.Calls[0].Arrival.IsZero() ||
		journey.Calls[0].Departure != journey.DepartureTime || journey.Calls[1].Arrival.String() != "25:30:00" {
		t.Fatalf("unexpected journey clocks %v %+v", journey.DepartureTime, journey.Calls)
	}
	data, err := bson.Marshal(journey)
	if err != nil {
		t.Fatal(err)
	}
	raw := bson.Raw(data)
	if raw.Lookup("departuretime").Type != bsontype.DateTime || raw.Lookup("departuretime").DateTime() != midnight.UnixMilli() ||
		raw.Lookup("calls", "0", "arrival").Type != 0 || raw.Lookup("calls", "0", "departure").DateTime() != midnight.UnixMilli() ||
		raw.Lookup("calls", "1", "arrival").DateTime() != bson.Raw(legacy).Lookup("calls", "1", "arrival").DateTime() {
		t.Fatalf("legacy BSON lookup would differ: %v", raw)
	}
}

func TestServiceDateKeepsCalendarLabel(t *testing.T) {
	for _, old := range []string{`"2026-12-31T00:15:00+14:00"`, `"2026-12-31T23:55:00-10:00"`, `"2026-12-31"`} {
		var date ServiceDate
		if err := json.Unmarshal([]byte(old), &date); err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(date)
		if err != nil || string(data) != `"2026-12-31"` {
			t.Fatalf("date from %s became %s, %v", old, data, err)
		}
		raw, err := bson.Marshal(RealtimeJourney{JourneyRunDate: date})
		if err != nil || bson.Raw(raw).Lookup("journeyrundate").StringValue() != date.String() {
			t.Fatalf("BSON date from %s: %v", old, err)
		}
		var decoded RealtimeJourney
		if err := bson.Unmarshal(raw, &decoded); err != nil || decoded.JourneyRunDate != date {
			t.Fatalf("BSON date from %s became %v, %v", old, decoded.JourneyRunDate, err)
		}
	}
	if _, err := ParseServiceDate("2026-02-29"); err == nil {
		t.Fatal("accepted an invalid calendar date")
	}
}

func TestAvailabilityRangeUsesLocalDates(t *testing.T) {
	a := Availability{Match: []AvailabilityRule{{Type: AvailabilityDateRange, Value: "2026-12-31:2027-01-02"}}}
	loc := time.FixedZone("west", -10*3600)
	if a.MatchDate(time.Date(2026, 12, 30, 23, 0, 0, 0, loc)) || !a.MatchDate(time.Date(2027, 1, 2, 23, 0, 0, 0, loc)) {
		t.Fatal("availability compared UTC instants instead of the local calendar labels")
	}
}

func TestUndatedClockPrefersNearestRepeatedHour(t *testing.T) {
	loc, err := time.LoadLocation("Europe/London")
	if err != nil {
		t.Fatal(err)
	}
	clock := ServiceTimeAt(1, 30, 0)
	for _, hour := range []int{0, 1} {
		reference := time.Date(2026, 10, 25, hour, 31, 0, 0, time.UTC).In(loc)
		if got := clock.Nearest(reference); !got.Equal(reference.Add(-time.Minute)) {
			t.Errorf("01:30 near %v resolved to %v", reference, got)
		}
	}
}
