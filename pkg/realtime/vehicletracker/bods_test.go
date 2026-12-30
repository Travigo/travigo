package vehicletracker

import (
	"strings"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/realtime/vehicletracker/identifiers"
)

func TestNottinghamBODSDeparture(t *testing.T) {
	day := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)
	ref := "2066-NT1-Out-7001-NT3390B2-2026-12-30T12:20:00-2026-12-30"
	info := map[string]string{
		"OperatorRef": "gb-noc-NCTR", "PublishedLineName": "1", "ServiceNameRef": "NT1",
		"DirectionRef": "outbound", "BlockRef": "7001", "DestinationRef": "gb-atco-NT260007454",
		"VehicleJourneyRef": ref, "DatedVehicleJourneyRef": ref, "FramedVehicleJourneyDate": "2026-12-30",
	}
	s := identifiers.SiriVM{SourceDataset: "gb-dft-bods-sirivm-all", CurrentTime: day.Add(13 * time.Hour), IdentifyingInformation: info}
	dep, ok := parseBODSDeparture(s, day)
	if !ok || dep.origin != "gb-atco-3390B2" || dep.destination != "gb-atco-260007454" || dep.direction != "0" || !dep.clock.Equal(time.Date(0, 1, 1, 12, 20, 0, 0, time.UTC)) {
		t.Fatalf("unexpected Nottingham departure %+v", dep)
	}
	for k, v := range map[string]string{
		"BlockRef": "7002", "ServiceNameRef": "NT2", "PublishedLineName": "2", "DirectionRef": "inbound",
		"FramedVehicleJourneyDate": "2026-12-29", "DatedVehicleJourneyRef": "different",
		"OriginRef": "supplied", "DestinationRef": "gb-atco-NT", "OriginAimedDepartureTime": "2026-12-30T12:30:00Z",
	} {
		old := info[k]
		info[k] = v
		if _, ok := parseBODSDeparture(s, day); ok {
			t.Errorf("accepted conflicting %s", k)
		}
		info[k] = old
	}
	next := strings.Replace(ref, "30T12:20", "31T00:02", 1)
	info["VehicleJourneyRef"], info["DatedVehicleJourneyRef"] = next, next
	if d, ok := parseBODSDeparture(s, day); !ok || !d.clock.Equal(time.Date(0, 1, 2, 0, 2, 0, 0, time.UTC)) {
		t.Fatalf("lost next-day offset %+v", d)
	}
}

func TestBrightonBODSDeparture(t *testing.T) {
	day := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)
	info := map[string]string{
		"OperatorRef": "gb-noc-BHBC", "PublishedLineName": "1X", "ServiceNameRef": "1X",
		"DirectionRef": "outbound", "OriginRef": "gb-atco-149000006525", "DestinationRef": "gb-atco-149000006972",
		"DatedVehicleJourneyRef": "60", "TicketMachineJourneyCode": "1253",
	}
	observed := day.Add(13 * time.Hour)
	s := identifiers.SiriVM{SourceDataset: "gb-dft-bods-sirivm-all", CurrentTime: observed, IdentifyingInformation: info}
	dep, ok := parseBODSDeparture(s, day)
	if !ok || !dep.clock.Equal(time.Date(0, 1, 1, 12, 53, 0, 0, time.UTC)) {
		t.Fatal("missing ticket machine departure")
	}
	for _, code := range []string{"", "053", "2401", "1260", "VJ12"} {
		info["TicketMachineJourneyCode"] = code
		if _, ok := parseBODSDeparture(s, day); ok {
			t.Errorf("accepted invalid ticket code %q", code)
		}
	}
	info["TicketMachineJourneyCode"] = "1253"
	s.SourceDataset = "another-feed"
	if _, ok := parseBODSDeparture(s, day); ok {
		t.Fatal("interpreted ticket code on another feed")
	}
	candidate := func(origin, destination string) *ctdf.Journey {
		return &ctdf.Journey{
			PrimaryIdentifier: "trip", DepartureTimezone: "Europe/London",
			Availability: &ctdf.Availability{Match: []ctdf.AvailabilityRule{{Type: ctdf.AvailabilityDate, Value: "2026-12-30"}}},
			Calls:        []ctdf.JourneyCall{{StopRef: origin, Departure: dep.clock, Start: true}, {StopRef: destination, Arrival: dep.clock.Add(52 * time.Minute), End: true}}}
	}
	exact := candidate(dep.origin, dep.destination)
	partial := candidate(dep.origin, "different")
	unrelated := candidate("other", "different")
	inactive := candidate(dep.origin, dep.destination)
	inactive.Availability.Match[0].Value = "2026-12-31"
	wrongMinute := candidate(dep.origin, dep.destination)
	wrongMinute.Calls[0].Departure = dep.clock.Add(time.Minute)
	for _, tc := range []struct {
		name string
		rows []*ctdf.Journey
		want *ctdf.Journey
		gps  bool
	}{
		{"exact", []*ctdf.Journey{inactive, exact}, exact, false},
		{"wrong minute", []*ctdf.Journey{wrongMinute}, nil, false},
		{"duplicate", []*ctdf.Journey{exact, exact}, nil, false},
		{"one matching terminal", []*ctdf.Journey{partial}, partial, true},
		{"ambiguous departure", []*ctdf.Journey{partial, unrelated}, nil, false},
		{"no terminal", []*ctdf.Journey{unrelated}, nil, false},
	} {
		got, gps, err := dep.selectTrip(tc.rows, day, observed)
		if err != nil || got != tc.want || gps != tc.gps {
			t.Errorf("%s: got %p GPS %t err %v", tc.name, got, gps, err)
		}
	}
	if got, _, _ := dep.selectTrip([]*ctdf.Journey{exact}, day, day); got != nil {
		t.Fatal("matched a departure many hours away")
	}
	dep.brighton = false
	if got, _, _ := dep.selectTrip([]*ctdf.Journey{partial}, day, observed); got != nil {
		t.Fatal("allowed partial Nottingham endpoints")
	}
	point := func(x float64) ctdf.Location { return ctdf.Location{Type: "Point", Coordinates: []float64{x, 50.82}} }
	partial.Calls[0].Outgoing = &ctdf.JourneyLeg{Track: []ctdf.Location{point(-0.14), point(-0.13)}}
	for _, tc := range []struct {
		location ctdf.Location
		want     bool
	}{{point(-0.135), true}, {point(-0.1), false}, {ctdf.Location{}, false}} {
		if match, err := bodsPositionMatches(partial, tc.location); err != nil || match != tc.want {
			t.Errorf("GPS %v: got %t, %v", tc.location, match, err)
		}
	}
}
