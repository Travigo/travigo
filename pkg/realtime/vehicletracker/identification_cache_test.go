package vehicletracker

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/adjust/rmq/v5"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/realtime/telemetry"
	"github.com/travigo/travigo/pkg/redis_client"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func setupIdentificationTestRedis(t *testing.T) *miniredis.Miniredis {
	t.Helper()

	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	previousClient := redis_client.Client
	redis_client.Client = client
	t.Cleanup(func() {
		redis_client.Client = previousClient
		_ = client.Close()
	})
	return server
}

func TestTfLBusFallbackPreservesJourneyRef(t *testing.T) {
	setupIdentificationTestRedis(t)
	queue := rmq.NewTestQueue("tfl-bus-queue")
	event := &VehicleUpdateEvent{VehicleLocationUpdate: &VehicleLocationUpdate{VehicleIdentifier: "bus"}}
	info := map[string]string{"PublishedLineName": "H14", "OriginAimedDepartureTime": "2026-12-30T16:00:00Z"}
	for _, ref := range []string{"430509", "430509", "430510"} {
		info["VehicleJourneyRef"] = ref
		publishTfLBusFallback(queue, event, info)
	}
	if len(queue.LastDeliveries) != 2 {
		t.Fatalf("got %d fallback events, expected two distinct journeys", len(queue.LastDeliveries))
	}
	for i, want := range []string{"430509", "430510"} {
		var payload struct{ VehicleJourneyRef string }
		if err := json.Unmarshal([]byte(queue.LastDeliveries[i]), &payload); err != nil || payload.VehicleJourneyRef != want {
			t.Fatalf("fallback reference = %q, want %q, err = %v", payload.VehicleJourneyRef, want, err)
		}
	}
}

func TestIdentificationMappingAcceptsOnlyNewerUpdates(t *testing.T) {
	setupIdentificationTestRedis(t)
	ctx := context.Background()
	initial := time.Date(2026, 7, 9, 12, 0, 0, 0, time.UTC)
	newer := initial.Add(time.Minute)

	storeIdentificationMapping(ctx, "vehicle-1", "journey-1", initial, identificationCacheTTL)

	journeyID, found, err := touchExistingIdentificationMapping(ctx, "vehicle-1", newer)
	if err != nil {
		t.Fatalf("touch newer mapping: %v", err)
	}
	if !found || journeyID != "journey-1" {
		t.Fatalf("expected journey mapping, got id=%q found=%t", journeyID, found)
	}

	journeyID, found, err = touchExistingIdentificationMapping(ctx, "vehicle-1", initial)
	if err != nil {
		t.Fatalf("touch stale mapping: %v", err)
	}
	if !found || journeyID != "" {
		t.Fatalf("expected stale update to be ignored, got id=%q found=%t", journeyID, found)
	}
}

func TestIdentificationMappingReturnsMissAndSuppressesFailures(t *testing.T) {
	setupIdentificationTestRedis(t)
	ctx := context.Background()
	now := time.Now()

	journeyID, found, err := touchExistingIdentificationMapping(ctx, "missing", now)
	if err != nil {
		t.Fatalf("touch missing mapping: %v", err)
	}
	if found || journeyID != "" {
		t.Fatalf("expected cache miss, got id=%q found=%t", journeyID, found)
	}

	storeIdentificationMapping(ctx, "failed", "N/A", now, identificationCacheTTL)
	journeyID, found, err = touchExistingIdentificationMapping(ctx, "failed", now.Add(time.Second))
	if err != nil {
		t.Fatalf("touch suppressed mapping: %v", err)
	}
	if !found || journeyID != "" {
		t.Fatalf("expected suppressed mapping, got id=%q found=%t", journeyID, found)
	}
}

