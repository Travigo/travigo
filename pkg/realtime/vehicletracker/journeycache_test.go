package vehicletracker

import (
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/adjust/rmq/v5"
	"github.com/klauspost/compress/s2"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/redis_client"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestJourneyStopOccurrencesPreserveRepeatedAndTerminalStops(t *testing.T) {
	journey := &ctdf.Journey{Calls: ctdf.JourneyCallsFromLegs([]*ctdf.JourneyPathItem{
		{OriginStopRef: "waterloo", DestinationStopRef: "vauxhall"},
		{OriginStopRef: "vauxhall", DestinationStopRef: "waterloo"},
		{OriginStopRef: "waterloo", DestinationStopRef: "clapham"},
	}...)}

	got := journeyStopOccurrences(journey)
	want := map[string][]int{
		"waterloo": {0, 2},
		"vauxhall": {1},
		"clapham":  {3},
	}
	if len(got) != len(want) {
		t.Fatalf("got %v stop refs, want %v", got, want)
	}
	for stopRef, wantIndices := range want {
		gotIndices := got[stopRef]
		if len(gotIndices) != len(wantIndices) {
			t.Fatalf("%s occurrences = %v, want %v", stopRef, gotIndices, wantIndices)
		}
		for i := range wantIndices {
			if gotIndices[i] != wantIndices[i] {
				t.Fatalf("%s occurrences = %v, want %v", stopRef, gotIndices, wantIndices)
			}
		}
	}
}

func TestPruneJourneyCacheLockedRemovesOldestEntries(t *testing.T) {
	consumer := &BatchConsumer{
		trackedJourneyCache: &trackedJourneyCache{journeyCache: map[string]*cachedTrackedJourney{}},
	}

	for index := 0; index < trackedJourneyCacheMaxEntries+2; index += 1 {
		entry := &cachedTrackedJourney{journeyID: strconv.Itoa(index), LastUsed: time.Unix(int64(index), 0)}
		consumer.journeyCache[entry.journeyID] = entry
		consumer.touchJourneyCacheLocked(entry)
	}

	consumer.pruneJourneyCacheLocked()

	if len(consumer.journeyCache) != trackedJourneyCacheMaxEntries {
		t.Fatalf("expected %d entries, got %d", trackedJourneyCacheMaxEntries, len(consumer.journeyCache))
	}
	if consumer.journeyCache["0"] != nil || consumer.journeyCache["1"] != nil {
		t.Fatal("expected oldest cache entries to be pruned")
	}
}

func TestJourneyCacheKeepsReusedJourneysThroughAFeedScan(t *testing.T) {
	cache := trackedJourneyCache{journeyCache: map[string]*cachedTrackedJourney{}, maxBytes: 4}
	add := func(id string) {
		entry := &cachedTrackedJourney{journeyID: id, bytes: 1}
		cache.journeyCache[id] = entry
		cache.bytes++
		cache.touchJourneyCacheLocked(entry)
		cache.pruneJourneyCacheLocked()
	}
	add("reused")
	cache.touchJourneyCacheLocked(cache.journeyCache["reused"])
	for _, id := range []string{"one", "two", "three", "four", "five", "six"} {
		add(id)
	}
	if cache.journeyCache["reused"] == nil || cache.journeyCache["three"] != nil || cache.bytes != cache.maxBytes {
		t.Fatalf("feed scan evicted the wrong entries: %v", cache.journeyCache)
	}
	// New repeat accesses can replace protected entries within the same budget.
	cache.touchJourneyCacheLocked(cache.journeyCache["four"])
	cache.touchJourneyCacheLocked(cache.journeyCache["five"])
	if cache.reusedBytes != 2 || cache.journeyCache["reused"].reused {
		t.Fatal("old protected entries must give way to newer repeat accesses")
	}
}

