package identifiers

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/realtime/telemetry"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func siriTestCalls(origin, destination string, originArrival, departure, destinationArrival time.Time) bson.A {
	return bson.A{
		bson.M{"stopref": origin, "start": true, "arrival": originArrival, "departure": departure},
		bson.M{"stopref": destination, "end": true, "arrival": destinationArrival},
	}
}

func TestSameServiceNameNormalizesCommonPresentationDifferences(t *testing.T) {
	for _, test := range []struct{ left, right string }{
		{" X 1 ", "x-1"},
		{"A/12", "a12"},
		{"25", "Route 25"},
	} {
		if !sameServiceName(test.left, test.right) {
			t.Fatalf("%q and %q should match", test.left, test.right)
		}
	}
}

func TestSiriJourneyCacheKeyIncludesEveryServiceNameAndAbsoluteDepartureMinute(t *testing.T) {
	date := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	base := SiriVM{SourceDataset: "source", IdentifyingInformation: map[string]string{
		"LinkedDataset": "schedule", "OperatorRef": "operator", "PublishedLineName": "12",
		"ServiceNameRef": "service-a", "OriginAimedDepartureTime": "2026-11-30T10:00:00Z",
	}}
	baseKey := base.journeyCacheKey(date)
	otherServiceName := SiriVM{SourceDataset: base.SourceDataset, IdentifyingInformation: map[string]string{
		"LinkedDataset": "schedule", "OperatorRef": "operator", "PublishedLineName": "12",
		"ServiceNameRef": "service-b", "OriginAimedDepartureTime": "2026-11-30T10:00:00Z",
	}}
	if otherServiceName.journeyCacheKey(date) == baseKey {
		t.Fatal("cache key ignored ServiceNameRef when PublishedLineName was present")
	}
	differentInstant := SiriVM{SourceDataset: base.SourceDataset, IdentifyingInformation: map[string]string{
		"LinkedDataset": "schedule", "OperatorRef": "operator", "PublishedLineName": "12",
		"ServiceNameRef": "service-a", "OriginAimedDepartureTime": "2026-11-30T10:00:00+01:00",
	}}
	if differentInstant.journeyCacheKey(date) == baseKey {
		t.Fatal("cache key collided for different absolute departure times with the same wall clock")
	}
	base.IdentifyingInformation["DestinationAimedArrivalTime"] = "2026-11-30T10:45:00Z"
	if base.journeyCacheKey(date) == baseKey {
		t.Fatal("cache key ignored the destination aimed arrival")
	}
}

func TestSiriServicesIncludeMergedServiceAliases(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("source service refs", func(mt *mtest.T) {
		previous := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = previous })

		mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+".services", mtest.FirstBatch, bson.D{
			{Key: "primaryidentifier", Value: "canonical-service"},
			{Key: "otheridentifiers", Value: bson.A{"gb-dft-service-route-12", "gtfs-route-12"}},
			{Key: "servicename", Value: "12"},
			{Key: "operatorref", Value: "gb-noc-OP12"},
		}))

		operator := &ctdf.Operator{
			PrimaryIdentifier: "operator-id",
			OtherIdentifiers:  []string{"gb-noc-OP12"},
		}
		got, err := getSiriServices(operator, true, "12")
		if err != nil {
			mt.Fatalf("get SIRI services: %v", err)
		}
		want := []string{"canonical-service", "gb-dft-service-route-12", "gtfs-route-12"}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			mt.Fatalf("service refs = %v, want canonical ID and merged aliases %v", got, want)
		}
		commands := mt.GetAllStartedEvents()
		if len(commands) != 1 {
			mt.Fatalf("sent %d Mongo commands, want 1", len(commands))
		}
		projection := commands[0].Command.Lookup("projection").Document()
		if value := projection.Lookup("otheridentifiers"); value.Type == 0 {
			mt.Fatal("service query did not project merged service aliases")
		}
	})
}

func TestSiriReportsCandidatesForEachAttemptedFallback(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("all fallbacks", func(mt *mtest.T) {
		previous := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = previous })
		operatorRef := mt.Name() + time.Now().String()
		available := bson.D{
			{Key: "primaryidentifier", Value: "available"},
			{Key: "availability", Value: bson.M{"match": bson.A{bson.M{"type": "MatchAll"}}}},
			{Key: "direction", Value: "outbound"},
			{Key: "calls", Value: siriTestCalls("origin", "dest", time.Time{}, time.Date(0, 1, 2, 1, 30, 0, 0, time.UTC), time.Time{})},
		}
		unavailable := bson.D{
			{Key: "primaryidentifier", Value: "unavailable"},
			{Key: "calls", Value: siriTestCalls("origin", "dest", time.Time{}, time.Time{}, time.Time{})},
		}
		wrongDirection := bson.D{
			{Key: "primaryidentifier", Value: "wrong-direction"},
			{Key: "availability", Value: bson.M{"match": bson.A{bson.M{"type": "MatchAll"}}}},
			{Key: "direction", Value: "inbound"},
			{Key: "departuretime", Value: time.Date(0, 1, 2, 1, 30, 0, 0, time.UTC)},
			{Key: "calls", Value: siriTestCalls("origin", "dest", time.Time{}, time.Date(0, 1, 2, 1, 30, 0, 0, time.UTC), time.Time{})},
		}
		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, mt.DB.Name()+".operators", mtest.FirstBatch,
				bson.D{{Key: "primaryidentifier", Value: operatorRef}}),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".services", mtest.FirstBatch,
				bson.D{{Key: "primaryidentifier", Value: "service"}, {Key: "servicename", Value: "1"}}),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".journeys", mtest.FirstBatch, unavailable),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".journeys", mtest.FirstBatch),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".journeys", mtest.FirstBatch, wrongDirection, available, unavailable),
		)

		before := telemetry.Snapshot().SiriMatching
		identifier := SiriVM{IdentifyingInformation: map[string]string{
			"OperatorRef": operatorRef, "PublishedLineName": "1", "VehicleJourneyRef": "trip",
			"BlockRef": "block", "OriginRef": "origin", "FramedVehicleJourneyDate": "2026-11-10",
			"DirectionRef": "outbound", "OriginAimedDepartureTime": "2026-11-10T01:30:00+00:00",
		}}
		if got, err := identifier.IdentifyJourney(); err != nil || got != "available" {
			mt.Fatalf("stops fallback returned %q, %v", got, err)
		}
		after := telemetry.Snapshot().SiriMatching
		for name, want := range map[string][3]int64{
			"journey_ref": {1, 0, 0},
			"block_ref":   {0, 0, 0},
			"stops":       {3, 2, 1},
		} {
			a, b := before[name], after[name]
			if b.Lookup.Count-a.Lookup.Count != 1 || b.Narrowing.Count-a.Narrowing.Count != 1 {
				mt.Errorf("%s did not record one lookup and narrowing attempt", name)
			}
			if got := [3]int64{b.Candidates - a.Candidates, b.Available - a.Available, b.Matches - a.Matches}; got != want {
				mt.Errorf("%s candidates, available and matches = %v, want %v", name, got, want)
			}
		}
		commands := mt.GetAllStartedEvents()
		if len(commands) != 5 {
			mt.Fatalf("sent %d MongoDB commands, want 5", len(commands))
		}
		filter := commands[2].Command.Lookup("filter").Document()
		clauses, err := filter.Lookup("$or").Array().Values()
		if err != nil || len(clauses) != 5 {
			mt.Fatalf("unexpected indexed reference filter %v", filter)
		}
		for _, clause := range clauses {
			if clause.Document().Lookup("serviceref", "$in", "0").StringValue() != "service" {
				mt.Fatalf("service reference is missing from indexed OR branch %v", clause)
			}
		}
		filter = commands[4].Command.Lookup("filter").Document()
		if filter.Lookup("originstoprefs").StringValue() != "origin" {
			mt.Fatalf("unexpected stop filter %v", filter)
		}
		if _, err := filter.LookupErr("$expr"); err == nil {
			mt.Fatalf("stop lookup still has a departure-time expression: %v", filter)
		}
		if got, err := identifier.IdentifyJourney(); err != nil || got != "available" || len(mt.GetAllStartedEvents()) != len(commands) {
			mt.Fatalf("repeat lookup did not reuse the match: %q, %v", got, err)
		}
	})
}