func TestSiriReusesMatchWhileCheckingGTFSOwnership(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("fixed expiry", func(mt *mtest.T) {
		server := setupIdentificationTestRedis(mt.T)
		oldDatabase := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = oldDatabase })

		operatorRef := mt.Name() + time.Now().String()
		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, mt.DB.Name()+".operators", mtest.FirstBatch,
				bson.D{{Key: "primaryidentifier", Value: operatorRef}}),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".services", mtest.FirstBatch,
				bson.D{{Key: "primaryidentifier", Value: "service"}, {Key: "servicename", Value: "1"}}),
		)
		mockMatch := func(journeyID string) {
			namespace := mt.DB.Name() + ".journeys"
			mt.AddMockResponses(mtest.CreateCursorResponse(0, namespace, mtest.FirstBatch, bson.D{
				{Key: "primaryidentifier", Value: journeyID},
				{Key: "availability", Value: bson.M{"match": bson.A{bson.M{"type": "MatchAll"}}}},
				{Key: "calls", Value: bson.A{
					bson.M{"stopref": "from", "start": true},
					bson.M{"stopref": "to", "end": true},
				}},
			}))
		}

		ctx := context.Background()
		consumer := &BatchConsumer{}
		info := map[string]string{
			"OperatorRef": operatorRef, "PublishedLineName": "1", "VehicleJourneyRef": "trip-a",
			"FramedVehicleJourneyDate": "2026-11-10", "LinkedDataset": "schedule",
		}
		event := &VehicleUpdateEvent{
			LocalID: "siri-trip-a", SourceType: "siri-vm",
			RecordedAt: time.Now().Add(-10 * time.Second),
			DataSource: &ctdf.DataSourceReference{DatasetID: "siri"},
			VehicleLocationUpdate: &VehicleLocationUpdate{
				Location: ctdf.Location{Type: "Point", Coordinates: []float64{1, 51}}, VehicleIdentifier: "vehicle", Timeframe: "2026-11-10",
			},
		}
		identify := func(want string) {
			mt.Helper()
			if got, _ := consumer.identifyVehicle(event, event.SourceType, info); got != want {
				mt.Fatalf("identify %s: got %q, want %q", event.LocalID, got, want)
			}
			event.RecordedAt = event.RecordedAt.Add(time.Second)
		}

		storeGTFSJourneyOwnership(ctx, event, info, "journey-a")
		mockMatch("journey-a")
		identify("")
		server.FastForward(time.Minute)
		identify("")
		if got := len(mt.GetAllStartedEvents()); got != 3 {
			mt.Fatalf("cached suppression ran another timetable search: %d Mongo commands", got)
		}

		// A late result from a concurrent miss must not restart the cache window.
		storeIdentificationMappingWithExpiry(ctx, event.LocalID, "journey-a", event.RecordedAt, suppressedSiriMatchTTL, true, "")
		storeGTFSJourneyOwnership(ctx, event, info, "journey-b")
		identify("journey-a")

		event.LocalID = "siri-trip-b"
		info["VehicleJourneyRef"] = "trip-b"
		mockMatch("journey-b")
		identify("")

		server.FastForward(time.Minute + time.Second)
		event.LocalID = "siri-trip-a"
		info["VehicleJourneyRef"] = "trip-a"
		identify("journey-a")
		if got := len(mt.GetAllStartedEvents()); got != 4 {
			mt.Fatalf("expected shared service and timetable results to avoid redundant Mongo commands, got %d", got)
		}
	})
}