func TestConsumersShareJourneyLoadAndHydration(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("concurrent consumers", func(mt *mtest.T) {
		oldDatabase, oldConnection := database.Instance, redis_client.QueueConnection
		oldCache := processTrackedJourneyCache
		processTrackedJourneyCache = &trackedJourneyCache{}
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		redis_client.QueueConnection = rmq.NewTestConnection()
		mt.Cleanup(func() {
			database.Instance, redis_client.QueueConnection = oldDatabase, oldConnection
			processTrackedJourneyCache = oldCache
		})
		identifier := mt.Name()
		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, mt.DB.Name()+".journeys", mtest.FirstBatch, bson.D{
				{Key: "primaryidentifier", Value: identifier},
				{Key: "serviceref", Value: identifier + ":service"},
				{Key: "calls", Value: bson.A{
					bson.D{{Key: "stopref", Value: "origin"}, {Key: "start", Value: true}},
					bson.D{{Key: "stopref", Value: identifier + ":dest"}, {Key: "end", Value: true}},
				}},
			}),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".services", mtest.FirstBatch, bson.D{{Key: "primaryidentifier", Value: "service"}}),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".stops", mtest.FirstBatch, bson.D{{Key: "primaryidentifier", Value: identifier + ":dest"}}),
		)
		consumers := make([]*BatchConsumer, numConsumers)
		for i := range consumers {
			consumers[i] = NewBatchConsumer(i)
			if consumers[i].trackedJourneyCache != processTrackedJourneyCache {
				mt.Fatal("consumer does not use the process cache")
			}
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		entries := make([]*cachedTrackedJourney, 50)
		errs := make([]error, len(entries))
		for i := range entries {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				entries[i], errs[i] = consumers[i%numConsumers].getCachedTrackedJourney(identifier, time.Now())
				if errs[i] == nil {
					entries[i].journeyForMatching()
				}
			}(i)
		}
		close(start)
		wg.Wait()
		for i, entry := range entries {
			if errs[i] != nil {
				mt.Fatalf("lookup %d: %v", i, errs[i])
			}
			if entry != entries[0] {
				mt.Fatal("consumers received separate cache entries")
			}
		}
		// All concurrent reads can join a single in-flight load. Force a
		// subsequent hit before checking protected-segment accounting.
		e, err := processTrackedJourneyCache.getCachedTrackedJourney(identifier, time.Now())
		if err != nil || e != entries[0] || e.matching.journey == nil || processTrackedJourneyCache.bytes != e.bytes || processTrackedJourneyCache.reusedBytes != e.bytes {
			mt.Fatalf("hydration accounting: cache=%d protected=%d entry=%d err=%v", processTrackedJourneyCache.bytes, processTrackedJourneyCache.reusedBytes, entries[0].bytes, err)
		}
		if got := len(mt.GetAllStartedEvents()); got != 3 {
			mt.Fatalf("got %d database commands, want one journey, service and stop load", got)
		}
		if got := entries[0].StopOccurrences[identifier+":dest"]; len(got) != 1 || got[0] != 1 {
			mt.Fatalf("shared stop occurrences = %v", got)
		}
	})
}

func TestTrackedJourneyRetriesServiceAfterTemporaryFailure(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("failure then recovery", func(mt *mtest.T) {
		oldDatabase := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = oldDatabase })
		cache := &trackedJourneyCache{}
		id, serviceRef := mt.Name(), mt.Name()+":service"
		journeyResponse := func() bson.D {
			return mtest.CreateCursorResponse(0, mt.DB.Name()+".journeys", mtest.FirstBatch, bson.D{
				{Key: "primaryidentifier", Value: id}, {Key: "serviceref", Value: serviceRef},
				{Key: "calls", Value: bson.A{bson.D{{Key: "stopref", Value: "A"}, {Key: "start", Value: true}}, bson.D{{Key: "stopref", Value: "B"}, {Key: "end", Value: true}}}},
			})
		}
		mt.AddMockResponses(journeyResponse(), mtest.CreateCommandErrorResponse(mtest.CommandError{Code: 123, Message: "temporary failure"}), journeyResponse(), mtest.CreateCursorResponse(0, mt.DB.Name()+".services", mtest.FirstBatch, bson.D{{Key: "primaryidentifier", Value: serviceRef}}))
		first, err := cache.getCachedTrackedJourney(id, time.Now())
		if err != nil || first == nil || first.Journey.Service != nil {
			mt.Fatalf("failed lookup must leave current update usable: %v", err)
		}
		if len(cache.journeyCache) != 0 {
			mt.Fatal("journey with failed service lookup was cached")
		}
		second, err := cache.getCachedTrackedJourney(id, time.Now())
		if err != nil || second == nil || second.Journey.Service == nil || second.Journey.Service.PrimaryIdentifier != serviceRef {
			mt.Fatalf("service did not recover: entry=%+v error=%v", second, err)
		}
		third, err := cache.getCachedTrackedJourney(id, time.Now())
		if err != nil || third != second || len(mt.GetAllStartedEvents()) != 4 {
			mt.Fatalf("recovered journey was not cached: %v", err)
		}
	})
}