func TestSameServiceNameDoesNotMatchDifferentRoutes(t *testing.T) {
	if sameServiceName("25", "26") {
		t.Fatal("different service names matched")
	}
}

func TestSiriServiceNamesPreferExactMatchesBeforeSuffixFallback(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("exact over number suffix", func(mt *mtest.T) {
		previous := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = previous })
		mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+".services", mtest.FirstBatch,
			bson.D{{Key: "primaryidentifier", Value: "numeric-route"}, {Key: "servicename", Value: "25"}, {Key: "operatorref", Value: "op"}},
			bson.D{{Key: "primaryidentifier", Value: "named-route"}, {Key: "servicename", Value: "Route 25"}, {Key: "operatorref", Value: "op"}},
		))
		got, err := getSiriServices(&ctdf.Operator{PrimaryIdentifier: "op"}, true, "Route 25")
		if err != nil || strings.Join(got, ",") != "named-route" {
			mt.Fatalf("services = %v, %v; want exact named-route only", got, err)
		}
		if _, err := getSiriServices(&ctdf.Operator{PrimaryIdentifier: "op"}, false, "N25"); err != errSiriService {
			mt.Fatalf("inferred night departure must not use daytime 25: %v", err)
		}
	})
}

func TestSiriDatedJourneyReferenceUsesNormalizedTicketMachineCode(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("leading zeroes preserved", func(mt *mtest.T) {
		previous := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = previous })
		day := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
		departure := time.Date(0, 1, 1, 10, 0, 0, 0, time.UTC)
		mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+"."+mt.Coll.Name(), mtest.FirstBatch, bson.D{
			{Key: "primaryidentifier", Value: "ticket-machine-run"},
			{Key: "availability", Value: bson.M{"match": bson.A{bson.M{"type": "MatchAll"}}}},
			{Key: "departuretime", Value: departure},
			{Key: "calls", Value: siriTestCalls("origin", "destination", departure, departure, departure.Add(10*time.Minute))},
		}))
		identifier := SiriVM{CurrentTime: day, IdentifyingInformation: map[string]string{
			"DatedVehicleJourneyRef": "00042:1", "OriginAimedDepartureTime": "2026-11-10T10:00:00Z",
		}}
		journey, err := identifier.findReferencedJourneyByIdentifiers(mt.Coll, day, []string{"service"}, []siriIdentifierValue{
			{field: "realtimeidentifiers.TicketMachineJourneyCodeNormalized", value: ctdf.NormalizeTicketMachineJourneyCode("00042:1")},
		})
		if err != nil || journey == nil || journey.PrimaryIdentifier != "ticket-machine-run" {
			mt.Fatalf("journey = %v, %v", journey, err)
		}
		filter := mt.GetStartedEvent().Command.Lookup("filter").Document()
		clauses, err := filter.Lookup("$or").Array().Values()
		if err != nil || len(clauses) != 1 {
			mt.Fatalf("normalized lookup filter = %v, want one OR branch", filter)
		}
		branch := clauses[0].Document()
		if branch.Lookup("serviceref", "$in", "0").StringValue() != "service" || branch.Lookup("realtimeidentifiers.TicketMachineJourneyCodeNormalized", "$in", "0").StringValue() != "000421" {
			mt.Fatalf("normalized lookup filter = %v, want leading-zero-preserving 000421", filter)
		}
	})
}

func TestSiriJourneyUsesDatedReferenceWithoutUndatedReference(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("dated reference only", func(mt *mtest.T) {
		previous := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = previous })
		operatorRef := mt.Name() + "-operator"
		day := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
		departure := time.Date(0, 1, 1, 10, 0, 0, 0, time.UTC)
		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, mt.DB.Name()+".operators", mtest.FirstBatch, bson.D{{Key: "primaryidentifier", Value: operatorRef}}),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".services", mtest.FirstBatch, bson.D{
				{Key: "primaryidentifier", Value: "service"}, {Key: "servicename", Value: "12"}, {Key: "operatorref", Value: operatorRef},
			}),
			mtest.CreateCursorResponse(0, mt.DB.Name()+"."+mt.Coll.Name(), mtest.FirstBatch, bson.D{
				{Key: "primaryidentifier", Value: "dated-match"},
				{Key: "availability", Value: bson.M{"match": bson.A{bson.M{"type": "MatchAll"}}}},
				{Key: "departuretime", Value: departure},
				{Key: "calls", Value: siriTestCalls("origin", "destination", departure, departure, departure.Add(10*time.Minute))},
			}),
		)
		identifier := SiriVM{CurrentTime: day, IdentifyingInformation: map[string]string{
			"OperatorRef": operatorRef, "ServiceNameRef": "12", "DatedVehicleJourneyRef": "00042:1",
			"FramedVehicleJourneyDate": "2026-11-10",
		}}
		got, err := identifier.IdentifyJourney()
		if err != nil || got != "dated-match" {
			mt.Fatalf("dated-only lookup = %q, %v", got, err)
		}
		commands := mt.GetAllStartedEvents()
		if len(commands) != 3 {
			mt.Fatalf("sent %d queries, want operator, service and dated journey lookups", len(commands))
		}
		clauses, err := commands[2].Command.Lookup("filter", "$or").Array().Values()
		if err != nil || len(clauses) != 3 {
			mt.Fatalf("dated reference fields not queried: %v", commands[2].Command.Lookup("filter"))
		}
		gtfsTripIDs, err := commands[2].Command.Lookup("filter", "$or").Array().Values()
		if err != nil {
			mt.Fatal(err)
		}
		foundLegacyGTFSJoin := false
		for _, clause := range gtfsTripIDs {
			value := clause.Document().Lookup("otheridentifiers.GTFS-TripID", "$in")
			if value.Type != bson.TypeArray {
				continue
			}
			values, err := value.Array().Values()
			if err != nil {
				mt.Fatal(err)
			}
			for _, value := range values {
				if value.StringValue() == "00042:1" {
					foundLegacyGTFSJoin = true
				}
			}
		}
		if !foundLegacyGTFSJoin {
			mt.Fatal("dated reference was not retained as a legacy GTFS-TripID lookup")
		}
	})
}