func TestSiriArrivalTieDoesNotFallBackToGPS(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("two matching arrivals and a conflicting third", func(mt *mtest.T) {
		setupIdentificationTestRedis(mt.T)
		old := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = old })

		operator := mt.Name() + time.Now().String()
		departure := time.Date(0, 1, 1, 12, 35, 0, 0, time.UTC)
		trip := func(id string, minutes int) bson.D {
			return bson.D{
				{Key: "primaryidentifier", Value: id},
				{Key: "departuretimezone", Value: "Europe/London"},
				{Key: "availability", Value: bson.M{"match": bson.A{bson.M{"type": "MatchAll"}}}},
				{Key: "calls", Value: bson.A{
					bson.M{"stopref": "a", "start": true, "departure": departure},
					bson.M{"stopref": id, "arrival": departure.Add(time.Minute)},
					bson.M{"stopref": "b", "end": true, "arrival": departure.Add(time.Duration(minutes) * time.Minute)},
				}},
			}
		}
		ns := mt.DB.Name() + ".journeys"
		ids := []bson.D{}
		for range 3 {
			ids = append(ids, bson.D{{Key: "_id", Value: primitive.NewObjectID()}})
		}
		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, mt.DB.Name()+".operators", mtest.FirstBatch,
				bson.D{{Key: "primaryidentifier", Value: operator}}),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".services", mtest.FirstBatch,
				bson.D{{Key: "primaryidentifier", Value: operator + "-94"}, {Key: "servicename", Value: "94"}}),
			mtest.CreateCursorResponse(0, ns, mtest.FirstBatch, ids...),
			mtest.CreateCursorResponse(0, ns, mtest.FirstBatch, ids...),
			mtest.CreateCursorResponse(0, ns, mtest.FirstBatch, trip("first", 49), trip("second", 49), trip("third", 52)),
		)
		info := map[string]string{
			"OperatorRef": operator, "PublishedLineName": "94", "OriginRef": "a", "DestinationRef": "b",
			"FramedVehicleJourneyDate": "2026-12-30", "OriginAimedDepartureTime": "2026-12-30T12:35:00Z",
			"DestinationAimedArrivalTime": "2026-12-30T13:24:00Z",
		}
		event := &VehicleUpdateEvent{
			LocalID: "arrival-tie", SourceType: "siri-vm", RecordedAt: time.Date(2026, 12, 30, 13, 0, 0, 0, time.UTC),
			DataSource: &ctdf.DataSourceReference{DatasetID: "gb-dft-bods-sirivm-all"},
			VehicleLocationUpdate: &VehicleLocationUpdate{
				Timeframe: "2026-12-30", VehicleIdentifier: "bus", IdentifyingInformation: info,
				Location: ctdf.Location{Type: "Point", Coordinates: []float64{-1.89, 52.48}},
			},
		}
		consumer := &BatchConsumer{}
		if id, status := consumer.identifyVehicle(event, event.SourceType, info); id != "" || status != telemetry.DatasetEventUnmatched {
			mt.Fatalf("arrival tie returned %q, %v", id, status)
		}
		if got := len(mt.GetAllStartedEvents()); got != 5 {
			mt.Fatalf("expected only timetable lookups, got %d Mongo commands", got)
		}
		event.RecordedAt = event.RecordedAt.Add(time.Second)
		if id, status := consumer.identifyVehicle(event, event.SourceType, info); id != "" || status != telemetry.DatasetEventCachedMiss {
			mt.Fatalf("expected a cached miss, got %q, %v", id, status)
		}
	})
}

func TestCivilDepartureOvernightServiceDate(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	const motion = "cy-motion-*-gtfs-schedule"
	for _, tc := range []struct {
		name, linked, start string
		match               bool
	}{
		{"Cyprus civil date and clock", motion, "00:25:00", true},
		{"Málaga civil date and clock", "es-emt-malaga-gtfs-schedule", "00:25:00", true},
		{"Málaga service day clock", "es-emt-malaga-gtfs-schedule", "24:25:00", false},
		{"different departure", motion, "00:15:00", false},
		{"ordinary GTFS service date", "other", "00:25:00", false},
	} {
		mt.Run(tc.name, func(mt *mtest.T) {
			old := database.Instance
			database.Instance = &database.MongoInstance{Database: mt.DB, Client: mt.Client}
			defer func() { database.Instance = old }()
			doc := bson.D{
				{Key: "primaryidentifier", Value: "run"},
				{Key: "departuretime", Value: time.Date(0, 1, 2, 0, 25, 0, 0, time.UTC)},
				{Key: "availability", Value: bson.M{"match": bson.A{bson.M{"type": "Date", "value": "2026-12-27"}}}},
			}
			mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+".journeys", mtest.FirstBatch, doc))
			info := map[string]string{"TripID": "19487811", "TripStartDate": "20261228", "TripStartTime": tc.start, "LinkedDataset": tc.linked}
			u := &VehicleLocationUpdate{Timeframe: "2026-12-28", IdentifyingInformation: info}
			event := &VehicleUpdateEvent{SourceType: "GTFS-RT", VehicleLocationUpdate: u}
			mapping := admissionFor(event, info)
			id, err := identifyGTFS(event, info, &mapping)
			if tc.match {
				if err != nil || id != "run" || u.Timeframe != "2026-12-27" || mapping.date != u.Timeframe {
					mt.Fatalf("expected Sunday journey and cache date, got %q, %v, %s, %s", id, err, u.Timeframe, mapping.date)
				}
			} else if err == nil || id != "" || mapping.date != "" {
				mt.Fatalf("unexpected service date adjustment: %q, %v, %s", id, err, mapping.date)
			}
		})
	}
}

