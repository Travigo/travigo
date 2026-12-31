package localdepartureboard

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/liip/sheriff"
	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataaggregator/query"
	"github.com/travigo/travigo/pkg/dataaggregator/source/cachedresults"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/departuregraph"
	"github.com/travigo/travigo/pkg/realtime/realtimestore"
	"github.com/travigo/travigo/pkg/redis_client"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func boardTestCalls(legs ...*ctdf.JourneyPathItem) []ctdf.JourneyCall {
	return ctdf.JourneyCallsFromLegs(legs...)
}

func TestLegacyVSTPCancellationFallsBackOnlyWithoutDaySpecificAlert(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("legacy and alert-backed cancellations", func(mt *mtest.T) {
		previous := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = previous })
		mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+".service_alerts", mtest.FirstBatch,
			bson.D{{Key: "primaryidentifier", Value: "gb-networkrail-vstpcancel-2026-11-03:2026-11-05:new"}},
		))
		realtime := map[string]*ctdf.RealtimeJourney{
			"old":     {PrimaryIdentifier: "gb-nationalrail-vstp-cancellation-2026-11-03:2026-11-05:old", Cancelled: true},
			"new":     {PrimaryIdentifier: "gb-nationalrail-vstp-cancellation-2026-11-03:2026-11-05:new", Cancelled: true},
			"outside": {PrimaryIdentifier: "gb-nationalrail-vstp-cancellation-2026-11-01:2026-11-02:outside", Cancelled: true},
			"other":   {PrimaryIdentifier: "unrelated", Cancelled: true},
		}
		cancelled := map[string]struct{}{}
		if err := addLegacyVSTPCancellations(context.Background(), realtime, time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC), cancelled); err != nil {
			mt.Fatal(err)
		}
		if _, ok := cancelled["old"]; !ok || len(cancelled) != 1 {
			mt.Fatalf("unexpected cancellations: %#v", cancelled)
		}
	})
}

func TestBoardPreservesUnexpiredOldVSTPCancellation(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	previousRedis := redis_client.Client
	redis_client.Client = client
	t.Cleanup(func() { redis_client.Client = previousRedis; client.Close() })
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("old cancellation without day alert", func(mt *mtest.T) {
		previousDB := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = previousDB })
		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, mt.DB.Name()+".service_alerts", mtest.FirstBatch),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".service_alerts", mtest.FirstBatch),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".stops", mtest.FirstBatch),
		)
		now := time.Now().UTC()
		serviceDate := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
		start := serviceDate.AddDate(0, 0, -1)
		end := serviceDate.AddDate(0, 0, 1)
		journey := &ctdf.Journey{PrimaryIdentifier: "train", Availability: &ctdf.Availability{Match: []ctdf.AvailabilityRule{{Type: ctdf.AvailabilityMatchAll}}}, Calls: boardTestCalls(&ctdf.JourneyPathItem{OriginStopRef: "stop", DestinationStopRef: "terminal", OriginDepartureTime: ctdf.ServiceTimeAt(9, 0, 0)})}
		update := &ctdf.RealtimeJourney{PrimaryIdentifier: fmt.Sprintf("gb-nationalrail-vstp-cancellation-%s:%s:train", start.Format(ctdf.YearMonthDayFormat), end.Format(ctdf.YearMonthDayFormat)), Journey: journey, JourneyRunDate: ctdf.DateOf(start), Cancelled: true, ModificationDateTime: now.Add(-5 * time.Hour), TimeoutDurationMinutes: 24 * 60}
		if err := realtimestore.SaveRealtimeJourney(context.Background(), update); err != nil {
			mt.Fatal(err)
		}
		lookup := (Source{}).realtimeLookup(context.Background(), []*ctdf.Journey{journey}, serviceDate, []string{"stop"})
		entries := ctdf.GenerateBoardFromJourneysForServiceDate([]*ctdf.Journey{journey}, []string{"stop"}, serviceDate, serviceDate, false, lookup, ctdf.BoardTypeDeparture)
		if len(entries) != 1 || entries[0].Type != ctdf.DepartureBoardRecordTypeCancelled {
			mt.Fatalf("expected cancelled entry, got %#v", entries)
		}
	})
}