func TestCompactJourneyCacheReusesEvictedSchedules(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("feed scan", func(mt *mtest.T) {
		old := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		defer func() { database.Instance = old }()
		cache := &trackedJourneyCache{maxBytes: 15000}
		service := mt.Name() + time.Now().String()
		for i := range 6 {
			id := strconv.Itoa(i)
			mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+".journeys", mtest.FirstBatch, bson.D{
				{Key: "primaryidentifier", Value: id}, {Key: "serviceref", Value: service},
				{Key: "calls", Value: bson.A{bson.M{"stopref": "A", "start": true}, bson.M{"stopref": "B", "end": true}}},
			}))
			if i == 0 {
				mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+".services", mtest.FirstBatch, bson.D{{Key: "primaryidentifier", Value: service}}))
			}
			if _, err := cache.getCachedTrackedJourney(id, time.Now()); err != nil {
				mt.Fatal(err)
			}
		}
		if cache.journeyCache["0"] != nil || cache.compact["0"] == nil {
			mt.Fatalf("expected first journey only in compact cache, %d hot, %d compact", len(cache.journeyCache), len(cache.compact))
		}
		for i := range 6 {
			id := strconv.Itoa(i)
			got, err := cache.getCachedTrackedJourney(id, time.Now())
			if err != nil || got.Journey.PrimaryIdentifier != id || got.Journey.Service.PrimaryIdentifier != service || got.StopOccurrences["B"][0] != 1 {
				mt.Fatal("restore", id, err)
			}
			if cache.bytes+cache.compactBytes > cache.maxBytes || cache.compactBytes > cache.maxBytes/3 {
				mt.Fatal("exceeded cache budget")
			}
		}
		if reads := len(mt.GetAllStartedEvents()); reads != 7 {
			mt.Fatalf("second scan read MongoDB, %d total commands", reads)
		}
	})
}

func BenchmarkCompactJourneyRestore(b *testing.B) {
	clock := time.Date(0, 1, 1, 9, 0, 0, 0, time.UTC)
	journey := ctdf.Journey{PrimaryIdentifier: "bench", Calls: make([]ctdf.JourneyCall, 60)}
	for i := range journey.Calls {
		journey.Calls[i] = ctdf.JourneyCall{StopRef: strconv.Itoa(i), Start: i == 0, End: i == 59, Arrival: clock, Departure: clock, HasGTFSStopSequence: true, GTFSStopSequence: i + 1}
	}
	raw, err := bson.Marshal(journey)
	if err != nil {
		b.Fatal(err)
	}
	cache := &trackedJourneyCache{maxBytes: 1 << 20}
	cache.keepPackedLocked("bench", s2.Encode(nil, raw), len(journey.Calls))
	b.ReportAllocs()
	for b.Loop() {
		entry, err := cache.getCachedTrackedJourney("bench", clock)
		if err != nil || len(entry.Journey.Calls) != 60 {
			b.Fatal(err)
		}
		cache.recent.Remove(entry.cachePosition)
		delete(cache.journeyCache, "bench")
		cache.bytes = 0
	}
}

func TestPackedJourneyMatchesBSON(t *testing.T) {
	clock := time.Date(0, 1, 1, 23, 55, 0, 0, time.UTC)
	journey := ctdf.Journey{PrimaryIdentifier: "trip", DepartureTimezone: "Europe/London", OtherIdentifiers: map[string]string{"BlockNumber": "bus"}, Calls: []ctdf.JourneyCall{
		{Start: true, StopRef: "A", Departure: clock, Outgoing: &ctdf.JourneyLeg{Distance: 432, TrackRef: "track", PassingPath: []string{"via"}, OriginFareLocationRef: "zone"}},
		{StopRef: "B", Arrival: clock.Add(time.Hour), GTFSStopSequence: 42, HasGTFSStopSequence: true, Platform: "2", End: true},
		{Start: true, StopRef: "A", Departure: clock.Add(2 * time.Hour)},
		{End: true, StopRef: "C", FormationID: "formation"},
	}}
	raw, err := bson.Marshal(journey)
	if err != nil {
		t.Fatal(err)
	}
	var want, got ctdf.Journey
	if err = bson.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	if err = decodePackedJourney(raw, len(journey.Calls), &got); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("compact restore differs: %v, %+v", err, got)
	}
	for _, count := range []int{3, 5} {
		if err := decodePackedJourney(raw, count, new(ctdf.Journey)); err == nil {
			t.Fatalf("accepted count %d", count)
		}
	}
}

