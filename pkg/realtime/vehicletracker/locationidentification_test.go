package vehicletracker

import (
	"slices"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestLocationFallbackFiltersServiceDateAndBatchesTracks(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("cold and warm geometry", func(mt *mtest.T) {
		oldDatabase := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = oldDatabase })

		asDocument := func(value any) bson.D {
			mt.Helper()
			encoded, err := bson.Marshal(value)
			if err != nil {
				mt.Fatal(err)
			}
			var document bson.D
			if err := bson.Unmarshal(encoded, &document); err != nil {
				mt.Fatal(err)
			}
			return document
		}
		candidate := func(id, wholeTrack, legTrack string, availability *ctdf.Availability) bson.D {
			return asDocument(&ctdf.Journey{
				PrimaryIdentifier: id,
				Availability:      availability,
				TrackRef:          wholeTrack,
				Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{
					OriginStopRef: "A", DestinationStopRef: "B", TrackRef: legTrack,
				}),
			})
		}
		point := func(x, y float64) ctdf.Location {
			return ctdf.Location{Type: "Point", Coordinates: []float64{x, y}}
		}
		track := func(ref string, latitude float64) bson.D {
			return asDocument(&ctdf.JourneyTrack{
				PrimaryIdentifier: ref,
				Track:             []ctdf.Location{point(0, latitude), point(0.01, latitude)},
			})
		}
		legRef, wholeRef := mt.Name()+":leg", mt.Name()+":whole"
		journeys := mtest.CreateCursorResponse(0, mt.DB.Name()+".journeys", mtest.FirstBatch,
			candidate("sunday-only", mt.Name()+":inactive", "", &ctdf.Availability{
				Match: []ctdf.AvailabilityRule{{Type: ctdf.AvailabilityDayOfWeek, Value: "Sunday"}},
			}),
			candidate("winner", wholeRef, legRef, nil),
			candidate("farther", wholeRef, "", nil),
		)
		mt.AddMockResponses(journeys, journeys, mtest.CreateCursorResponse(0, mt.DB.Name()+".journey_tracks", mtest.FirstBatch,
			track(legRef, 51), track(wholeRef, 51.001),
		), journeys, journeys)

		date := time.Date(2026, time.November, 16, 12, 0, 0, 0, time.UTC)
		for _, attempt := range []string{"cold", "warm"} {
			if got, err := matchLocationJourney([]string{"service"}, &date, point(0.005, 51), nil, "", nil, time.Time{}); err != nil || got != "winner" {
				mt.Fatalf("%s geometry: matched %q, want winner", attempt, got)
			}
		}
		events := mt.GetAllStartedEvents()
		var collections []string
		for _, event := range events {
			collections = append(collections, event.Command.Lookup("find").StringValue())
		}
		if want := []string{"journeys", "journeys", "journey_tracks", "journeys", "journeys"}; !slices.Equal(collections, want) {
			mt.Fatalf("queried collections %v, want %v", collections, want)
		}
		values, err := events[2].Command.Lookup("filter", "primaryidentifier", "$in").Array().Values()
		if err != nil {
			mt.Fatal(err)
		}
		if len(values) != 2 || values[0].StringValue() != legRef || values[1].StringValue() != wholeRef {
			mt.Fatalf("track references %v, want the two distinct eligible references", values)
		}
	})
}

func TestLocationCandidateLimitAppliesAfterAvailabilityFiltering(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("active candidates beyond initial prefix", func(mt *mtest.T) {
		oldDatabase := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = oldDatabase })

		inactive := &ctdf.Availability{Match: []ctdf.AvailabilityRule{{Type: ctdf.AvailabilityDayOfWeek, Value: "Sunday"}}}
		rows := make([]bson.D, 0, maxLocationCandidates+1)
		for index := range maxLocationCandidates + 1 {
			journey := &ctdf.Journey{
				PrimaryIdentifier: "inactive-" + time.Unix(int64(index), 0).UTC().Format("150405"),
				Availability:      inactive,
				Calls:             ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{OriginStopRef: "a", DestinationStopRef: "b"}),
			}
			encoded, err := bson.Marshal(journey)
			if err != nil {
				mt.Fatal(err)
			}
			var row bson.D
			if err := bson.Unmarshal(encoded, &row); err != nil {
				mt.Fatal(err)
			}
			rows = append(rows, row)
		}
		active := &ctdf.Journey{
			PrimaryIdentifier: "active-after-prefix",
			Availability:      &ctdf.Availability{Match: []ctdf.AvailabilityRule{{Type: ctdf.AvailabilityMatchAll}}},
			Calls:             ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{OriginStopRef: "a", DestinationStopRef: "b"}),
		}
		encoded, err := bson.Marshal(active)
		if err != nil {
			mt.Fatal(err)
		}
		var activeRow bson.D
		if err := bson.Unmarshal(encoded, &activeRow); err != nil {
			mt.Fatal(err)
		}
		rows = append(rows, activeRow)
		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, mt.DB.Name()+".journeys", mtest.FirstBatch, rows...),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".journeys", mtest.FirstBatch, activeRow),
		)

		date := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
		journeys, err := loadLocationCandidates([]string{"service"}, date, "", nil, time.Time{})
		if err != nil || len(journeys) != 1 || journeys[0].PrimaryIdentifier != "active-after-prefix" {
			mt.Fatalf("active journeys = %v, %v; want active candidate after inactive prefix", journeys, err)
		}
		command := mt.GetStartedEvent().Command
		if limit := command.Lookup("limit").Int64(); limit != maxLocationCandidateScan+1 {
			mt.Fatalf("candidate query limit = %d, want scan budget plus one (%d)", limit, maxLocationCandidateScan+1)
		}
	})
}