func TestSiriIntermediateStopAndTimezoneDepartureMatching(t *testing.T) {
	day := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	scheduled := ctdf.ServiceTimeAt(10, 0, 0)
	journey := &ctdf.Journey{
		PrimaryIdentifier: "intermediate-run", DepartureTime: ctdf.ServiceTimeAt(8, 0, 0),
		DepartureTimezone: "Europe/London", Direction: "false",
		Calls: []ctdf.JourneyCall{
			{StopRef: "a", Start: true, Departure: ctdf.ServiceTimeAt(8, 0, 0)},
			{StopRef: "b", Arrival: scheduled.Add(20 * time.Minute), Departure: scheduled},
			{StopRef: "c", End: true, Arrival: scheduled.Add(30 * time.Minute)},
		},
	}
	candidates := siriJourneyCandidates{available: []*ctdf.Journey{journey}}
	aimed, err := parseSiriDateTime("2026-07-01T09:00:00.123Z")
	if err != nil {
		t.Fatal(err)
	}
	if got := exactSiriDepartureMatchAtStops(candidates, aimed, "outbound", "b", "c"); got != journey {
		t.Fatalf("intermediate stop match = %v, want %q", got, journey.PrimaryIdentifier)
	}
	if got := exactSiriDepartureMatchAtStops(candidates, aimed, "outbound", "a", "c"); got != nil {
		t.Fatalf("first-stop departure should not match intermediate aimed time: %q", got.PrimaryIdentifier)
	}
	if siriScheduleMatches(journey, ctdf.DateOf(day), day.Add(10*time.Hour), 0, scheduled) {
		t.Fatal("10:00Z in July should not match a 10:00 London timetable departure")
	}
	if !journeyCallsConnect(journey, 1, "c") {
		t.Fatal("intermediate origin should connect to later destination")
	}
}

func TestSiriDirectionRefMapsToGTFSBooleanDirection(t *testing.T) {
	for _, test := range []struct {
		siri, gtfs string
	}{{"1", "0"}, {"1", "false"}, {"2", "1"}, {"2", "true"}} {
		journey := &ctdf.Journey{PrimaryIdentifier: "mapped", Direction: test.gtfs}
		got := PreferredSiriDirection([]*ctdf.Journey{journey}, test.siri)
		if len(got) != 1 || got[0] != journey {
			t.Errorf("SIRI direction %q did not map to GTFS direction_id %q: %v", test.siri, test.gtfs, got)
		}
	}
}

func TestSiriBlockRefSkipsHashedBODSBlocks(t *testing.T) {
	for _, test := range []struct {
		dataset string
		want    bool
	}{{"gb-dft-bods-sirivm-all", true}, {"BODS-east-anglia", true}, {"custom-siri-feed", false}, {"", false}} {
		if got := isBODSDataset(test.dataset); got != test.want {
			t.Errorf("isBODSDataset(%q) = %t, want %t", test.dataset, got, test.want)
		}
	}
}

func TestSiriStopNarrowingRejectsEndpointsInReverseOrder(t *testing.T) {
	journey := &ctdf.Journey{PrimaryIdentifier: "reverse", Calls: []ctdf.JourneyCall{
		{StopRef: "destination", Start: true}, {StopRef: "origin", End: true},
	}}
	identifier := SiriVM{IdentifyingInformation: map[string]string{"OriginRef": "origin", "DestinationRef": "destination"}}
	if got, err := identifier.narrowJourneys([]*ctdf.Journey{journey}, true); got != nil || err != errSiriJourney {
		t.Fatalf("reverse endpoint path selected %v, %v; want no match", got, err)
	}
}

func TestSiriStopLookupsFetchOnlyIntersectingJourneys(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("both stops", func(mt *mtest.T) {
		namespace := mt.DB.Name() + "." + mt.Coll.Name()
		id := primitive.NewObjectID()
		idRow := func(id primitive.ObjectID) bson.D { return bson.D{{Key: "_id", Value: id}} }
		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, namespace, mtest.FirstBatch, idRow(id), idRow(primitive.NewObjectID())),
			mtest.CreateCursorResponse(0, namespace, mtest.FirstBatch, idRow(primitive.NewObjectID()), idRow(id)),
			mtest.CreateCursorResponse(0, namespace, mtest.FirstBatch, bson.D{
				{Key: "primaryidentifier", Value: "journey"},
				{Key: "destinationdisplay", Value: strings.Repeat("x", 300<<10)},
				{Key: "availability", Value: bson.M{"match": bson.A{bson.M{"type": "DayOfWeek", "value": "Monday"}}}},
				{Key: "calls", Value: siriTestCalls("a", "c", time.Time{}, time.Date(0, 1, 1, 9, 0, 0, 0, time.UTC), time.Date(0, 1, 1, 9, 10, 0, 0, time.UTC))},
			}),
		)

		query := bson.M{"serviceref": bson.M{"$in": []string{"service"}}, "originstoprefs": "a", "destinationstoprefs": "c"}
		monday := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
		const callers = 16
		type result struct {
			candidates siriJourneyCandidates
			err        error
		}
		start, results := make(chan struct{}), make(chan result, callers)
		for range callers {
			go func() {
				<-start
				candidates, err := getSiriStopJourneys(mt.Coll, monday, query, time.Time{}, "")
				results <- result{candidates, err}
			}()
		}
		close(start)
		for range callers {
			got := <-results
			if got.err != nil || len(got.candidates.available) != 1 || got.candidates.available[0].PrimaryIdentifier != "journey" {
				mt.Errorf("unexpected candidates: %+v, %v", got.candidates, got.err)
			}
		}
		commands := mt.GetAllStartedEvents()
		if len(commands) != 3 {
			mt.Fatalf("sent %d commands, want two ID scans and one fetch", len(commands))
		}
		for n, branch := range []struct{ field, stop, index string }{
			{"originstoprefs", "a", database.JourneyOriginStopServiceIDsIndex},
			{"destinationstoprefs", "c", database.JourneyDestinationStopServiceIDsIndex},
		} {
			command := commands[n].Command
			filter := command.Lookup("filter").Document()
			projection, err := command.Lookup("projection").Document().Elements()
			if filter.Lookup(branch.field).StringValue() != branch.stop || command.Lookup("hint").StringValue() != branch.index ||
				err != nil || len(projection) != 1 || projection[0].Key() != "_id" || projection[0].Value().Int32() != 1 {
				mt.Fatalf("unexpected stop ID lookup: %v", command)
			}
		}
		fetch := commands[2].Command
		filter := fetch.Lookup("filter").Document()
		values, err := filter.Lookup("_id", "$in").Array().Values()
		if err != nil || len(values) != 1 || values[0].ObjectID() != id || fetch.Lookup("hint").StringValue() != "_id_" ||
			filter.Lookup("originstoprefs").StringValue() != "a" || filter.Lookup("destinationstoprefs").StringValue() != "c" {
			mt.Fatalf("unexpected candidate fetch: %v", fetch)
		}
		nextDay, err := getSiriStopJourneys(mt.Coll, monday.AddDate(0, 0, 1), query, time.Time{}, "")
		if err != nil || len(nextDay.available) != 0 || len(mt.GetAllStartedEvents()) != 3 {
			mt.Fatalf("cached candidates must apply the new service date without a database read: %+v, %v", nextDay, err)
		}
	})
	mt.Run("index missing", func(mt *mtest.T) {
		mt.AddMockResponses(
			mtest.CreateCommandErrorResponse(mtest.CommandError{Code: 2, Message: "hint provided does not correspond to an existing index"}),
			mtest.CreateCursorResponse(0, mt.DB.Name()+"."+mt.Coll.Name(), mtest.FirstBatch),
		)
		query := bson.M{"serviceref": "service", "originstoprefs": "a", "destinationstoprefs": "c"}
		if _, err := getSiriStopJourneys(mt.Coll, time.Now(), query, time.Time{}, ""); err != nil {
			mt.Fatal(err)
		}
		fallback := mt.GetAllStartedEvents()[1].Command
		if _, err := fallback.LookupErr("hint"); err == nil {
			mt.Fatalf("fallback still requires a hint: %v", fallback)
		}
	})
	mt.Run("confirmed empty results only", func(mt *mtest.T) {
		query := bson.M{"serviceref": "service", "originstoprefs": "a", "destinationstoprefs": "b"}
		namespace := mt.DB.Name() + "." + mt.Coll.Name()
		mt.AddMockResponses(mtest.CreateCommandErrorResponse(mtest.CommandError{Code: 50}),
			mtest.CreateCursorResponse(0, namespace, mtest.FirstBatch))
		if _, err := getSiriStopJourneys(mt.Coll, time.Now(), query, time.Time{}, ""); err == nil {
			mt.Fatal("expected the database failure to propagate")
		}
		for range 2 {
			candidates, err := getSiriStopJourneys(mt.Coll, time.Now(), query, time.Time{}, "")
			if err != nil || candidates.count != 0 {
				mt.Fatalf("got %+v, %v, want an empty result", candidates, err)
			}
		}
		if got := len(mt.GetAllStartedEvents()); got != 2 {
			mt.Fatalf("sent %d queries, want one failure and one successful empty lookup", got)
		}
	})
}