func TestDepartureBoardCachePreservesBlockEstimationMetadata(t *testing.T) {
	journeys := []*ctdf.Journey{{
		PrimaryIdentifier:       "journey",
		OtherIdentifiers:        map[string]string{"BlockNumber": "block-1"},
		DataSource:              &ctdf.DataSourceReference{DatasetID: "dataset-1", OriginalFormat: "gtfs-schedule"},
		DepartureTimezone:       "Europe/London",
		DepartureTime:           ctdf.NewServiceTime(0),
		DetailedRailInformation: &ctdf.JourneyDetailedRail{ReplacementBus: true},
		Calls: boardTestCalls(&ctdf.JourneyPathItem{
			OriginDepartureTime:    ctdf.NewServiceTime(0),
			DestinationArrivalTime: ctdf.ServiceTimeAt(25, 30, 0),
			DestinationActivity:    []ctdf.JourneyPathItemActivity{ctdf.JourneyPathItemActivityPickup},
		}),
	}}

	reduced, err := sheriff.Marshal(&sheriff.Options{Groups: []string{"departureboard-cache"}}, journeys)
	if err != nil {
		t.Fatalf("reduce cache value: %s", err)
	}
	encoded, err := json.Marshal(reduced)
	if err != nil {
		t.Fatalf("encode cache value: %s", err)
	}
	var decoded []*ctdf.Journey
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("decode cache value: %s", err)
	}

	if len(decoded) != 1 || decoded[0].OtherIdentifiers["BlockNumber"] != "block-1" {
		t.Fatalf("block metadata was not preserved: %#v", decoded)
	}
	if decoded[0].DataSource == nil || decoded[0].DataSource.DatasetID != "dataset-1" {
		t.Fatalf("dataset metadata was not preserved: %#v", decoded[0].DataSource)
	}
	if decoded[0].ClockConvention() != ctdf.GTFSClock || decoded[0].DepartureTimezone != "Europe/London" ||
		decoded[0].DepartureTime != ctdf.NewServiceTime(0) || decoded[0].Calls[0].Departure.IsZero() ||
		!decoded[0].Calls[0].Arrival.IsZero() || decoded[0].Calls[1].Arrival != ctdf.ServiceTimeAt(25, 30, 0) {
		t.Fatalf("lost timetable in cached value %s", encoded)
	}
	if decoded[0].DetailedRailInformation == nil || !decoded[0].DetailedRailInformation.ReplacementBus || len(decoded[0].Calls) != 2 || !reflect.DeepEqual(decoded[0].Calls[1].Activity, journeys[0].Calls[1].Activity) {
		t.Fatalf("board eligibility metadata was not preserved: %#v", decoded[0])
	}
}

func TestBoardRejectsJourneysWithoutCalls(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	previousRedis := redis_client.Client
	redis_client.Client = client
	t.Cleanup(func() { redis_client.Client = previousRedis; client.Close() })
	cache := &cachedresults.Cache{}
	cache.Setup()

	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("static and dynamic reads", func(mt *mtest.T) {
		previousDB := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = previousDB })
		collection := mt.DB.Name() + ".journeys"
		badJourney := bson.D{{Key: "primaryidentifier", Value: "legacy-journey"}}
		for _, load := range []func() ([]*ctdf.Journey, error){
			func() ([]*ctdf.Journey, error) {
				return (Source{CachedResults: cache}).getDateJourneys(context.Background(), "test-board", bson.M{}, time.Now())
			},
			func() ([]*ctdf.Journey, error) { return loadDynamicJourneys(context.Background(), bson.M{}) },
		} {
			mt.AddMockResponses(mtest.CreateCursorResponse(0, collection, mtest.FirstBatch, badJourney))
			got, err := load()
			if got != nil || err == nil || !strings.Contains(err.Error(), `journey "legacy-journey" has no calls array`) {
				mt.Fatalf("expected a schema error for the journey, got %v, %v", got, err)
			}
		}
		if len(server.Keys()) != 0 {
			mt.Fatalf("invalid board results were cached: %v", server.Keys())
		}
	})
}

