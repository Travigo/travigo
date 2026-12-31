package identifiers

import (
	"regexp"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/dataimporter/formats/gtfs/nyct"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestSubwayJourneyCalendarMatching(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	for _, tt := range []struct {
		name string
		trip string
		docs []bson.D
		want string
		fail bool
	}{
		{name: "inactive candidates do not hide valid trip", docs: []bson.D{
			subwayJourney("old1", "2026-11-03", false), subwayJourney("old2", "2026-11-02", false), subwayJourney("valid", "2026-11-04", false),
		}, want: "valid"},
		{name: "calendar exception", docs: []bson.D{subwayJourney("excluded", "2026-11-04", true)}, fail: true},
		{name: "ambiguous", docs: []bson.D{subwayJourney("one", "2026-11-04", false), subwayJourney("two", "2026-11-04", false)}, fail: true},
		{name: "unmatched", fail: true},
		{name: "full path resolves collision", trip: "095950_2..N14R", docs: []bson.D{
			subwayPathJourney("other", "095950_2..N06R"), subwayPathJourney("wanted", "095950_2..N14R"),
		}, want: "wanted"},
		{name: "missing path refuses collision", trip: "095950_2..N", docs: []bson.D{
			subwayPathJourney("other", "095950_2..N06R"), subwayPathJourney("wanted", "095950_2..N14R"),
		}, fail: true},
		{name: "pathless unique fallback", trip: "095950_2..N", docs: []bson.D{subwayPathJourney("wanted", "095950_2..N14R")}, want: "wanted"},
		{name: "unknown path unique fallback", trip: "095950_2..N99R", docs: []bson.D{subwayPathJourney("wanted", "095950_2..N14R")}, want: "wanted"},
		{name: "unknown path refuses collision", trip: "095950_2..N99R", docs: []bson.D{subwayPathJourney("one", "095950_2..N06R"), subwayPathJourney("two", "095950_2..N14R")}, fail: true},
		{name: "shuttle exact match", trip: "021150_GS.N01R", docs: []bson.D{subwayPathJourney("shuttle", "021150_GS.N01R")}, want: "shuttle"},
	} {
		mt.Run(tt.name, func(mt *mtest.T) {
			previous := database.Instance
			database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
			defer func() { database.Instance = previous }()
			mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+".journeys", mtest.FirstBatch, tt.docs...))
			identifier := GTFSRT{IdentifyingInformation: map[string]string{"LinkedDataset": nyct.SubwayDataset, "TripID": "021150_2..N", "TripStartDate": "20261104"}}
			if tt.trip != "" {
				identifier.IdentifyingInformation["TripID"] = tt.trip
			}
			got, err := identifier.IdentifyJourney()
			if (err != nil) != tt.fail || got != tt.want {
				mt.Fatalf("got %q, %v; want %q, failure %v", got, err, tt.want, tt.fail)
			}
			command := mt.GetStartedEvent().Command
			filter := command.Lookup("filter").Document()
			key := nyct.TripKey(identifier.IdentifyingInformation["TripID"])
			if filter.Lookup("datasource.datasetid").StringValue() != nyct.SubwayDataset || filter.Lookup("otheridentifiers.GTFS-TripID").Document().Lookup("$regex").StringValue() != "^"+regexp.QuoteMeta(key)+"[A-Za-z0-9]*$" {
				mt.Fatal("incorrect query", filter)
			}
			if _, err := command.LookupErr("limit"); err == nil {
				mt.Fatal("query limits candidates before date filtering")
			}
		})
	}
}

func subwayJourney(id, date string, exclude bool) bson.D {
	availability := bson.M{"match": bson.A{bson.M{"type": "Date", "value": date}}}
	if exclude {
		availability["exclude"] = bson.A{bson.M{"type": "Date", "value": date}}
	}
	return bson.D{{Key: "primaryidentifier", Value: id}, {Key: "availability", Value: availability}}
}