func TestLocationJourneyDepartureHintFiltersRepeatedRuns(t *testing.T) {
	journey := &ctdf.Journey{
		PrimaryIdentifier: "scheduled-run",
		DepartureTime:     time.Date(0, 1, 1, 9, 30, 0, 0, time.UTC),
		Calls: []ctdf.JourneyCall{
			{StopRef: "origin", Start: true, Departure: time.Date(0, 1, 1, 9, 30, 0, 0, time.UTC)},
			{StopRef: "destination", End: true, Arrival: time.Date(0, 1, 1, 10, 0, 0, 0, time.UTC)},
		},
	}
	for _, test := range []struct {
		name       string
		sourceType string
		info       map[string]string
		want       bool
	}{
		{
			name:       "siri aimed departure at origin",
			sourceType: "siri-vm",
			info:       map[string]string{"OriginRef": "origin", "DestinationRef": "destination", "OriginAimedDepartureTime": "2026-11-30T09:34:00Z"},
			want:       true,
		},
		{
			name:       "siri off-time",
			sourceType: "siri-vm",
			info:       map[string]string{"OriginRef": "origin", "DestinationRef": "destination", "OriginAimedDepartureTime": "2026-11-30T10:30:00Z"},
		},
		{
			name:       "invalid siri aimed time",
			sourceType: "siri-vm",
			info:       map[string]string{"OriginRef": "origin", "OriginAimedDepartureTime": "bad"},
		},
		{
			name:       "gtfs trip start time",
			sourceType: "GTFS-RT",
			info:       map[string]string{"TripStartTime": "09:34:00"},
			want:       true,
		},
		{
			name:       "gtfs extended service day clock",
			sourceType: "GTFS-RT",
			info:       map[string]string{"TripStartTime": "33:34:00"},
			want:       true,
		},
		{
			name:       "gtfs off-time",
			sourceType: "GTFS-RT",
			info:       map[string]string{"TripStartTime": "10:30:00"},
		},
		{
			name:       "no time hint preserves fallback",
			sourceType: "GTFS-RT",
			info:       map[string]string{},
			want:       true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := locationJourneyMatchesDeparture(journey, test.sourceType, test.info); got != test.want {
				t.Fatalf("departure match = %t, want %t", got, test.want)
			}
		})
	}
	london := *journey
	london.DepartureTimezone = "Europe/London"
	if !locationJourneyMatchesDeparture(&london, "siri-vm", map[string]string{
		"OriginRef": "origin", "OriginAimedDepartureTime": "2026-07-01T08:30:00Z",
	}) {
		t.Fatal("SIRI UTC aimed departure was not compared in the service timezone")
	}
}

func TestLocationSiriEndpointPrefilterRequiresOrderedConnectedCalls(t *testing.T) {
	journey := &ctdf.Journey{Calls: []ctdf.JourneyCall{
		{StopRef: "origin", Start: true},
		{StopRef: "gap-end", End: true},
		{StopRef: "destination", Start: true},
		{StopRef: "terminal", End: true},
	}}
	if locationJourneyMatchesSiriEndpoints(journey, "origin", "destination") {
		t.Fatal("GPS prefilter accepted endpoints separated by a journey gap")
	}
}

func TestUndatedLocationPreservesGTFSClockAcrossSpringChange(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("service day starts before midnight", func(mt *mtest.T) {
		old := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = old })
		// On 29 March 2026 the GTFS origin (local noon minus 12 hours)
		// is 23:00 UTC on the 28th. A 00:30 departure is five minutes away.
		observed := time.Date(2026, 3, 28, 23, 25, 0, 0, time.UTC)
		clock := time.Date(0, 1, 1, 0, 30, 0, 0, time.UTC)
		row := bson.D{{Key: "primaryidentifier", Value: "run"}, {Key: "departuretimezone", Value: "Europe/London"}, {Key: "datasource", Value: bson.M{"originalformat": "gtfs-schedule"}}, {Key: "calls", Value: []ctdf.JourneyCall{{Start: true, StopRef: "a", Departure: clock}, {End: true, StopRef: "b", Arrival: clock.Add(20 * time.Minute)}}}}
		for range 2 {
			mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+".journeys", mtest.FirstBatch, row))
		}
		matches, err := loadLocationCandidates([]string{"service"}, time.Time{}, "GTFS-RT", nil, observed)
		if err != nil || len(matches) != 1 {
			mt.Fatalf("expected one matching run, got %v, %v", matches, err)
		}
		for _, event := range mt.GetAllStartedEvents() {
			if event.Command.Lookup("projection", "datasource.originalformat").IsZero() {
				mt.Fatal("query omitted the GTFS clock convention")
			}
		}
	})
}