type localGraphLoader struct {
	journey *ctdf.Journey
	loads   int
}

type overnightGraphLoader struct{ journeys []*ctdf.Journey }

func (l overnightGraphLoader) LoadStopJourneys(_ context.Context, _ []string, _ time.Time) ([]*ctdf.Journey, error) {
	return l.journeys, nil
}

func (l overnightGraphLoader) ScanJourneys(_ context.Context, _ []time.Time, _ string, visit func(*ctdf.Journey, string) error) error {
	for _, journey := range l.journeys {
		if err := visit(journey, journey.PrimaryIdentifier); err != nil {
			return err
		}
	}
	return nil
}

func TestPreviousServiceDayGraphWindowKeepsOvernightCalls(t *testing.T) {
	serviceDate := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	clock := ctdf.ServiceTimeAt(0, 0, 0)
	makeJourney := func(id string, at ctdf.ServiceTime) *ctdf.Journey {
		return &ctdf.Journey{PrimaryIdentifier: id, DepartureTime: at, Availability: &ctdf.Availability{Match: []ctdf.AvailabilityRule{{Type: ctdf.AvailabilityMatchAll}}}, Calls: boardTestCalls(&ctdf.JourneyPathItem{OriginStopRef: "stop", DestinationStopRef: "next", OriginDepartureTime: at, DestinationArrivalTime: at.Add(time.Minute)})}
	}
	journeys := make([]*ctdf.Journey, 0, 141)
	for i := 0; i < 140; i++ {
		journeys = append(journeys, makeJourney(fmt.Sprintf("day-%03d", i), clock.Add(10*time.Hour+time.Duration(i)*time.Minute)))
	}
	journeys = append(journeys, makeJourney("overnight", clock.Add(25*time.Hour+30*time.Minute)))
	source := Source{DepartureGraph: departuregraph.New(overnightGraphLoader{journeys}, departuregraph.Config{Enabled: true})}
	q := query.DepartureBoard{Stop: &ctdf.Stop{PrimaryIdentifier: "stop"}, Count: 1, StartDateTime: serviceDate.Add(25 * time.Hour)}
	for attempt := 0; attempt < 2; attempt++ {
		got := source.getBoardJourneys(q, "unused", nil, serviceDate, ctdf.BoardTypeDeparture)
		if len(got) != 1 || got[0].PrimaryIdentifier != "overnight" {
			t.Fatalf("attempt %d: got %#v, want the overnight journey", attempt, got)
		}
	}
}

func TestBoardIncludesEarlierCallsFromNextServiceDate(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	previousRedis := redis_client.Client
	redis_client.Client = client
	t.Cleanup(func() { redis_client.Client = previousRedis; client.Close() })

	trip := func(zone string, hour, minute int) *ctdf.Journey {
		at := ctdf.ServiceTimeAt(hour, minute, 0)
		return &ctdf.Journey{
			PrimaryIdentifier: zone, DepartureTimezone: zone, DepartureTime: at,
			DataSource:   &ctdf.DataSourceReference{OriginalFormat: "gtfs-schedule"},
			Availability: &ctdf.Availability{Match: []ctdf.AvailabilityRule{{Type: ctdf.AvailabilityMatchAll}}},
			Calls:        boardTestCalls(&ctdf.JourneyPathItem{OriginStopRef: "stop", DestinationStopRef: "next", OriginDepartureTime: at, DestinationArrivalTime: at.Add(time.Minute)}),
		}
	}
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	for _, tc := range []struct {
		zone        string
		start, want time.Time
		journeys    []*ctdf.Journey
	}{
		// Tomorrow's 00:10 Paris departure is earlier than today's 23:45 London departure.
		{"Europe/London", time.Date(2027, 1, 5, 23, 0, 0, 0, time.UTC), time.Date(2027, 1, 5, 23, 10, 0, 0, time.UTC),
			[]*ctdf.Journey{trip("Europe/London", 23, 45), trip("Europe/Paris", 0, 10)}},
		// 6 September has no local midnight. A search after 09:00 still needs the 7th.
		{"America/Santiago", time.Date(2026, 9, 6, 13, 0, 0, 0, time.UTC), time.Date(2026, 9, 7, 12, 0, 0, 0, time.UTC),
			[]*ctdf.Journey{trip("America/Santiago", 9, 0)}},
	} {
		mt.Run(tc.zone, func(mt *mtest.T) {
			loc, err := time.LoadLocation(tc.zone)
			if err != nil {
				mt.Fatal(err)
			}
			previousDB := database.Instance
			database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
			mt.Cleanup(func() { database.Instance = previousDB })
			mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+".journeys", mtest.FirstBatch))
			for range 3 {
				mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+".service_alerts", mtest.FirstBatch))
			}
			source := Source{DepartureGraph: departuregraph.New(overnightGraphLoader{tc.journeys}, departuregraph.Config{Enabled: true})}
			entries, err := source.BoardQuery(query.DepartureBoard{Stop: &ctdf.Stop{PrimaryIdentifier: "stop"}, Count: 1, StartDateTime: tc.start.In(loc)})
			if err != nil {
				mt.Fatal(err)
			}
			var first time.Time
			for _, entry := range entries {
				if first.IsZero() || entry.Time.Before(first) {
					first = entry.Time
				}
			}
			if !first.Equal(tc.want) {
				mt.Fatalf("first departure = %v, want %v", first, tc.want)
			}
		})
	}
}