func TestSubwayRejectsInvalidIdentity(t *testing.T) {
	for _, tt := range []struct{ trip, date string }{
		{"021150_2..N", ""}, {"021150_2..N", "20260230"}, {"bad", "20261104"},
	} {
		identifier := GTFSRT{IdentifyingInformation: map[string]string{"LinkedDataset": nyct.SubwayDataset, "TripID": tt.trip, "TripStartDate": tt.date}}
		if _, err := identifier.IdentifyJourney(); err == nil {
			t.Fatalf("accepted invalid identity %+v", tt)
		}
	}
}

func TestSubwayDoesNotReturnPartialResultAfterCursorError(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("getMore error", func(mt *mtest.T) {
		previous := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		defer func() { database.Instance = previous }()
		mt.AddMockResponses(
			mtest.CreateCursorResponse(123, mt.DB.Name()+".journeys", mtest.FirstBatch, subwayJourney("valid", "2026-11-04", false)),
			mtest.CreateCommandErrorResponse(mtest.CommandError{Code: 1, Message: "cursor failed"}),
			mtest.CreateSuccessResponse(),
		)
		identifier := GTFSRT{IdentifyingInformation: map[string]string{"LinkedDataset": nyct.SubwayDataset, "TripID": "021150_2..N", "TripStartDate": "20261104"}}
		if got, err := identifier.IdentifyJourney(); err == nil || got != "" {
			mt.Fatalf("returned partial result %q, %v", got, err)
		}
	})
}

func subwayPathJourney(id, trip string) bson.D {
	return append(subwayJourney(id, "2026-11-04", false), bson.E{Key: "otheridentifiers", Value: bson.M{"GTFS-TripID": trip}})
}

func TestRegionalTripResolution(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	trip := func(id, via, day string, delay int) bson.D {
		clock := ctdf.ServiceTimeAt(10, 0, 0)
		return append(subwayJourney(id, day, false), bson.E{Key: "calls", Value: bson.A{
			bson.M{"start": true, "stopref": "A", "departure": clock},
			bson.M{"stopref": via, "arrival": clock.Add(time.Duration(10+delay) * time.Minute)},
			bson.M{"end": true, "stopref": "C", "arrival": clock.Add(20 * time.Minute)},
		}})
	}
	const date = "2026-12-15"
	first := trip("east", "B", date, 0)
	for _, tc := range []struct {
		name  string
		other bson.D
		stops []string
		want  string
	}{
		{"same calls and times", trip("west", "B", date, 0), nil, "east"},
		{"different time", trip("west", "B", date, 2), nil, ""},
		{"different route", trip("west", "D", date, 0), nil, ""},
		{"ordered evidence", trip("west", "D", date, 0), []string{"A", "D", "C"}, "west"},
		{"reversed evidence", trip("west", "D", date, 0), []string{"C", "D", "A"}, ""},
		{"inactive alternative", trip("west", "D", "2026-12-14", 0), nil, "east"},
	} {
		mt.Run(tc.name, func(mt *mtest.T) {
			old := database.Instance
			database.Instance = &database.MongoInstance{Database: mt.DB, Client: mt.Client}
			defer func() { database.Instance = old }()
			for range 2 {
				mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+".journeys", mtest.FirstBatch, tc.other, first))
			}
			r := GTFSRT{IdentifyingInformation: map[string]string{"TripID": "123", "TripStartDate": "20261215", "LinkedDataset": "gb-dft-bods-gtfs-schedule-*"}, StopIDs: tc.stops}
			id, err := r.IdentifyJourney()
			if id != tc.want || (err != nil) != (tc.want == "") {
				mt.Fatalf("got %q, %v", id, err)
			}
		})
	}
}

func TestTripCalendarAndFrequency(t *testing.T) {
	date := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	r := GTFSRT{IdentifyingInformation: map[string]string{"TripStartTime": "25:15:00"}}
	rows := []ctdf.Journey{
		{PrimaryIdentifier: "inactive", Availability: &ctdf.Availability{}},
		{PrimaryIdentifier: "other", OtherIdentifiers: map[string]string{"GTFS-TripStartTime": "25:20:00"}},
		{PrimaryIdentifier: "wanted", OtherIdentifiers: map[string]string{"GTFS-TripStartTime": "25:15:00"}},
	}
	if got := r.activeTrips(rows, date); len(got) != 1 || got[0].PrimaryIdentifier != "wanted" {
		t.Fatalf("wrong candidates %+v", got)
	}
}