func TestSiriReferenceMissesAreReusedAcrossUpdates(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("empty reference", func(mt *mtest.T) {
		day := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
		services := []string{mt.Name() + time.Now().String()}
		identifier := SiriVM{CurrentTime: day}
		namespace := mt.DB.Name() + "." + mt.Coll.Name()
		empty := mtest.CreateCursorResponse(0, namespace, mtest.FirstBatch)
		mt.AddMockResponses(mtest.CreateCommandErrorResponse(mtest.CommandError{Code: 50}), empty)
		if _, err := identifier.findReferencedJourney(mt.Coll, day, services, "reference"); err == nil || isSiriNoMatch(err) {
			mt.Fatalf("failed reference query returned %v, want database error", err)
		}
		if _, err := identifier.findReferencedJourney(mt.Coll, day, services, "reference"); err != errSiriJourney {
			mt.Fatalf("retry returned %v, want no match", err)
		}
		identifier.IdentifyingInformation = map[string]string{"DirectionRef": "inbound"}
		if _, err := identifier.findReferencedJourney(mt.Coll, day.AddDate(0, 0, 1), services, "reference"); err != errSiriJourney {
			mt.Fatalf("repeat reference returned %v, want cached miss", err)
		}
		if got := len(mt.GetAllStartedEvents()); got != 2 {
			mt.Fatalf("sent %d commands, want one query per uncached attempt", got)
		}
	})
}

func TestSiriReferenceMatchesAreNarrowedTogether(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("reference fields", func(mt *mtest.T) {
		day := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
		identifier := SiriVM{CurrentTime: day, IdentifyingInformation: map[string]string{
			"OriginAimedDepartureTime": "2026-11-10T10:00:00+00:00",
		}}
		candidate := func(id string, hour int) bson.D {
			departure := time.Date(0, 1, 1, hour, 0, 0, 0, time.UTC)
			return bson.D{
				{Key: "primaryidentifier", Value: id},
				{Key: "availability", Value: bson.M{"match": bson.A{bson.M{"type": "MatchAll"}}}},
				{Key: "departuretime", Value: departure},
				{Key: "calls", Value: siriTestCalls("origin", "dest", departure, departure, departure.Add(10*time.Minute))},
			}
		}
		namespace := mt.DB.Name() + "." + mt.Coll.Name()
		mt.AddMockResponses(mtest.CreateCursorResponse(0, namespace, mtest.FirstBatch, candidate("gtfs", 9), candidate("ticket-machine", 10)))
		journey, err := identifier.findReferencedJourney(mt.Coll, day, []string{mt.Name()}, "reference")
		if err != nil || journey == nil || journey.PrimaryIdentifier != "ticket-machine" {
			mt.Fatalf("got %v, %v, want the ticket-machine candidate at 10:00", journey, err)
		}
	})
}

func TestSiriExactDepartureAcceptsOvernightClockAndRejectsAmbiguity(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("overnight departure", func(mt *mtest.T) {
		day := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
		aimed := day.Add(90 * time.Minute)
		identifier := SiriVM{CurrentTime: day, IdentifyingInformation: map[string]string{
			"OriginAimedDepartureTime": "2026-11-11T01:30:00+00:00", "DirectionRef": "OUTBOUND",
		}}
		candidate := func(id string) bson.D {
			departure := time.Date(0, 1, 2, 1, 30, 0, 0, time.UTC)
			return bson.D{
				{Key: "primaryidentifier", Value: id},
				{Key: "direction", Value: "outbound"},
				{Key: "departuretime", Value: departure},
				{Key: "availability", Value: bson.M{"match": bson.A{bson.M{"type": "MatchAll"}}}},
				{Key: "calls", Value: siriTestCalls("stop", "dest", departure, departure, departure.Add(10*time.Minute))},
			}
		}
		namespace := mt.DB.Name() + "." + mt.Coll.Name()
		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, namespace, mtest.FirstBatch, candidate("trip")),
			mtest.CreateCursorResponse(0, namespace, mtest.FirstBatch, candidate("trip"), candidate("other")),
		)
		query := bson.M{"serviceref": "route", "originstoprefs": "stop"}
		candidates, err := getAvailableJourneys(mt.Coll, day, query, aimed)
		if err != nil {
			mt.Fatal(err)
		}
		if got := identifier.exactDepartureMatch(candidates, aimed); got == nil || got.PrimaryIdentifier != "trip" {
			mt.Fatalf("exact departure got %v, want overnight trip", got)
		}
		candidates, err = getAvailableJourneys(mt.Coll, day, query, aimed)
		if err != nil {
			mt.Fatal(err)
		}
		if got := identifier.exactDepartureMatch(candidates, aimed); got != nil {
			mt.Fatalf("ambiguous departure selected %q instead of allowing the broad fallback", got.PrimaryIdentifier)
		}
	})
}