func TestBoardUsesCompleteGraphWithoutRealtime(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	previousRedis := redis_client.Client
	redis_client.Client = client
	t.Cleanup(func() { redis_client.Client = previousRedis; client.Close() })
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	for _, empty := range []bool{false, true} {
		mt.Run(fmt.Sprintf("empty=%t", empty), func(mt *mtest.T) {
			previousDB := database.Instance
			database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
			mt.Cleanup(func() { database.Instance = previousDB })
			serviceDate := time.Date(2027, 1, 10, 0, 0, 0, 0, time.UTC)
			at := ctdf.ServiceTimeAt(10, 0, 0)
			var journeys []*ctdf.Journey
			if !empty {
				journeys = []*ctdf.Journey{{PrimaryIdentifier: "scheduled", DepartureTime: at,
					Availability: &ctdf.Availability{Match: []ctdf.AvailabilityRule{{Type: ctdf.AvailabilityMatchAll}}},
					Calls:        boardTestCalls(&ctdf.JourneyPathItem{OriginStopRef: "stop", DestinationStopRef: "next", OriginDepartureTime: at, DestinationArrivalTime: at.Add(time.Minute)}),
				}}
			}
			cache := &cachedresults.Cache{}
			cache.Setup()
			source := Source{DepartureGraph: departuregraph.New(overnightGraphLoader{journeys}, departuregraph.Config{Enabled: true}), CachedResults: cache}
			for attempt := 0; attempt < 2; attempt++ {
				mt.ClearEvents()
				// Only the dynamic amendments query and, for a nonempty window,
				// cancellation alerts should touch MongoDB. Static schedules stay in the graph.
				mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+".journeys", mtest.FirstBatch))
				if !empty {
					mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+".service_alerts", mtest.FirstBatch))
				}
				entries, err := source.BoardQuery(query.DepartureBoard{Stop: &ctdf.Stop{PrimaryIdentifier: "stop"}, Count: 1, StartDateTime: serviceDate.Add(9 * time.Hour)})
				if err != nil {
					mt.Fatal(err)
				}
				want := 1
				if empty {
					want = 0
				}
				if len(entries) != want {
					mt.Fatalf("got %d entries, want %d", len(entries), want)
				}
				journeyReads := 0
				for _, event := range mt.GetAllStartedEvents() {
					if event.CommandName == "find" && event.Command.Lookup("find").StringValue() == "journeys" {
						journeyReads++
					}
				}
				if journeyReads != 1 {
					mt.Fatalf("got %d journey reads, want only the dynamic amendments query", journeyReads)
				}
			}
			if !empty {
				nextDate := serviceDate.AddDate(0, 0, 1)
				mt.AddMockResponses(
					mtest.CreateCursorResponse(0, mt.DB.Name()+".journeys", mtest.FirstBatch),
					mtest.CreateCursorResponse(0, mt.DB.Name()+".service_alerts", mtest.FirstBatch),
					mtest.CreateCursorResponse(0, mt.DB.Name()+".service_alerts", mtest.FirstBatch),
				)
				q := query.DepartureBoard{Stop: &ctdf.Stop{PrimaryIdentifier: "stop"}, Count: 1, StartDateTime: serviceDate.Add(9 * time.Hour)}
				entries, err := source.BoardQueryWithEntryFilter(q, func(entry *ctdf.DepartureBoard) bool {
					return !entry.Time.Before(nextDate)
				})
				if err != nil || len(entries) != 1 || entries[0].ServiceDate != ctdf.DateOf(nextDate) {
					mt.Fatalf("entries = %v, err = %v, want the following day's departure after filtering", entries, err)
				}
			}
		})
	}
}

