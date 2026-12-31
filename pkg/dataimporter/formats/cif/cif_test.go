package cif

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"go.mongodb.org/mongo-driver/bson"
)

func journeyWithLegs(legs ...*ctdf.JourneyPathItem) *ctdf.Journey {
	return &ctdf.Journey{Calls: ctdf.JourneyCallsFromLegs(legs...)}
}

func TestReferencedTIPLOCsMatchesJourneyStopSelection(t *testing.T) {
	cif := &CommonInterfaceFormat{
		TrainDefinitionSets: []*TrainDefinitionSet{
			{
				OriginLocation: OriginLocation{Location: " ORIGIN "},
				IntermediateLocations: []*IntermediateLocation{
					{Location: "MIDWAYA2", PublicArrivalTime: "1200"},
					{Location: "ZERO", PublicArrivalTime: "0000", PublicDepartureTime: "0000", Activity: "T"},
					{Location: "UP", PublicArrivalTime: "0000", PublicDepartureTime: "1410", Activity: "U"},
					{Location: "PASS   ", PublicArrivalTime: "0000"},
					{Location: "PASS2", PublicArrivalTime: "0000", PublicDepartureTime: "0000", Activity: "OP"},
				},
				TerminatingLocation: TerminatingLocation{Location: " TERMINA3"},
			},
		},
	}

	got := cif.referencedTIPLOCs()
	want := map[string]struct{}{
		"ORIGIN":  {},
		"MIDWAYA": {},
		"ZERO":    {},
		"UP":      {},
		"TERMINA": {},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("expected %v, got %v", want, got)
	}
}

func TestPreserveMatchingJourneyTrackRefs(t *testing.T) {
	existing := journeyWithLegs(
		&ctdf.JourneyPathItem{OriginStopRef: "a", DestinationStopRef: "b", TrackRef: "track-a-b"},
		&ctdf.JourneyPathItem{OriginStopRef: "b", DestinationStopRef: "c", TrackRef: "track-b-c"},
		&ctdf.JourneyPathItem{OriginStopRef: "c", DestinationStopRef: "d", TrackRef: "track-c-d"},
	)
	replacement := journeyWithLegs(
		&ctdf.JourneyPathItem{OriginStopRef: "a", DestinationStopRef: "b"},
		&ctdf.JourneyPathItem{OriginStopRef: "b", DestinationStopRef: "x"},
		&ctdf.JourneyPathItem{OriginStopRef: "c", DestinationStopRef: "d", TrackRef: "replacement-track"},
	)

	preserved := preserveMatchingJourneyTrackRefs(existing, replacement)
	if preserved != 1 {
		t.Fatalf("preserved %d track references, want 1", preserved)
	}
	if replacement.Leg(0).TrackRef != "track-a-b" {
		t.Fatalf("matching leg track ref = %q, want track-a-b", replacement.Leg(0).TrackRef)
	}
	if replacement.Leg(1).TrackRef != "" {
		t.Fatalf("changed leg inherited track ref %q", replacement.Leg(1).TrackRef)
	}
	if replacement.Leg(2).TrackRef != "replacement-track" {
		t.Fatalf("replacement track ref was overwritten with %q", replacement.Leg(2).TrackRef)
	}
}

func TestPreserveMatchingJourneyTrackRefsMatchesRepeatedLegsByOccurrence(t *testing.T) {
	existing := journeyWithLegs(
		&ctdf.JourneyPathItem{OriginStopRef: "a", DestinationStopRef: "b", TrackRef: "first"},
		&ctdf.JourneyPathItem{OriginStopRef: "a", DestinationStopRef: "b", TrackRef: "second"},
	)
	replacement := journeyWithLegs(
		&ctdf.JourneyPathItem{OriginStopRef: "a", DestinationStopRef: "b"},
		&ctdf.JourneyPathItem{OriginStopRef: "a", DestinationStopRef: "b"},
	)

	preserved := preserveMatchingJourneyTrackRefs(existing, replacement)
	if preserved != 2 {
		t.Fatalf("preserved %d track references, want 2", preserved)
	}
	if replacement.Leg(0).TrackRef != "first" || replacement.Leg(1).TrackRef != "second" {
		t.Fatalf("repeated leg refs = %q, %q", replacement.Leg(0).TrackRef, replacement.Leg(1).TrackRef)
	}
}