func TestGTFSJourneyOwnershipIsJourneySpecificAndExpiresWithPosition(t *testing.T) {
	setupIdentificationTestRedis(t)
	ctx := context.Background()
	consumer := &BatchConsumer{}
	event := &VehicleUpdateEvent{RecordedAt: time.Now(), VehicleLocationUpdate: &VehicleLocationUpdate{
		Location: ctdf.Location{Type: "Point", Coordinates: []float64{1, 51}}, VehicleIdentifier: "vehicle-1",
		Timeframe: "2026-07-21",
	}}
	information := map[string]string{"LinkedDataset": "gb-dft-bods-gtfs-schedule-*"}

	storeGTFSJourneyOwnership(ctx, event, information, "journey-a")

	if !consumer.gtfsOwnsJourney(event, information, "journey-a") {
		t.Fatal("expected GTFS to own the same journey")
	}
	if consumer.gtfsOwnsJourney(event, information, "journey-b") {
		t.Fatal("GTFS ownership must not suppress a different journey after vehicle turn-over")
	}

	ttl, err := redis_client.Client.TTL(ctx, gtfsJourneyOwnershipKey(information["LinkedDataset"], "vehicle-1", "2026-07-21")).Result()
	if err != nil {
		t.Fatalf("get ownership TTL: %v", err)
	}
	if ttl > gtfsJourneyOwnershipTTL || ttl < gtfsJourneyOwnershipTTL-time.Minute {
		t.Fatalf("expected approximately %s TTL, got %s", gtfsJourneyOwnershipTTL, ttl)
	}
}

func TestMissRetryAndOwnershipExpiry(t *testing.T) {
	redis := setupIdentificationTestRedis(t)
	ctx := t.Context()
	now := time.Now().Add(-time.Second)
	storeIdentificationMappingWithExpiry(ctx, "run", "N/A", now, identificationMissTTL, false, "old")
	for evidence, want := range map[string]string{"old": "suppressed", "new": "suppressed", "": "suppressed"} {
		if _, status, err := touchMapping(ctx, "run", now.Add(time.Second), "", evidence); err != nil || status != want {
			t.Fatalf("%q: %s %v", evidence, status, err)
		}
	}
	storeIdentificationMapping(ctx, "run", "matched", now, identificationCacheTTL)
	storeIdentificationMapping(ctx, "run", "N/A", now.Add(time.Minute), identificationMissTTL)
	u := &VehicleLocationUpdate{VehicleIdentifier: "bus", Timeframe: "day"}
	event := &VehicleUpdateEvent{VehicleLocationUpdate: u, RecordedAt: now}
	info := map[string]string{"LinkedDataset": "schedule"}
	key := gtfsJourneyOwnershipKey("schedule", "bus", "day")
	storeGTFSJourneyOwnership(ctx, event, info, "matched")
	if redis.Exists(key) {
		t.Fatal("prediction-only event claimed GPS")
	}
	u.Location = ctdf.Location{Type: "Point", Coordinates: []float64{1, 51}}
	storeGTFSJourneyOwnership(ctx, event, info, "matched")
	if _, status, err := touchMapping(ctx, "run", now.Add(time.Second), key, ""); err != nil || status != "owned" {
		t.Fatal(status, err)
	}
	redis.FastForward(gtfsJourneyOwnershipTTL)
	if id, status, err := touchMapping(ctx, "run", now.Add(2*time.Second), key, ""); err != nil || status != "updated" || id != "matched" {
		t.Fatal(id, status, err)
	}
}