func TestSiriAimedArrivalBreaksOnlyExactDepartureTies(t *testing.T) {
	// WMBL 94 has three active timetables for the 12:35 departure.
	departure := ctdf.ServiceTimeAt(12, 35, 0)
	trip := func(id string, minutes int) *ctdf.Journey {
		return &ctdf.Journey{
			PrimaryIdentifier: id, Direction: "0", DepartureTime: departure, DepartureTimezone: "Europe/London",
			Calls: []ctdf.JourneyCall{
				{StopRef: "a", Start: true, Departure: departure},
				{StopRef: "b", End: true, Arrival: departure.Add(time.Duration(minutes) * time.Minute)},
			},
		}
	}
	current, older, oldest := trip("VJ1008", 49), trip("VJ267", 52), trip("VJ307", 51)
	tied := trip("tie", 49)
	tied.DestinationDisplay = "other"
	missing := trip("missing", 50)
	missing.Calls[1].Arrival = ctdf.ServiceTime{}
	missingDeparture := trip("missing-departure", 49)
	missingDeparture.Calls[0].Arrival = departure
	missingDeparture.Calls[0].Departure = ctdf.ServiceTime{}
	info := map[string]string{
		"OriginRef": "a", "DestinationRef": "b", "DirectionRef": "outbound",
		"OriginAimedDepartureTime": "2026-12-30T12:35:00Z", "FramedVehicleJourneyDate": "2026-12-30",
	}
	s := SiriVM{SourceDataset: "gb-dft-bods-sirivm-all", IdentifyingInformation: info}
	all := []*ctdf.Journey{older, current, oldest}
	for _, tc := range []struct {
		name, arrival string
		trips         []*ctdf.Journey
		want          *ctdf.Journey
		wantErr       error
	}{
		{"unique", "2026-12-30T13:24:00Z", all, current, nil},
		{"different revision", "2026-12-30T13:26:00Z", all, oldest, nil},
		{"missing", "", all, nil, errSiriMany},
		{"invalid", "invalid", all, nil, errSiriMany},
		{"earlier date", "2026-12-29T13:24:00Z", all, nil, errSiriMany},
		{"wrong following day", "2026-12-31T13:24:00Z", all, nil, ErrSiriArrivalAmbiguous},
		{"no nearest match", "2026-12-30T13:25:00Z", all, nil, ErrSiriArrivalAmbiguous},
		{"equal arrivals", "2026-12-30T13:24:00Z", []*ctdf.Journey{current, tied}, nil, ErrSiriArrivalAmbiguous},
		{"identical calls on distinct trips", "2026-12-30T13:24:00Z", append(all, trip("copy", 49)), nil, ErrSiriArrivalAmbiguous},
		{"unknown rival arrival", "2026-12-30T13:24:00Z", []*ctdf.Journey{current, missing}, nil, ErrSiriArrivalAmbiguous},
		{"unknown rival departure", "2026-12-30T13:24:00Z", []*ctdf.Journey{current, missingDeparture}, nil, ErrSiriArrivalAmbiguous},
		{"unique departure unaffected", "2026-12-30T13:27:00Z", []*ctdf.Journey{current}, current, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info["DestinationAimedArrivalTime"] = tc.arrival
			got, err := s.narrowJourneys(tc.trips, true)
			if got != tc.want || err != tc.wantErr {
				t.Fatalf("got %v, %v, want %v, %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
	info["DestinationAimedArrivalTime"] = "2026-12-30T13:24:00Z"
	info["DirectionRef"] = "inbound"
	if got, err := s.narrowJourneys(all, true); got != nil || err != errSiriMany {
		t.Fatalf("arrival overrode a conflicting direction: %v, %v", got, err)
	}
	info["DirectionRef"] = "outbound"
	info["OriginAimedDepartureTime"] = "2026-12-30T12:34:00Z"
	if got, err := s.narrowJourneys(all, true); got != nil || err != ErrSiriArrivalAmbiguous {
		t.Fatalf("arrival broke a tie between approximate departures: %v, %v", got, err)
	}
}

func TestSiriAimedArrivalUsesConnectedCallsAndLocalTime(t *testing.T) {
	dep := ctdf.ServiceTimeAt(23, 45, 0)
	arr := dep.Add(30 * time.Minute)
	trip := func(id string, arrival ctdf.ServiceTime) *ctdf.Journey {
		return &ctdf.Journey{PrimaryIdentifier: id, DepartureTimezone: "Europe/London", Calls: []ctdf.JourneyCall{
			{StopRef: "a", Start: true, Departure: dep},
			{StopRef: "b", Arrival: arrival},
			{StopRef: "c", End: true, Arrival: arr.Add(5 * time.Minute)},
			{StopRef: "a", Start: true, Departure: dep.Add(time.Hour)},
			{StopRef: "b", End: true, Arrival: arr.Add(2 * time.Hour)},
		}}
	}
	want, other := trip("wanted", arr), trip("other", arr.Add(time.Minute))
	other.Calls[4].Arrival = arr
	s := SiriVM{IdentifyingInformation: map[string]string{
		"OriginRef": "a", "DestinationRef": "b", "OriginAimedDepartureTime": "2026-07-01T22:45:00Z",
		"DestinationAimedArrivalTime": "2026-07-01T23:15:00Z", "FramedVehicleJourneyDate": "2026-07-01",
	}}
	if got, err := s.narrowJourneys([]*ctdf.Journey{other, want}, true); got != want || err != nil {
		t.Fatalf("overnight intermediate arrival match = %v, %v", got, err)
	}
}

func TestSiriArrivalRespectsFramedServiceDay(t *testing.T) {
	trip := func(id string, hour, minutes int) *ctdf.Journey {
		dep := ctdf.ServiceTimeAt(hour, 10, 0)
		return &ctdf.Journey{PrimaryIdentifier: id, DepartureTimezone: "Europe/London", DepartureTime: dep,
			Calls: []ctdf.JourneyCall{
				{StopRef: "a", Start: true, Departure: dep},
				{StopRef: "b", End: true, Arrival: dep.Add(time.Duration(minutes) * time.Minute)},
			}}
	}
	early, late := trip("00:10", 0, 40), trip("24:10", 24, 45)
	s := SiriVM{IdentifyingInformation: map[string]string{
		"OriginRef": "a", "DestinationRef": "b", "FramedVehicleJourneyDate": "2026-12-30",
		"OriginAimedDepartureTime": "2026-12-31T00:10:00Z", "DestinationAimedArrivalTime": "2026-12-31T00:50:00Z",
	}}
	trips := []*ctdf.Journey{early, late}
	if got, err := s.narrowJourneys(trips, true); got != nil || err != ErrSiriArrivalAmbiguous {
		t.Fatalf("selected previous day's 00:10 trip: %v, %v", got, err)
	}
	s.IdentifyingInformation["DestinationAimedArrivalTime"] = "2026-12-31T00:55:00Z"
	if got, err := s.narrowJourneys(trips, true); got != late || err != nil {
		t.Fatalf("24:10 trip = %v, %v", got, err)
	}
}

func TestSiriAmbiguousJourneysDoNotTreatMissingTimeAsMidnight(t *testing.T) {
	day := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	journey := func(id string, hour int) *ctdf.Journey {
		departure := ctdf.ServiceTimeAt(hour, 0, 0)
		arrival := departure.Add(20 * time.Minute)
		return &ctdf.Journey{
			PrimaryIdentifier: id,
			ServiceRef:        "service",
			Direction:         "outbound",
			DepartureTime:     departure,
			Calls: []ctdf.JourneyCall{
				{StopRef: "origin", Departure: departure, Start: true},
				{StopRef: "destination", Arrival: arrival, End: true},
			},
		}
	}
	candidates := []*ctdf.Journey{journey("midnight", 0), journey("morning", 9)}

	for _, aimed := range []string{"", "not-a-time"} {
		identifier := SiriVM{CurrentTime: day, IdentifyingInformation: map[string]string{
			"DirectionRef": "outbound", "OriginRef": "origin", "DestinationRef": "destination",
			"OriginAimedDepartureTime": aimed,
		}}
		if got, err := identifier.narrowJourneys(candidates, true); got != nil || err != errSiriMany {
			t.Fatalf("aimed departure %q selected %v, %v; want unresolved ambiguity", aimed, got, err)
		}
	}

	identifier := SiriVM{CurrentTime: day, IdentifyingInformation: map[string]string{
		"DirectionRef": "outbound", "OriginAimedDepartureTime": "",
	}}
	if got, err := identifier.narrowJourneys(candidates[:1], true); err != nil || got.PrimaryIdentifier != "midnight" {
		t.Fatalf("unique candidate without aimed departure = %v, %v; want midnight", got, err)
	}
}

func TestSiriSingletonStopCandidateStillRequiresMatchingDeparture(t *testing.T) {
	departure := ctdf.ServiceTimeAt(10, 0, 0)
	journey := &ctdf.Journey{
		PrimaryIdentifier: "single-run",
		DepartureTimezone: "UTC",
		Calls: []ctdf.JourneyCall{
			{StopRef: "origin", Departure: departure, Start: true},
			{StopRef: "destination", Arrival: departure.Add(10 * time.Minute), End: true},
		},
	}
	for _, test := range []struct {
		name    string
		aimed   string
		wantErr error
	}{
		{name: "nearby time", aimed: "2026-11-30T10:04:00Z"},
		{name: "missing time", wantErr: errSiriMany},
		{name: "off-time", aimed: "2026-11-30T11:00:00Z", wantErr: errSiriNoTime},
		{name: "invalid time", aimed: "invalid", wantErr: errSiriMany},
	} {
		t.Run(test.name, func(t *testing.T) {
			identifier := SiriVM{IdentifyingInformation: map[string]string{
				"OriginRef": "origin", "DestinationRef": "destination",
				"OriginAimedDepartureTime": test.aimed,
			}}
			got, err := identifier.narrowJourneys([]*ctdf.Journey{journey}, true)
			if test.wantErr != nil {
				if got != nil || err != test.wantErr {
					t.Fatalf("narrow candidate = %v, %v; want error %v", got, err, test.wantErr)
				}
				return
			}
			if err != nil || got == nil || got.PrimaryIdentifier != journey.PrimaryIdentifier {
				t.Fatalf("narrow candidate = %v, %v; want %q", got, err, journey.PrimaryIdentifier)
			}
		})
	}
}

func TestSiriCandidateProjectionRetainsMatchingFields(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("candidate narrowing", func(mt *mtest.T) {
		day := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
		candidate := func(id string, hour int) bson.D {
			departure := time.Date(0, 1, 1, hour, 0, 0, 0, time.UTC)
			return bson.D{
				{Key: "primaryidentifier", Value: id},
				{Key: "serviceref", Value: "service"},
				{Key: "direction", Value: "outbound"},
				{Key: "departuretime", Value: departure},
				{Key: "availability", Value: bson.M{"match": bson.A{bson.M{"type": "MatchAll"}}}},
				{Key: "calls", Value: siriTestCalls("origin", "dest", departure, departure, departure.Add(10*time.Minute))},
			}
		}
		mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+"."+mt.Coll.Name(), mtest.FirstBatch, candidate("wanted", 10), candidate("other", 11)))
		loaded, err := getAvailableJourneys(mt.Coll, day, bson.M{"serviceref": "service"}, time.Time{})
		if err != nil {
			mt.Fatal(err)
		}
		candidates := loaded.available
		projection := mt.GetStartedEvent().Command.Lookup("projection").Document()
		for _, field := range []string{
			"primaryidentifier", "serviceref", "direction", "departuretime", "availability",
			"calls.stopref", "calls.start", "calls.end", "calls.arrival", "calls.departure",
		} {
			if projection.Lookup(field).Int32() != 1 {
				mt.Fatalf("candidate projection omits required field %s", field)
			}
		}
		if _, err := projection.LookupErr("track"); err == nil {
			mt.Fatal("candidate projection includes whole-journey geometry")
		}
		identifier := SiriVM{
			CurrentTime: day,
			IdentifyingInformation: map[string]string{
				"DirectionRef": "outbound", "OriginRef": "origin", "DestinationRef": "dest",
				"OriginAimedDepartureTime": "2026-11-10T10:00:00+00:00",
			},
		}
		selected, err := identifier.narrowJourneys(candidates, true)
		if err != nil || selected.PrimaryIdentifier != "wanted" {
			mt.Fatalf("lightweight candidates changed matching: %+v (%v)", selected, err)
		}
		if len(candidates) != 2 || candidates[0].Availability == nil || candidates[0].Calls[0].StopRef != "origin" {
			mt.Fatal("candidate availability or ordered path was lost")
		}
		if candidates[0].GenerateFunctionalHash(true) == candidates[1].GenerateFunctionalHash(true) {
			mt.Fatal("candidate projection lost functional hash inputs")
		}
	})
}

func TestSiriStopLookupKeepsExistingExactMatch(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	for _, scenario := range []struct {
		name      string
		ambiguous bool
	}{
		{name: "unique"},
		{name: "ambiguous", ambiguous: true},
	} {
		mt.Run(scenario.name, func(mt *mtest.T) {
			ns := mt.DB.Name() + "." + mt.Coll.Name()
			id := primitive.NewObjectID()
			ids := mtest.CreateCursorResponse(0, ns, mtest.FirstBatch, bson.D{{Key: "_id", Value: id}})
			day := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
			aimed := day.Add(90 * time.Minute)
			row := func(id string) bson.D {
				departure := time.Date(0, 1, 2, 1, 30, 0, 0, time.UTC)
				return bson.D{
					{Key: "primaryidentifier", Value: id},
					{Key: "direction", Value: "outbound"},
					{Key: "departuretime", Value: departure},
					{Key: "availability", Value: bson.M{"match": bson.A{bson.M{"type": "MatchAll"}}}},
					{Key: "calls", Value: siriTestCalls("a", "b", departure, departure, departure.Add(10*time.Minute))},
				}
			}
			rows := []bson.D{row("trip")}
			if scenario.ambiguous {
				rows = append(rows, row("other"))
			}
			candidates := mtest.CreateCursorResponse(0, ns, mtest.FirstBatch, rows...)
			mt.AddMockResponses(ids, ids, candidates, candidates)
			query := bson.M{"serviceref": "route", "originstoprefs": "a", "destinationstoprefs": "b"}
			got, err := getSiriStopJourneys(mt.Coll, day, query, aimed, "OUTBOUND")
			if err != nil {
				mt.Fatal(err)
			}
			commands := mt.GetAllStartedEvents()
			if len(commands) != 3 {
				mt.Fatalf("got %d commands, want two ID lookups and one candidate fetch", len(commands))
			}
			baseline, err := getAvailableJourneys(mt.Coll, day, query, aimed)
			if err != nil {
				mt.Fatal(err)
			}
			match := func(c siriJourneyCandidates) string {
				if j := exactSiriDepartureMatch(c, aimed, "OUTBOUND"); j != nil {
					return j.PrimaryIdentifier
				}
				return ""
			}
			if match(got) != match(baseline) || len(got.available) != len(baseline.available) {
				mt.Fatalf("stop match differs from baseline: %v vs %v", got, baseline)
			}
		})
	}
}

func TestSiriStopLookupRejectsActiveInvalidPathBeforeExactMatch(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("invalid off-time path", func(mt *mtest.T) {
		namespace := mt.DB.Name() + "." + mt.Coll.Name()
		id := primitive.NewObjectID()
		ids := mtest.CreateCursorResponse(0, namespace, mtest.FirstBatch, bson.D{{Key: "_id", Value: id}})
		aimed := time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)
		availability := bson.M{"match": bson.A{bson.M{"type": "MatchAll"}}}
		candidates := mtest.CreateCursorResponse(0, namespace, mtest.FirstBatch, bson.D{
			{Key: "primaryidentifier", Value: "wanted"},
			{Key: "departuretime", Value: aimed},
			{Key: "availability", Value: availability},
			{Key: "calls", Value: siriTestCalls("a", "b", aimed, aimed, aimed.Add(10*time.Minute))},
		}, bson.D{
			{Key: "primaryidentifier", Value: "invalid"},
			{Key: "departuretime", Value: aimed.Add(time.Hour)},
			{Key: "availability", Value: bson.M{"match": bson.A{bson.M{"type": "DayOfWeek", "value": "Sunday"}}}},
		})
		mt.AddMockResponses(ids, ids, candidates, ids, ids, candidates, ids, ids, candidates)
		query := bson.M{"serviceref": "service", "originstoprefs": "a", "destinationstoprefs": "b"}
		_, err := getSiriStopJourneys(mt.Coll, aimed, query, aimed, "")
		if err == nil || !strings.Contains(err.Error(), "invalid") {
			mt.Fatalf("active invalid candidate error = %v, want path error", err)
		}
		// The incomplete result must not be retained in the candidate cache.
		_, err = getSiriStopJourneys(mt.Coll, aimed, query, time.Time{}, "")
		if err == nil || !strings.Contains(err.Error(), "invalid") || len(mt.GetAllStartedEvents()) != 6 {
			mt.Fatalf("invalid path returned %v after %d commands", err, len(mt.GetAllStartedEvents()))
		}
		got, err := getSiriStopJourneys(mt.Coll, aimed.AddDate(0, 0, 1), query, time.Time{}, "")
		if err != nil || len(got.available) != 1 || len(got.available[0].Calls) != 2 {
			mt.Fatalf("inactive path should not affect available candidates: %+v, %v", got, err)
		}
	})
}

func TestSiriStopLookupFastPathIgnoresDecodableOffTimeInvalidPath(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("unique exact path", func(mt *mtest.T) {
		namespace := mt.DB.Name() + "." + mt.Coll.Name()
		ids := mtest.CreateCursorResponse(0, namespace, mtest.FirstBatch, bson.D{{Key: "_id", Value: primitive.NewObjectID()}})
		aimed := time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)
		availability := bson.M{"match": bson.A{bson.M{"type": "MatchAll"}}}
		wanted := bson.D{
			{Key: "primaryidentifier", Value: "wanted"},
			{Key: "departuretime", Value: aimed},
			{Key: "availability", Value: availability},
			{Key: "calls", Value: siriTestCalls("a", "b", aimed, aimed, aimed.Add(10*time.Minute))},
		}
		invalidButIrrelevant := bson.D{
			{Key: "primaryidentifier", Value: "invalid-off-time"},
			{Key: "departuretime", Value: aimed.Add(time.Hour)},
			{Key: "availability", Value: availability},
			// This decodes, but violates the path Start invariant and cannot
			// compete for the requested stops or departure minute.
			{Key: "calls", Value: bson.A{
				bson.M{"stopref": "x", "departure": aimed.Add(time.Hour)},
				bson.M{"stopref": "y", "end": true, "arrival": aimed.Add(time.Hour + 10*time.Minute)},
			}},
		}
		mt.AddMockResponses(ids, ids, mtest.CreateCursorResponse(0, namespace, mtest.FirstBatch, wanted, invalidButIrrelevant))
		query := bson.M{"serviceref": "service", "originstoprefs": "a", "destinationstoprefs": "b"}
		got, err := getSiriStopJourneys(mt.Coll, aimed, query, aimed, "")
		if err != nil || got.exactMatch == nil || got.exactMatch.PrimaryIdentifier != "wanted" {
			mt.Fatalf("exact match = %+v, %v; want wanted despite irrelevant malformed path", got, err)
		}
		if len(got.available) != 2 || len(got.available[0].Calls) != 2 || len(got.available[1].Calls) != 0 {
			mt.Fatalf("exact-match fast path materialized unrelated journey paths: %+v", got.available)
		}
	})
}