func TestSaturatedGraphFallsBackToCompleteJourneyCache(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	previousRedis := redis_client.Client
	redis_client.Client = client
	t.Cleanup(func() { redis_client.Client = previousRedis; client.Close() })
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("candidate limit", func(mt *mtest.T) {
		previousDB := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = previousDB })
		serviceDate := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
		clock := ctdf.ServiceTimeAt(0, 0, 0)
		journeys := make([]*ctdf.Journey, 0, 141)
		documents := make([]bson.D, 0, 141)
		for i := 0; i < 141; i++ {
			at := clock.Add(21*time.Hour + time.Duration(i)*time.Minute)
			if i == 140 {
				at = clock.Add(25*time.Hour + 30*time.Minute)
			}
			journey := &ctdf.Journey{PrimaryIdentifier: fmt.Sprintf("journey-%03d", i), DepartureTime: at, Availability: &ctdf.Availability{Match: []ctdf.AvailabilityRule{{Type: ctdf.AvailabilityMatchAll}}}, Calls: boardTestCalls(&ctdf.JourneyPathItem{OriginStopRef: "stop", DestinationStopRef: "next", OriginDepartureTime: at, DestinationArrivalTime: at.Add(time.Minute)})}
			encoded, err := bson.Marshal(bson.M{
				"primaryidentifier": journey.PrimaryIdentifier,
				"departuretime":     at,
				"availability": bson.M{"match": bson.A{
					bson.M{"type": ctdf.AvailabilityMatchAll},
				}},
				"originstoprefs":      bson.A{"stop"},
				"destinationstoprefs": bson.A{"next"},
				"calls": bson.A{
					bson.M{"stopref": "stop", "start": true, "arrival": at, "departure": at},
					bson.M{"stopref": "next", "end": true, "arrival": at.Add(time.Minute)},
				},
			})
			if err != nil {
				mt.Fatal(err)
			}
			var doc bson.D
			if err := bson.Unmarshal(encoded, &doc); err != nil {
				mt.Fatal(err)
			}
			journeys = append(journeys, journey)
			documents = append(documents, doc)
		}
		mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+".journeys", mtest.FirstBatch, documents...))
		cache := &cachedresults.Cache{}
		cache.Setup()
		source := Source{DepartureGraph: departuregraph.New(overnightGraphLoader{journeys}, departuregraph.Config{Enabled: true}), CachedResults: cache}
		q := query.DepartureBoard{Stop: &ctdf.Stop{PrimaryIdentifier: "stop"}, Count: 1, StartDateTime: serviceDate.Add(25 * time.Hour)}
		got, fromGraph, err := source.getBoardJourneysWithSource(q, "test", bson.M{}, serviceDate, ctdf.BoardTypeDeparture)
		if err != nil || fromGraph || len(got) != len(journeys) {
			mt.Fatalf("got %d journeys, graph=%t, err=%v; want complete fallback", len(got), fromGraph, err)
		}
		if got[len(got)-1].PrimaryIdentifier != "journey-140" {
			mt.Fatal("fallback omitted the overnight journey")
		}
		if len(got[len(got)-1].Calls) != 2 || got[len(got)-1].Calls[0].StopRef != "stop" ||
			got[len(got)-1].Calls[1].StopRef != "next" ||
			!got[len(got)-1].Calls[1].Arrival.Equal(ctdf.ServiceTimeAt(25, 31, 0)) {
			mt.Fatalf("fallback did not reconstruct ordered calls: %#v", got[len(got)-1].Calls)
		}
	})
}