func TestTripDelayAndPositionEvidence(t *testing.T) {
	date := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	clock := time.Date(0, 1, 1, 23, 55, 0, 0, time.UTC)
	j := &ctdf.Journey{DepartureTimezone: "UTC", Calls: []ctdf.JourneyCall{{StopRef: "A", Start: true, Departure: clock}, {StopRef: "B", End: true, Arrival: clock.Add(10 * time.Minute)}}}
	now := date.Add(24 * time.Hour)
	zero := int32(0)
	if !hasRealtimeUpdateData(&VehicleLocationUpdate{TripDelaySeconds: &zero}) {
		t.Fatal("explicit zero delay discarded")
	}
	for _, delay := range []time.Duration{0, 2 * time.Minute} {
		stops := tripDelayForecast(j, date, now, delay)
		b := stops[ctdf.RealtimeJourneyStopKey("B", 1)]
		if len(stops) != 1 || b == nil || !b.ArrivalTime.Equal(now.Add(5*time.Minute+delay)) || b.TimeType != ctdf.RealtimeJourneyStopTimeEstimatedFuture {
			t.Fatalf("wrong forecast %+v", stops)
		}
	}
	pos := journeyPositionMatch{LegProgress: 0.5}
	onTime, ok := schedulePenalty(j, date, now, pos)
	late, timed := schedulePenalty(j, date, now.Add(30*time.Minute), pos)
	if !ok || !timed || !plausibleRun(j, date, now) || plausibleRun(j, date, now.Add(2*time.Hour)) || onTime != 0 || late < locationCandidateMarginMetres {
		t.Fatal("overnight position score")
	}
}

func touchExistingIdentificationMapping(ctx context.Context, localID string, recordedAt time.Time) (string, bool, error) {
	id, status, err := touchMapping(ctx, localID, recordedAt, "", "")
	return id, status != "" && status != "missing", err
}

func touchMapping(ctx context.Context, localID string, recordedAt time.Time, ownershipKey, evidence string) (string, string, error) {
	m := identificationAdmission{id: localID, at: recordedAt, stream: "last_updated", evidence: evidence}
	return m.touch(ctx, ownershipKey)
}
func storeIdentificationMapping(ctx context.Context, localID string, journeyID string, recordedAt time.Time, ttl time.Duration) {
	storeIdentificationMappingWithExpiry(ctx, localID, journeyID, recordedAt, ttl, false, "")
}
func storeIdentificationMappingWithExpiry(ctx context.Context, localID string, journeyID string, recordedAt time.Time, ttl time.Duration, fixedExpiry bool, evidence string) {
	identificationAdmission{id: localID, at: recordedAt, stream: "last_updated"}.store(ctx, journeyID, ttl, fixedExpiry, evidence)
}

func TestGTFSAdmissionStreams(t *testing.T) {
	setupIdentificationTestRedis(t)
	now := time.Now()
	ctx := t.Context()
	for _, firstGPS := range []bool{true, false} {
		localID := "predictions-first"
		if firstGPS {
			localID = "gps-first"
		}
		info := map[string]string{"RouteID": "A", "DirectionID": "0", "TripStartDate": "20261215"}
		event := &VehicleUpdateEvent{SourceType: "GTFS-RT", LocalID: localID, RecordedAt: now}
		gps := &VehicleLocationUpdate{Location: ctdf.Location{Type: "Point", Coordinates: []float64{1, 51}}}
		pred := &VehicleLocationUpdate{StopUpdates: []VehicleLocationEventStopUpdate{{StopID: "A", ArrivalTime: now}}}
		event.VehicleLocationUpdate = pred
		if firstGPS {
			event.VehicleLocationUpdate = gps
		}
		first := admissionFor(event, info)
		first.store(ctx, "journey", identificationCacheTTL, false, "")
		if firstGPS {
			event.VehicleLocationUpdate = pred
		} else {
			event.VehicleLocationUpdate = gps
		}
		second := admissionFor(event, info)
		if id, status, err := second.touch(ctx, ""); err != nil || id != "journey" || status != "updated" {
			t.Fatal(localID, id, status, err)
		}
		for _, m := range []identificationAdmission{first, second} {
			if _, status, err := m.touch(ctx, ""); err != nil || status != "stale" {
				t.Fatal("accepted duplicate", status, err)
			}
		}
	}
}