func TestSiriStopLookupMapsNumericDirectionAndPrefersActiveTextDirection(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	for _, scenario := range []struct {
		name      string
		direction string
		preferred string
		active    bool
		want      string
	}{
		{name: "GTFS boolean direction", direction: "1", want: "exact"},
		{name: "GTFS numeric direction", direction: "1", preferred: "1", active: true, want: "exact"},
		{name: "inactive preferred text direction", direction: "outbound", preferred: "outbound", want: "exact"},
		{name: "active off-time text direction", direction: "outbound", preferred: "outbound", active: true, want: "preferred"},
	} {
		mt.Run(scenario.name, func(mt *mtest.T) {
			ns := mt.DB.Name() + "." + mt.Coll.Name()
			ids := mtest.CreateCursorResponse(0, ns, mtest.FirstBatch, bson.D{{Key: "_id", Value: primitive.NewObjectID()}})
			day := time.Date(2026, 11, 13, 0, 0, 0, 0, time.UTC)
			aimed := day.Add(9*time.Hour + 30*time.Minute)
			row := func(id, direction string, departure time.Time, available bool) bson.D {
				fields := bson.D{{Key: "primaryidentifier", Value: id}, {Key: "direction", Value: direction}, {Key: "departuretime", Value: departure}}
				if available {
					fields = append(fields, bson.E{Key: "availability", Value: bson.M{"match": bson.A{bson.M{"type": "MatchAll"}}}})
				}
				fields = append(fields, bson.E{Key: "calls", Value: siriTestCalls("a", "b", departure, departure, departure.Add(10*time.Minute))})
				return fields
			}
			rows := []bson.D{row("exact", "false", aimed, true)}
			if scenario.preferred != "" {
				rows = append(rows, row("preferred", scenario.preferred, aimed.Add(time.Minute), scenario.active))
			}
			response := mtest.CreateCursorResponse(0, ns, mtest.FirstBatch, rows...)
			mt.AddMockResponses(ids, ids, response, response)
			query := bson.M{"serviceref": "service", "originstoprefs": "a", "destinationstoprefs": "b"}
			got, err := getSiriStopJourneys(mt.Coll, day, query, aimed, scenario.direction)
			if err != nil {
				mt.Fatal(err)
			}
			commands := mt.GetAllStartedEvents()
			if len(commands) != 3 {
				mt.Fatalf("got %d queries, want two ID lookups and one candidate fetch", len(commands))
			}
			baseline, err := getAvailableJourneys(mt.Coll, day, query, aimed)
			if err != nil {
				mt.Fatal(err)
			}
			matcher := SiriVM{CurrentTime: day, IdentifyingInformation: map[string]string{
				"DirectionRef": scenario.direction, "OriginAimedDepartureTime": aimed.Format(ctdf.XSDDateTimeFormat),
			}}
			for _, candidates := range []siriJourneyCandidates{got, baseline} {
				match, err := matcher.selectJourney(telemetry.SiriStops, 0, candidates, nil, aimed)
				if err != nil || match.PrimaryIdentifier != scenario.want {
					mt.Fatalf("match = %v, error = %v, want %q", match, err, scenario.want)
				}
			}
		})
	}
}