func TestGTFSServiceDateAfterSkippedMidnight(t *testing.T) {
	// At 01:15 on the 7th, the trip belongs to the 6th, which had no midnight.
	j := &ctdf.Journey{
		DataSource:        &ctdf.DataSourceReference{OriginalFormat: "gtfs-schedule"},
		DepartureTimezone: "America/Santiago",
		Availability:      &ctdf.Availability{Match: []ctdf.AvailabilityRule{{Type: ctdf.AvailabilityDate, Value: "2026-09-06"}}},
		Calls:             []ctdf.JourneyCall{{Departure: ctdf.ServiceTimeAt(25, 0, 0)}, {Arrival: ctdf.ServiceTimeAt(25, 30, 0)}},
	}
	observed := time.Date(2026, 9, 7, 4, 15, 0, 0, time.UTC)
	if got := GTFSServiceDate(j, observed); got.Format(time.DateOnly) != "2026-09-06" {
		t.Fatalf("service date = %v", got)
	}
}

func TestRegionalSiriAndGTFSAgree(t *testing.T) {
	clock := ctdf.ServiceTimeAt(10, 0, 0)
	row := func(id string) *ctdf.Journey {
		return &ctdf.Journey{
			PrimaryIdentifier: id, ServiceRef: id + "-route", OperatorRef: "op",
			OtherIdentifiers: map[string]string{"GTFS-TripID": "T", "GTFS-RouteID": "R"},
			Calls:            []ctdf.JourneyCall{{StopRef: "A", Start: true, Departure: clock}, {StopRef: "B", End: true, Arrival: clock.Add(time.Hour)}},
		}
	}
	s := SiriVM{SourceDataset: "gb-dft-bods-sirivm-all", IdentifyingInformation: map[string]string{"OriginAimedDepartureTime": "2026-12-15T10:00:00Z", "OriginRef": "A", "DestinationRef": "B"}}
	rows := []*ctdf.Journey{row("west"), row("east")}
	gtfs, err := (&GTFSRT{}).resolveTrips(rows)
	if err != nil || gtfs != "east" {
		t.Fatal(gtfs, err)
	}
	got, err := s.narrowJourneys(rows, true)
	if err != nil || got.PrimaryIdentifier != gtfs {
		t.Fatal(got, err)
	}
	rows[0].Calls[1].Arrival = clock.Add(45 * time.Minute)
	if _, err := s.narrowJourneys(rows, true); err == nil {
		t.Fatal("accepted conflicting arrival times")
	}
}

func TestPublicationInvalidatesRegionalMappings(t *testing.T) {
	now := time.Now()
	versions := []ctdf.DatasetVersion{
		{Dataset: "gb-dft-bods-gtfs-schedule-east", PublishedJourneysVersion: now},
		{Dataset: "gb-dft-bods-gtfs-schedule-west", PublishedJourneysVersion: now.Add(-time.Hour)},
		{Dataset: "cy-motion-npt-gtfs-schedule", PublishedJourneysVersion: now},
		{Dataset: "cy-motion-emel-gtfs-schedule", PublishedJourneysVersion: now.Add(-time.Hour)},
	}
	before := publicationKeys(versions)
	versions[1].PublishedJourneysVersion = now.Add(-time.Minute)
	after := publicationKeys(versions)
	const linked = "gb-dft-bods-gtfs-schedule-*"
	if before[linked] == after[linked] || before[versions[0].Dataset] != after[versions[0].Dataset] {
		t.Fatal(before, after)
	}
	const cyprus = "cy-motion-*-gtfs-schedule"
	if before[cyprus] == "" || before[cyprus] != after[cyprus] {
		t.Fatal("unrelated publication changed the Cyprus mapping")
	}
	versions[3].PublishedJourneysVersion = now
	if publicationKeys(versions)[cyprus] == after[cyprus] {
		t.Fatal("a new Limassol timetable must invalidate the shared Cyprus mapping")
	}
}