func TestGTFSAlternatingRegions(t *testing.T) {
	setupIdentificationTestRedis(t)
	ctx := t.Context()
	now := time.Now()
	event := &VehicleUpdateEvent{SourceType: "GTFS-RT", LocalID: "same-trip", RecordedAt: now, VehicleLocationUpdate: &VehicleLocationUpdate{}}
	mapping := func(route, direction, via string) identificationAdmission {
		event.RecordedAt = event.RecordedAt.Add(time.Second)
		event.VehicleLocationUpdate.StopUpdates = []VehicleLocationEventStopUpdate{{StopID: "A"}, {StopID: via, ArrivalTime: now}, {StopID: "C"}}
		return admissionFor(event, map[string]string{"RouteID": route, "DirectionID": direction, "TripStartDate": "20261215"})
	}
	for _, tc := range []struct{ route, direction, id string }{{"R", "0", "east"}, {"S", "0", "west"}, {"R", "1", "return"}} {
		m := mapping(tc.route, tc.direction, "B")
		if _, status, err := m.touch(ctx, ""); err != nil || status != "missing" {
			t.Fatal(tc, status, err)
		}
		m.store(ctx, tc.id, identificationCacheTTL, false, "")
	}
	east := mapping("R", "0", "B")
	if id, _, err := east.touch(ctx, ""); err != nil || id != "east" {
		t.Fatal(id, err)
	}
	for _, via := range []string{"B", "D", "B"} {
		m := mapping("loop", "0", via)
		if _, status, err := m.touch(ctx, ""); err != nil || status != "missing" {
			t.Fatal("stale stop match", status, err)
		}
		m.store(ctx, via, identificationCacheTTL, false, m.stops)
		repeat := mapping("loop", "0", via)
		if id, _, err := repeat.touch(ctx, ""); err != nil || id != via {
			t.Fatal(id, err)
		}
	}
	event.VehicleLocationUpdate.StopUpdates = nil
	gps := admissionFor(event, map[string]string{"TripStartDate": "20261215"})
	gps.store(ctx, "inferred", 2*time.Minute, true, "")
	direct := mapping("", "", "B")
	if _, status, err := direct.touch(ctx, ""); err != nil || status != "missing" {
		t.Fatal("inferred match suppressed prediction", status, err)
	}
}

func TestLocationMissingTimeCannotWinTie(t *testing.T) {
	late := locationJourneyCandidate{journeyID: "late", score: 10, penalty: 45, timed: true}
	other := locationJourneyCandidate{journeyID: "other", score: 10}
	if id := selectLocationCandidate([]locationJourneyCandidate{late, other}); id != "" {
		t.Fatal("untimed candidate won", id)
	}
	other.timed = true
	if id := selectLocationCandidate([]locationJourneyCandidate{late, other}); id != "other" {
		t.Fatal("lost timetable evidence", id)
	}
}