func TestStopViewUpgradePreservesReadersAndExpiry(t *testing.T) {
	for _, perLeg := range []bool{false, true} {
		ref := t.Name() + strconv.FormatBool(perLeg)
		point := ctdf.Location{Type: "Point", Coordinates: []float64{1, 52}}
		processJourneyTrackCache.put(ref, testShape(ctdf.JourneyTrack{Track: []ctdf.Location{point, point}}), false, time.Now())
		j := &ctdf.Journey{Calls: []ctdf.JourneyCall{{Start: true, StopRef: "A", Outgoing: &ctdf.JourneyLeg{}}, {End: true, StopRef: "B", Stop: &ctdf.Stop{Location: &point}}}}
		if perLeg {
			j.Calls[0].Outgoing.TrackRef = ref
		} else {
			j.TrackRef = ref
		}
		entry := &cachedTrackedJourney{Journey: j}
		stops := entry.hydratedJourney(false)
		expiry := time.Now().Add(time.Second)
		entry.matching.expires = expiry
		full := entry.journeyForMatching()
		if !stops.stopsOnly || entry.matching.stopsOnly || !entry.matching.expires.Equal(expiry) || entry.hydratedJourney(false).tracks[ref] != full.tracks[ref] {
			t.Fatal("lost cached stops or prolonged their lifetime")
		}
		if len(stops.tracks) != 0 || len(stops.journey.Calls[0].Outgoing.Track) != 0 || len(j.Calls[0].Outgoing.Track) != 0 {
			t.Fatal("track hydration mutated earlier readers")
		}
		if full.tracks[ref].Points.len() != 2 {
			t.Fatal("track missing from upgraded view")
		}
	}
}

func BenchmarkTrackedJourneyDecode(b *testing.B) {
	clock := time.Date(0, 1, 1, 9, 0, 0, 0, time.UTC)
	journey := ctdf.Journey{PrimaryIdentifier: "trip", Calls: make([]ctdf.JourneyCall, 60)}
	for i := range journey.Calls {
		journey.Calls[i] = ctdf.JourneyCall{StopRef: "stop-" + strconv.Itoa(i), Start: i == 0, End: i == 59, Arrival: clock, Departure: clock, Outgoing: &ctdf.JourneyLeg{TrackRef: "track", Distance: 50}}
	}
	raw, err := bson.Marshal(journey)
	if err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		var decoded ctdf.Journey
		if err := decodeTrackedJourney(raw, &decoded); err != nil {
			b.Fatal(err)
		}
	}
}

func TestTrackedJourneyDecodeMatchesDriver(t *testing.T) {
	for _, calls := range []any{
		nil, bson.A{}, bson.A{nil},
		bson.A{bson.M{"stopref": "A", "departure": "2026-01-01T12:00:00Z", "platform": nil}, bson.M{"arrival": time.UnixMilli(-1234), "stopref": "B"}},
		bson.A{bson.M{"arrival": true}},
		bson.A{"invalid call"},
	} {
		raw, err := bson.Marshal(bson.M{"calls": calls, "primaryidentifier": "trip"})
		if err != nil {
			t.Fatal(err)
		}
		var want, got ctdf.Journey
		wantErr := bson.Unmarshal(raw, &want)
		gotErr := decodeTrackedJourney(raw, &got)
		if (wantErr == nil) != (gotErr == nil) || (wantErr == nil && !reflect.DeepEqual(got, want)) {
			t.Fatalf("calls %v: driver %+v (%v), tracker %+v (%v)", calls, want, wantErr, got, gotErr)
		}
	}
}