func TestSiriPackedCandidatesKeepDatedCallPaths(t *testing.T) {
	clock := time.Date(0, 1, 1, 8, 0, 0, 0, time.UTC)
	typ, raw, err := bson.MarshalValue(siriTestCalls("a", "b", clock, clock, clock.Add(time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	row := &siriStopCandidate{PrimaryIdentifier: "run", Calls: bson.RawValue{Type: typ, Value: raw}, Availability: &ctdf.Availability{Match: []ctdf.AvailabilityRule{{Type: ctdf.AvailabilityMatchAll}}}}
	rows := siriCandidateRows{count: 1, bytes: siriStopCandidateCacheMaxBytes + 1, rows: []*siriStopCandidate{row}}
	packed, ok := rows.pack()
	if !ok || packed.rows != nil || packed.bytes >= rows.bytes {
		t.Fatal("oversized paths retained")
	}
	for range 2 {
		c, err := packed.forStopEvent("key", time.Now(), time.Time{}, "", "a", "b")
		if err != nil || len(c.available) != 1 || len(c.available[0].Calls) != 2 || c.available[0].Calls[1].StopRef != "b" {
			t.Fatal(c, err)
		}
	}
}

func BenchmarkSiriStopDeparture(b *testing.B) {
	clock := ctdf.ServiceTimeAt(8, 0, 0)
	calls := make([]ctdf.JourneyCall, 60)
	for i := range calls {
		calls[i] = ctdf.JourneyCall{StopRef: "intermediate", Arrival: clock, Departure: clock, Start: i == 0, End: i == len(calls)-1}
	}
	calls[0].StopRef = "a"
	calls[len(calls)-1].StopRef = "b"
	typ, raw, err := bson.MarshalValue(calls)
	if err != nil {
		b.Fatal(err)
	}
	for _, name := range []string{"first", "repeat"} {
		b.Run(name, func(b *testing.B) {
			var row *siriStopCandidate
			b.ReportAllocs()
			for b.Loop() {
				if name == "first" || row == nil {
					row = &siriStopCandidate{timesBudget: siriStopCandidateCacheMaxBytes, Calls: bson.RawValue{Type: typ, Value: raw}}
				}
				if ok, err := row.matchesExactDeparture(time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC), ctdf.ServiceDate{}, "a", "b"); err != nil || !ok {
					b.Fatal(ok, err)
				}
			}
		})
	}
}

func TestSiriProjectionConcurrentPathDecode(t *testing.T) {
	clock := time.Date(0, 1, 1, 8, 0, 0, 0, time.UTC)
	typ, raw, err := bson.MarshalValue(siriTestCalls("a", "b", clock, clock, clock.Add(time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	row := &siriStopCandidate{PrimaryIdentifier: "test", Calls: bson.RawValue{Type: typ, Value: raw}}
	check := func() {
		for _, tc := range []struct {
			from, to string
			want     bool
		}{{"a", "b", true}, {"b", "a", false}, {"a", "c", false}} {
			if ok, err := row.matchesExactDeparture(clock, ctdf.DateOf(clock), tc.from, tc.to); err != nil || ok != tc.want {
				t.Errorf("%s to %s: %v %v", tc.from, tc.to, ok, err)
			}
		}
	}
	row.timesBudget = 1
	check()
	if row.times != nil {
		t.Fatal("retained a projection beyond its budget")
	}
	row.timesBudget = siriStopCandidateCacheMaxBytes
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(check)
	}
	wg.Wait()
	if len(row.times) != 2 {
		t.Fatal("missing time projection")
	}
	for range 16 {
		wg.Go(check)
	}
	if err := row.decodePath(); err != nil {
		t.Error(err)
	}
	wg.Wait()
	if row.times != nil || !row.pathLoaded {
		t.Error("full path must replace time projection")
	}
	check()
}

func TestSiriTimeProjectionRejectsInvalidCall(t *testing.T) {
	for _, bad := range []any{nil, 42, "wrong", bson.A{}} {
		typ, raw, err := bson.MarshalValue(bson.A{bad})
		if err != nil {
			t.Fatal(err)
		}
		row := &siriStopCandidate{Calls: bson.RawValue{Type: typ, Value: raw}}
		if _, err := row.matchesExactDeparture(time.Now(), ctdf.ServiceDate{}, "a", "b"); err == nil {
			t.Errorf("accepted invalid call %#v", bad)
		}
	}
}

func TestBusySiriStopIntersectionIsDated(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("busy", func(mt *mtest.T) {
		namespace := mt.DB.Name() + "." + mt.Coll.Name()
		var ids []bson.D
		for range 129 {
			ids = append(ids, bson.D{{Key: "_id", Value: primitive.NewObjectID()}})
		}
		for range 2 {
			mt.AddMockResponses(mtest.CreateCursorResponse(0, namespace, mtest.FirstBatch, ids...), mtest.CreateCursorResponse(0, namespace, mtest.FirstBatch, ids...), mtest.CreateCursorResponse(0, namespace, mtest.FirstBatch))
		}
		query := bson.M{"serviceref": primitive.NewObjectID().Hex(), "originstoprefs": "a", "destinationstoprefs": "b"}
		day := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
		for _, delta := range []int{0, 0, 1} {
			if _, err := getSiriStopJourneys(mt.Coll, day.AddDate(0, 0, delta), query, time.Time{}, ""); err != nil {
				mt.Fatal(err)
			}
		}
		events := mt.GetAllStartedEvents()
		if len(events) != 6 {
			mt.Fatalf("expected one set of reads per day, got %d", len(events))
		}
		for i := range 2 {
			filter := events[3*i+2].Command.Lookup("filter").Document()
			if !strings.Contains(filter.Lookup("$or").String(), day.AddDate(0, 0, i).Format(ctdf.YearMonthDayFormat)) || filter.Lookup("_id", "$in").Type != bson.TypeArray {
				mt.Fatal(filter)
			}
		}
	})
}

func TestSiriMatchesGTFSOnBothSidesOfLondonClockChange(t *testing.T) {
	day := time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC)
	candidates := siriJourneyCandidates{day: ctdf.DateOf(day)}
	for hour, id := range []string{"first", "second"} {
		candidates.available = append(candidates.available, &ctdf.Journey{
			PrimaryIdentifier: id, DepartureTimezone: "Europe/London",
			DataSource:    &ctdf.DataSourceReference{OriginalFormat: "gtfs-schedule"},
			DepartureTime: ctdf.ServiceTimeAt(hour, 30, 0),
		})
	}
	for i, want := range candidates.available {
		// Both instants read 01:30 on the station clock.
		aimed := day.Add(time.Duration(i)*time.Hour + 30*time.Minute)
		if got := exactSiriDepartureMatch(candidates, aimed, ""); got != want {
			t.Fatalf("aimed %v matched %v, want %s", aimed, got, want.PrimaryIdentifier)
		}
	}
}