func TestGTFSUndatedRunThroughCache(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("Friday service in New York", func(mt *mtest.T) {
		setupIdentificationTestRedis(mt.T)
		old := database.Instance
		database.Instance = &database.MongoInstance{Database: mt.DB, Client: mt.Client}
		defer func() { database.Instance = old }()
		clock := time.Date(0, 1, 1, 23, 0, 0, 0, time.UTC)
		row := bson.D{
			{Key: "primaryidentifier", Value: "night"},
			{Key: "departuretimezone", Value: "America/New_York"},
			{Key: "datasource", Value: bson.M{"originalformat": "gtfs-schedule"}},
			{Key: "availability", Value: bson.M{"match": bson.A{bson.M{"type": "Date", "value": "2026-12-11"}}}},
			{Key: "calls", Value: bson.A{
				bson.M{"start": true, "stopref": "A", "departure": clock},
				bson.M{"end": true, "stopref": "B", "arrival": clock.Add(2 * time.Hour)},
			}},
		}
		info := map[string]string{"TripID": "night", "LinkedDataset": "regional"}
		consumer := &BatchConsumer{}
		for _, hour := range []int{4, 5} {
			mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+".journeys", mtest.FirstBatch, row))
			at := time.Date(2026, 12, 12, hour, 30, 0, 0, time.UTC)
			event := &VehicleUpdateEvent{SourceType: "GTFS-RT", LocalID: at.String(), RecordedAt: at, DataSource: &ctdf.DataSourceReference{DatasetID: "feed"},
				VehicleLocationUpdate: &VehicleLocationUpdate{Timeframe: "2026-12-12", IdentifyingInformation: info}}
			for range 2 {
				event.VehicleLocationUpdate.Timeframe = "2026-12-12"
				got, status := consumer.identifyVehicle(event, event.SourceType, info)
				if got != "night" || event.VehicleLocationUpdate.Timeframe != "2026-12-11" {
					mt.Fatalf("at %v got %q on %s (%v)", at, got, event.VehicleLocationUpdate.Timeframe, status)
				}
				event.RecordedAt = event.RecordedAt.Add(time.Second)
			}
		}
		if calls := len(mt.GetAllStartedEvents()); calls != 2 {
			mt.Fatalf("got %d database reads", calls)
		}
	})
}

func TestOwnershipUsesObservationTimeThroughBacklog(t *testing.T) {
	setupIdentificationTestRedis(t)
	ctx := t.Context()
	at := time.Now().Add(-4 * time.Minute)
	info := map[string]string{"LinkedDataset": "schedule"}
	event := &VehicleUpdateEvent{RecordedAt: at, VehicleLocationUpdate: &VehicleLocationUpdate{VehicleIdentifier: "bus", Timeframe: "2026-12-15", Location: ctdf.Location{Type: "Point", Coordinates: []float64{1, 51}}}}
	storeGTFSJourneyOwnership(ctx, event, info, "same")
	event.RecordedAt = at.Add(-time.Minute)
	storeGTFSJourneyOwnership(ctx, event, info, "older")
	storeIdentificationMapping(ctx, "siri", "same", at, identificationCacheTTL)
	key := gtfsJourneyOwnershipKey("schedule", "bus", "2026-12-15")
	for _, tc := range []struct {
		age    time.Duration
		status string
	}{{time.Minute, "owned"}, {3 * time.Minute, "updated"}} {
		event.RecordedAt = at.Add(tc.age)
		if (&BatchConsumer{}).gtfsOwnsJourney(event, info, "same") != (tc.status == "owned") {
			t.Fatal("fresh lookup", tc)
		}
		if _, status, err := touchMapping(ctx, "siri", event.RecordedAt, key, ""); err != nil || status != tc.status {
			t.Fatal("cached lookup", tc, status, err)
		}
	}
}

func TestMissRetriesFirstPositionButNotRoutineMovement(t *testing.T) {
	server := setupIdentificationTestRedis(t)
	ctx := t.Context()
	at := time.Now()
	storeIdentificationMappingWithExpiry(ctx, "id", "N/A", at, identificationMissTTL, false, "")
	if _, status, err := touchMapping(ctx, "id", at.Add(time.Second), "", "gps"); err != nil || status != "missing" {
		t.Fatal(status, err)
	}
	storeIdentificationMappingWithExpiry(ctx, "id", "N/A", at.Add(time.Second), identificationMissTTL, false, "gps")
	for _, lon := range []float64{1, 1.1, 1.2} {
		e := identificationEvidence(&VehicleLocationUpdate{Location: ctdf.Location{Type: "Point", Coordinates: []float64{lon, 51}}})
		if _, status, err := touchMapping(ctx, "id", at.Add(time.Minute), "", e); err != nil || status != "suppressed" {
			t.Fatal(status, err)
		}
	}
	server.FastForward(identificationMissTTL)
	if _, status, err := touchMapping(ctx, "id", at.Add(identificationMissTTL), "", "gps"); err != nil || status != "missing" {
		t.Fatal(status, err)
	}
}