func (l *localGraphLoader) LoadStopJourneys(_ context.Context, _ []string, _ time.Time) ([]*ctdf.Journey, error) {
	l.loads++
	return []*ctdf.Journey{l.journey}, nil
}

func (l *localGraphLoader) ScanJourneys(_ context.Context, _ []time.Time, _ string, visit func(*ctdf.Journey, string) error) error {
	return visit(l.journey, l.journey.PrimaryIdentifier)
}

func TestDepartureBoardCandidateLookupUsesLazyGraph(t *testing.T) {
	serviceTime := ctdf.ServiceTimeAt(8, 30, 0)
	journey := &ctdf.Journey{
		PrimaryIdentifier: "journey-graph",
		DepartureTime:     serviceTime,
		Availability: &ctdf.Availability{Match: []ctdf.AvailabilityRule{{
			Type: ctdf.AvailabilityMatchAll,
		}}},
		Calls: boardTestCalls(&ctdf.JourneyPathItem{
			OriginStopRef:          "stop-a",
			DestinationStopRef:     "stop-b",
			OriginDepartureTime:    serviceTime,
			DestinationArrivalTime: serviceTime.Add(10 * time.Minute),
		}),
	}
	loader := &localGraphLoader{journey: journey}
	graph := departuregraph.New(loader, departuregraph.Config{Enabled: true})
	source := Source{DepartureGraph: graph}
	stop := &ctdf.Stop{PrimaryIdentifier: "stop-a"}
	serviceDate := time.Date(2026, time.August, 10, 0, 0, 0, 0, time.UTC)

	journeys := source.getBoardJourneys(query.DepartureBoard{Stop: stop}, "unused", nil, serviceDate, ctdf.BoardTypeDeparture)
	if len(journeys) != 1 || journeys[0].PrimaryIdentifier != "journey-graph" {
		t.Fatalf("graph journeys = %#v", journeys)
	}
	if loader.loads != 1 {
		t.Fatalf("graph loads = %d, want 1", loader.loads)
	}

	journeys = source.getBoardJourneys(query.DepartureBoard{Stop: stop}, "unused", nil, serviceDate, ctdf.BoardTypeDeparture)
	if len(journeys) != 1 || loader.loads != 1 {
		t.Fatalf("completed graph lookup journeys=%d loads=%d, want 1 and 1", len(journeys), loader.loads)
	}
}

func TestDepartureGraphCandidateLimitOverfetchesAndBoundsResults(t *testing.T) {
	for _, test := range []struct {
		count int
		want  int
	}{
		{count: 0, want: 128},
		{count: 12, want: 128},
		{count: 24, want: 192},
		{count: 3000, want: 20000},
	} {
		if got := departureGraphCandidateLimit(test.count); got != test.want {
			t.Errorf("candidate limit for count %d = %d, want %d", test.count, got, test.want)
		}
	}
}

func TestBoardStopAliasFallbackIncludesAllBoardIdentifiers(t *testing.T) {
	aliases, requested := boardStopAliasFallback([]string{"station", "platform", "station"})

	want := []string{"station", "platform"}
	if !reflect.DeepEqual(aliases["station"], want) || !reflect.DeepEqual(aliases["platform"], want) {
		t.Fatalf("fallback aliases = %#v, want both board identifiers: %v", aliases, want)
	}
	if len(requested) != 2 {
		t.Fatalf("requested identifiers = %#v, want two unique identifiers", requested)
	}
}

func TestCancelledBoardStopsBeforeLookup(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := (Source{}).BoardQuery(query.DepartureBoard{Context: ctx})
	if err != context.Canceled {
		t.Fatalf("got %v", err)
	}
}