func TestCreateJourneyStoresPassingPathBetweenCalls(t *testing.T) {
	previousCache := stopTIPLOCCache
	t.Cleanup(func() { stopTIPLOCCache = previousCache })
	stopTIPLOCCache = map[string]*ctdf.Stop{
		"ORIGIN": {PrimaryIdentifier: "a"},
		"MID":    {PrimaryIdentifier: "b"},
		"END":    {PrimaryIdentifier: "c"},
	}
	cif := &CommonInterfaceFormat{}
	journey := cif.CreateJourneyFromTraindef("test", &TrainDefinitionSet{
		BasicSchedule:  BasicSchedule{PowerType: "DMU", TimingLoad: "156"},
		OriginLocation: OriginLocation{Location: "ORIGIN"},
		IntermediateLocations: []*IntermediateLocation{
			{Location: "PASSING2", PublicArrivalTime: "0000"},
			{Location: "OTHER", PublicArrivalTime: "0000"},
			{Location: "MID", PublicArrivalTime: "1200"},
			{Location: "PASSING2", PublicArrivalTime: "0000"},
		},
		TerminatingLocation: TerminatingLocation{Location: "END"},
	})
	if train := journey.DetailedRailInformation.Trains[0]; train.VehicleTypeName != "Class 156" || len(train.Carriages) != 0 {
		t.Fatalf("scheduled train has incorrect class details or a layout without a known length: %+v", train)
	}
	if got := journey.GetStopRefs(); !reflect.DeepEqual(got, []string{"a", "b", "c"}) {
		t.Fatalf("passenger stops = %v", got)
	}
	for i, want := range [][]string{{"gb-tiploc-PASSING", "gb-tiploc-OTHER"}, {"gb-tiploc-PASSING"}} {
		if got := journey.Leg(i).PassingPath; !reflect.DeepEqual(got, want) {
			t.Fatalf("leg %d passing path = %v, want %v", i, got, want)
		}
	}
}

func TestCIFOvernightCallsStoreDayOffsets(t *testing.T) {
	previousCache := stopTIPLOCCache
	t.Cleanup(func() { stopTIPLOCCache = previousCache })
	stopTIPLOCCache = map[string]*ctdf.Stop{
		"START": {PrimaryIdentifier: "start"},
		"MID":   {PrimaryIdentifier: "mid"},
		"END":   {PrimaryIdentifier: "end"},
	}
	for _, tc := range []struct {
		arrival, departure, wantArrival, wantDeparture string
	}{
		{"2359", "0000", "23:59:00", "24:00:00"},
		{"0000", "0000", "24:00:00", "24:00:00"},
		{"0000", "0002", "24:00:00", "24:02:00"},
		{"0010", "0011", "24:10:00", "24:11:00"},
	} {
		t.Run(tc.arrival+"-"+tc.departure, func(t *testing.T) {
			journey := (&CommonInterfaceFormat{}).CreateJourneyFromTraindef("test", &TrainDefinitionSet{
				OriginLocation: OriginLocation{Location: "START", PublicDepartureTime: "2355"},
				IntermediateLocations: []*IntermediateLocation{
					{Location: "MID", PublicArrivalTime: tc.arrival, PublicDepartureTime: tc.departure, Activity: "T"},
				},
				TerminatingLocation: TerminatingLocation{Location: "END", PublicArrivalTime: "0230"},
			})
			if len(journey.Calls) != 3 {
				t.Fatalf("passenger calls = %v", journey.GetStopRefs())
			}
			mid := journey.Calls[1]
			if mid.Arrival.String() != tc.wantArrival || mid.Departure.String() != tc.wantDeparture {
				t.Fatalf("middle call = %v–%v, want %s–%s", mid.Arrival, mid.Departure, tc.wantArrival, tc.wantDeparture)
			}
			data, err := bson.Marshal(journey)
			if err != nil {
				t.Fatal(err)
			}
			stored := bson.Raw(data).Lookup("calls", "2", "arrival").Time()
			if !stored.Equal(time.Date(0, 1, 2, 2, 30, 0, 0, time.UTC)) {
				t.Fatalf("stored final arrival = %v, want 02:30 on day two", stored)
			}
			// London moves to BST overnight. The train still arrives at 02:30 local time.
			serviceDay := time.Date(2026, 3, 28, 0, 0, 0, 0, time.UTC)
			got := ctdf.ScheduledTimeOnServiceDate(journey, 1, serviceDay, ctdf.BoardTypeArrival)
			if !got.Equal(time.Date(2026, 3, 29, 1, 30, 0, 0, time.UTC)) {
				t.Errorf("arrival = %v", got)
			}
		})
	}
}

func TestCIFUnpublishedTimesDoNotRollOver(t *testing.T) {
	previousCache := stopTIPLOCCache
	t.Cleanup(func() { stopTIPLOCCache = previousCache })
	stopTIPLOCCache = map[string]*ctdf.Stop{
		"START": {PrimaryIdentifier: "start"},
		"UP":    {PrimaryIdentifier: "up"},
		"DOWN":  {PrimaryIdentifier: "down"},
		"END":   {PrimaryIdentifier: "end"},
	}
	journey := (&CommonInterfaceFormat{}).CreateJourneyFromTraindef("test", &TrainDefinitionSet{
		OriginLocation: OriginLocation{Location: "START", PublicDepartureTime: "1300"},
		IntermediateLocations: []*IntermediateLocation{
			{Location: "UP", PublicArrivalTime: "0000", PublicDepartureTime: "1310", Activity: "U X"},
			{Location: "DOWN", PublicArrivalTime: "1320", PublicDepartureTime: "0000", Activity: "K D"},
		},
		TerminatingLocation: TerminatingLocation{Location: "END", PublicArrivalTime: "1330"},
	})
	if len(journey.Calls) != 4 || journey.Calls[1].Arrival != ctdf.ServiceTimeAt(13, 10, 0) ||
		journey.Calls[2].Departure != ctdf.ServiceTimeAt(13, 20, 0) || journey.Calls[3].Arrival != ctdf.ServiceTimeAt(13, 30, 0) ||
		journey.Calls[1].Allows(ctdf.JourneyPathItemActivitySetdown) || journey.Calls[2].Allows(ctdf.JourneyPathItemActivityPickup) {
		t.Fatalf("unexpected calls %+v", journey.Calls)
	}
}

func TestPassingPathBackfillKeepsLegacyTrack(t *testing.T) {
	existing := journeyWithLegs(
		&ctdf.JourneyPathItem{OriginStopRef: "a", DestinationStopRef: "b", TrackRef: "legacy"},
		&ctdf.JourneyPathItem{OriginStopRef: "b", DestinationStopRef: "c", PassingPath: []string{"old"}, TrackRef: "old-variant"},
	)
	replacement := journeyWithLegs(
		&ctdf.JourneyPathItem{OriginStopRef: "a", DestinationStopRef: "b", PassingPath: []string{"via"}},
		&ctdf.JourneyPathItem{OriginStopRef: "b", DestinationStopRef: "c", PassingPath: []string{"new"}},
	)
	if got := preserveMatchingJourneyTrackRefs(existing, replacement); got != 1 {
		t.Fatalf("preserved %d track references, want 1", got)
	}
	if replacement.Leg(0).TrackRef != "legacy" || replacement.Leg(1).TrackRef != "" {
		t.Fatalf("track refs = %q, %q", replacement.Leg(0).TrackRef, replacement.Leg(1).TrackRef)
	}
}

func TestMCARequiresTrailerPerMember(t *testing.T) {
	var c CommonInterfaceFormat
	prefix := "BS" + strings.Repeat(" ", 78) + "\nLT" + strings.Repeat(" ", 35) + "\n"
	if err := c.ParseMCA(strings.NewReader(prefix + "ZZ\n")); err != nil {
		t.Fatal(err)
	}
	if err := c.ParseMCA(strings.NewReader(prefix)); err == nil {
		t.Fatal("accepted truncated second member")
	}
}
