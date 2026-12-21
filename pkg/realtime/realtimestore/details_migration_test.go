package realtimestore

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/redis_client"
)

func setupDetailsMigrationRedis(t *testing.T) {
	t.Helper()
	binary := os.Getenv("TRAVIGO_TEST_REDIS_SERVER")
	if binary == "" {
		setupMemoryTestRedis(t)
		return
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	cmd := exec.Command(binary, "--bind", "127.0.0.1", "--port", strconv.Itoa(port), "--save", "", "--appendonly", "no", "--dir", t.TempDir())
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	for deadline := time.Now().Add(5 * time.Second); ; {
		conn, err := net.DialTimeout("tcp4", address, 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("isolated Redis did not start: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	previous := redis_client.Client
	client := redis.NewClient(&redis.Options{Addr: address})
	redis_client.Client = client
	t.Cleanup(func() {
		redis_client.Client = previous
		_ = client.Close()
	})
}

func migrationDetailsFixture(id string, now time.Time) *ctdf.RealtimeJourney {
	service := &ctdf.Service{PrimaryIdentifier: "bus-service", TransportType: ctdf.TransportTypeBus}
	departure := time.Date(0, 1, 1, 23, 58, 0, 0, time.UTC)
	return &ctdf.RealtimeJourney{
		PrimaryIdentifier: id, ActivelyTracked: true, ModificationDateTime: now, CreationDateTime: now.Add(-time.Minute),
		TimeoutDurationMinutes: 37, VehicleRegistration: "AB12CDE", Service: service, JourneyRunDate: now.Truncate(24 * time.Hour),
		OtherIdentifiers: map[string]string{"codec-test": id},
		Journey: &ctdf.Journey{PrimaryIdentifier: "scheduled-bus", ModificationDateTime: now.Add(-time.Hour), Service: service,
			ServiceRef: service.PrimaryIdentifier, DepartureTimezone: "Europe/London",
			Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{OriginStopRef: "start", DestinationStopRef: "end",
				OriginDepartureTime: departure, DestinationArrivalTime: departure.Add(6 * time.Minute)}),
		},
		Stops: map[string]*ctdf.RealtimeJourneyStops{"end": {StopRef: "end", JourneyStopIndex: 1, Platform: "A", ArrivalTime: now.Add(time.Minute)}},
	}
}

func TestRealtimeDetailsMixedMigrationPreservesCASAndTTL(t *testing.T) {
	setupDetailsMigrationRedis(t)
	ctx := t.Context()
	client := redis_client.Client
	now := time.Now().UTC().Truncate(time.Millisecond)
	run := migrationDetailsFixture("mixed-upgrade", now)
	key := realtimeJourneyDetailsKey(run.PrimaryIdentifier)
	save := func(snapshot *RealtimeJourneySnapshot, schedule *TrackerSchedule) {
		t.Helper()
		if err := SaveVehicleTrackerSnapshot(ctx, snapshot, schedule); err != nil {
			t.Fatal(err)
		}
	}
	find := func(id string, schedule *TrackerSchedule) *RealtimeJourneySnapshot {
		t.Helper()
		snapshot, err := FindForVehicleTrackerUpdate(ctx, id, schedule)
		if err != nil || snapshot.Journey == nil {
			t.Fatalf("read snapshot %q: %+v, %v", id, snapshot, err)
		}
		return snapshot
	}
	rawValue := func(key string) []byte {
		t.Helper()
		raw, err := client.Get(ctx, key).Bytes()
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	// Both historic CTDF JSON and present compact JSON remain readable.
	legacy := migrationDetailsFixture("mixed-full-legacy", now)
	if raw, err := json.Marshal(legacy); err != nil {
		t.Fatal(err)
	} else if err := client.Set(ctx, realtimeJourneyDetailsKey(legacy.PrimaryIdentifier), raw, time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	prepared, err := json.Marshal(storedJourneyFromCTDF(run.Journey, ""))
	if err != nil {
		t.Fatal(err)
	}
	compact, err := json.Marshal(storedTrackerSnapshot{storedRealtimeJourney: storedRealtimeJourneyWithoutSchedule(run), Timetable: prepared})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Set(ctx, key, compact, 37*time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	if err := SaveRealtimeJourneyMappings(ctx, run); err != nil {
		t.Fatal(err)
	}
	jsonRaw := rawValue(key)
	if !json.Valid(jsonRaw) || isMsgpDetails(jsonRaw) {
		t.Fatal("legacy fixture did not leave compact JSON")
	}
	binarySchedule := PrepareTrackerSchedule(run.Journey)
	if len(binarySchedule.encodedMsgp) == 0 || binarySchedule.EncodedSize() != cap(binarySchedule.encodedMsgp) {
		t.Fatal("eligible prepared bus timetable is missing its counted binary form")
	}
	jsonSchedule := &TrackerSchedule{timetable: run.Journey} // Older/non-prepared reader fixture.
	if len(jsonSchedule.encodedMsgp) != 0 {
		t.Fatal("off mode prepared a binary writer")
	}
	staleJSON := find(run.PrimaryIdentifier, jsonSchedule)
	snapshot := find(run.PrimaryIdentifier, binarySchedule)
	if !bytes.Equal(snapshot.raw, jsonRaw) || &snapshot.previous.Journey.Calls[0] != &run.Journey.Calls[0] {
		t.Fatal("upgrade lost original JSON CAS bytes or matching timetable reuse")
	}
	snapshot.Journey.NextStopRef = "end"
	gps := ctdf.Location{Type: "Point", Coordinates: []float64{0.12, 52.21}}
	if err := snapshot.SetLocation(gps, 10, now); err != nil {
		t.Fatal(err)
	}
	save(snapshot, binarySchedule)
	binaryRaw := rawValue(key)
	if !isMsgpDetails(binaryRaw) || json.Valid(binaryRaw) {
		t.Fatal("default write did not produce a binary snapshot")
	}
	if err := staleJSON.SetLocation(gps, 99, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := SaveVehicleTrackerSnapshot(ctx, staleJSON, jsonSchedule); !errors.Is(err, ErrRealtimeJourneyConflict) {
		t.Fatalf("old JSON CAS did not lose to binary successor: %v", err)
	}
	locKey := realtimeJourneyLocationKey(run.PrimaryIdentifier)
	var loc storedVehicleLocation
	if err := unmarshalCacheLocation(rawValue(locKey), &loc); err != nil || loc.Bearing != 10 || !bytes.Equal(rawValue(key), binaryRaw) {
		t.Fatalf("stale CAS touched details or the location sidecar: %+v %v", loc, err)
	}
	if _, err := client.ZScore(ctx, realtimeJourneyLocationGeoIndexKey(), run.PrimaryIdentifier).Result(); err != nil {
		t.Fatalf("GEO index entry missing: %v", err)
	}
	if mapped, err := GetRealtimeJourneyMappingFromRedis(ctx, "codec-test", run.PrimaryIdentifier); err != nil || mapped != run.PrimaryIdentifier {
		t.Fatalf("mapping changed on migration: %q %v", mapped, err)
	}

	// The existing normal and batched consumers can read mixed historic/current values.
	lookup, err := FindByIdentifier(ctx, run.PrimaryIdentifier)
	if err != nil || lookup.NextStopRef != "end" || lookup.VehicleBearing != 10 || lookup.Stops["end"].Platform != "A" {
		t.Fatalf("normal lookup lost binary journey/overlay fields: %+v %v", lookup, err)
	}
	mixed, err := findStoredRealtimeJourneys(ctx, []string{legacy.PrimaryIdentifier, run.PrimaryIdentifier})
	if err != nil || len(mixed) != 2 || mixed[0].PrimaryIdentifier != legacy.PrimaryIdentifier || mixed[1].NextStopRef != "end" {
		t.Fatalf("mixed batched lookup: %+v %v", mixed, err)
	}
	coverage, err := TrackerCoverage(ctx, []string{legacy.PrimaryIdentifier, run.PrimaryIdentifier})
	if err != nil || len(coverage) != 2 || coverage[run.PrimaryIdentifier].VehicleLocationObservedAt == nil {
		t.Fatalf("mixed coverage error: %+v %v", coverage, err)
	}

	if err := client.PExpire(ctx, key, 43*time.Second).Err(); err != nil {
		t.Fatal(err)
	}
	if err := UpdateLocation(ctx, run.PrimaryIdentifier, gps, 20, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if ttl := client.PTTL(ctx, locKey).Val(); ttl > 37*time.Minute || ttl < 37*time.Minute-2*time.Second {
		t.Fatalf("GPS-only overlay used default/remaining TTL instead of configured 37m: %s", ttl)
	}
	if ttl := client.PTTL(ctx, key).Val(); ttl > 43*time.Second || ttl < 41*time.Second {
		t.Fatalf("GPS-only write refreshed details expiry: %s", ttl)
	}

	// Enrichment is a partial update; it must fence the raw binary and not
	// change the saved timetable or the original (shortened) details TTL.
	staleBinary := find(run.PrimaryIdentifier, binarySchedule)
	if pending, err := VehicleEnrichmentPending(ctx, run.PrimaryIdentifier, run.CreationDateTime, run.VehicleRegistration); err != nil || !pending {
		t.Fatalf("binary bus pending: %v %v", pending, err)
	}
	if pending, err := VehicleEnrichmentPending(ctx, run.PrimaryIdentifier, run.CreationDateTime.Add(time.Second), run.VehicleRegistration); err != nil || pending {
		t.Fatalf("binary enrichment accepted a different creation version: %v %v", pending, err)
	}
	details := ctdf.JourneyDetailedBus{RegistrationNumber: run.VehicleRegistration, VehicleMake: "Volvo"}
	if err := UpdateBusDetails(ctx, run.PrimaryIdentifier, run.CreationDateTime, details); err != nil {
		t.Fatal(err)
	}
	updated := rawValue(key)
	_, rawTimetable, err := decodeMsgpDetails(updated)
	if err != nil || !bytes.Equal(rawTimetable, binarySchedule.encodedMsgp) {
		t.Fatalf("partial update did not preserve binary timetable: %v", err)
	}
	if ttl := client.PTTL(ctx, key).Val(); ttl > 43*time.Second || ttl < 41*time.Second {
		t.Fatalf("binary enrichment updated Redis TTL: %s", ttl)
	}
	if pending, err := VehicleEnrichmentPending(ctx, run.PrimaryIdentifier, run.CreationDateTime, run.VehicleRegistration); err != nil || pending {
		t.Fatalf("binary bus enrichment wasn't visible: %v %v", pending, err)
	}
	if err := SaveVehicleTrackerSnapshot(ctx, staleBinary, binarySchedule); !errors.Is(err, ErrRealtimeJourneyConflict) {
		t.Fatalf("stale binary tracker overwrote enrichment: %v", err)
	}

	// Simulate a compatible rollback build that writes compact JSON.
	rollback := find(run.PrimaryIdentifier, jsonSchedule)
	if !bytes.Equal(rollback.raw, updated) || rollback.Journey.DetailedMotorvehicleInformation.VehicleMake != "Volvo" ||
		rollback.Journey.VehicleBearing != 20 {
		t.Fatalf("compatible reader could not read previous binary details: %+v", rollback.Journey)
	}
	sameBeforeRollback := find(run.PrimaryIdentifier, binarySchedule)
	legacyReplacement, err := json.Marshal(storedRealtimeJourneyFromCTDF(rollback.Journey))
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Set(ctx, key, legacyReplacement, redis.KeepTTL).Err(); err != nil {
		t.Fatal(err)
	}
	if data := rawValue(key); !json.Valid(data) || isMsgpDetails(data) {
		t.Fatalf("legacy replacement was not valid JSON")
	}
	if err := SaveVehicleTrackerSnapshot(ctx, sameBeforeRollback, binarySchedule); !errors.Is(err, ErrRealtimeJourneyConflict) {
		t.Fatalf("semantically identical JSON replacement failed to fence the old exact binary value: %v", err)
	}
}

func TestRealtimeDetailsBinaryTimetableRevisionAndAllTransportModes(t *testing.T) {
	setupDetailsMigrationRedis(t)
	ctx := t.Context()
	now := time.Now().UTC()
	run := migrationDetailsFixture("binary-revision", now)
	original := PrepareTrackerSchedule(run.Journey)
	if len(original.encodedMsgp) == 0 {
		t.Fatal("expected binary timetable")
	}
	snapshot, err := FindForTrackerUpdate(ctx, run.PrimaryIdentifier)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Journey = run
	if err := SaveVehicleTrackerSnapshot(ctx, snapshot, original); err != nil {
		t.Fatal(err)
	}
	// Decode an older stored timetable even if the current scheduled path changed.
	updated := *run.Journey
	updated.ModificationDateTime = updated.ModificationDateTime.Add(time.Minute)
	updated.Calls = append([]ctdf.JourneyCall(nil), run.Journey.Calls...)
	updated.Calls[0].Departure = updated.Calls[0].Departure.Add(time.Minute)
	next := PrepareTrackerSchedule(&updated)
	previous, err := FindForVehicleTrackerUpdate(ctx, run.PrimaryIdentifier, next)
	if err != nil || !previous.previous.Journey.Calls[0].Departure.Equal(run.Journey.Calls[0].Departure) {
		t.Fatalf("mismatched revision replaced old timetable during read: %+v %v", previous, err)
	}
	previous.Journey.Journey = &updated
	if err := SaveVehicleTrackerSnapshot(ctx, previous, next); err != nil {
		t.Fatal(err)
	}
	current, err := FindForVehicleTrackerUpdate(ctx, run.PrimaryIdentifier, next)
	if err != nil || &current.previous.Journey.Calls[0] != &updated.Calls[0] {
		t.Fatalf("matching revised binary timetable not reused: %+v %v", current, err)
	}
	for _, tc := range []struct {
		name      string
		transport ctdf.TransportType
		dynamic   bool
	}{
		{"rail", ctdf.TransportTypeRail, false},
		{"unknown", ctdf.TransportTypeUnknown, false},
		{"synthetic", ctdf.TransportTypeBus, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := migrationDetailsFixture(tc.name, now)
			run.Service.TransportType = tc.transport
			if tc.dynamic {
				run.Journey.PrimaryIdentifier = run.PrimaryIdentifier
			}
			snapshot, err := FindForTrackerUpdate(t.Context(), run.PrimaryIdentifier)
			if err != nil {
				t.Fatal(err)
			}
			snapshot.Journey = run
			if err := SaveVehicleTrackerSnapshot(t.Context(), snapshot, PrepareTrackerSchedule(run.Journey)); err != nil {
				t.Fatal(err)
			}
			raw, err := redis_client.Client.Get(t.Context(), realtimeJourneyDetailsKey(tc.name)).Bytes()
			if err != nil || !isMsgpDetails(raw) {
				t.Fatalf("default write did not use binary: %v", err)
			}
		})
	}
}

func TestHistoricalInlineRailRewritesPreserveScheduleAndFormation(t *testing.T) {
	setupDetailsMigrationRedis(t)
	for _, mode := range []string{"tracker", "merge", "enrichment"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			run := migrationDetailsFixture(t.Name(), time.Now().UTC().Truncate(time.Millisecond))
			st := storedRealtimeJourneyFromCTDF(run)
			st.DetailedRail = &ctdf.JourneyDetailedRail{Trains: []ctdf.RailTrain{{ID: "unit42", Carriages: []ctdf.RailCarriage{{ID: "A"}}}}, Seating: []ctdf.JourneyDetailedRailSeating{}}
			raw, err := json.Marshal(st)
			if err != nil {
				t.Fatal(err)
			}
			key := realtimeJourneyDetailsKey(run.PrimaryIdentifier)
			if err = redis_client.Client.Set(ctx, key, raw, time.Minute).Err(); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "enrichment":
				err = UpdateBusDetails(ctx, run.PrimaryIdentifier, run.CreationDateTime, ctdf.JourneyDetailedBus{RegistrationNumber: run.VehicleRegistration, VehicleMake: "Volvo"})
			case "tracker":
				var s *RealtimeJourneySnapshot
				schedule := PrepareTrackerSchedule(run.Journey)
				s, err = FindForVehicleTrackerUpdate(ctx, run.PrimaryIdentifier, schedule)
				if err == nil {
					s.Journey.NextStopRef = "end"
					err = SaveVehicleTrackerSnapshot(ctx, s, schedule)
				}
			case "merge":
				var s *RealtimeJourneySnapshot
				s, err = FindForMergeUpdate(ctx, run.PrimaryIdentifier)
				if err == nil {
					s.Journey.NextStopRef = "end"
					err = SaveRealtimeJourneyMerged(ctx, s)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if mode == "enrichment" {
				if ttl := redis_client.Client.PTTL(ctx, key).Val(); ttl <= 55*time.Second || ttl > time.Minute {
					t.Fatalf("TTL changed: %v", ttl)
				}
			}
			raw, err = redis_client.Client.Get(ctx, key).Bytes()
			if err != nil || !bytes.HasPrefix(raw, []byte(msgpRailDetailsHeader)) {
				t.Fatalf("not v2: %v", err)
			}
			got, tt, err := decodeMsgpDetails(raw)
			if err != nil {
				t.Fatal(err)
			}
			if err := readSnapshotTimetable(got, tt); err != nil {
				t.Fatal(err)
			}
			if mode == "enrichment" && (got.DetailedBus == nil || got.DetailedBus.VehicleMake != "Volvo") {
				t.Fatal("missing bus enrichment")
			}
			if got.Journey == nil || len(got.Journey.Calls) != len(st.Journey.Calls) || got.DetailedRail == nil || len(got.DetailedRail.Trains) != 1 || got.DetailedRail.Trains[0].ID != "unit42" || got.DetailedRail.Trains[0].Carriages[0].ID != "A" || got.DetailedRail.Seating == nil {
				t.Fatalf("lost schedule or rail: %+v", got)
			}
		})
	}
}

func TestBusEnrichmentDoesNotOverwriteUnknownHistoricalField(t *testing.T) {
	setupDetailsMigrationRedis(t)
	ctx := t.Context()
	now := time.Now().UTC()
	run := migrationDetailsFixture("unknown-field", now)
	key := realtimeJourneyDetailsKey(run.PrimaryIdentifier)
	raw, err := json.Marshal(storedRealtimeJourneyFromCTDF(run))
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw[:len(raw)-1], []byte(`,"future":{"keep":true}}`)...)
	if err = redis_client.Client.Set(ctx, key, raw, time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	if err = UpdateBusDetails(ctx, run.PrimaryIdentifier, run.CreationDateTime, ctdf.JourneyDetailedBus{RegistrationNumber: run.VehicleRegistration}); err == nil {
		t.Fatal("unknown extension silently dropped")
	}
	got, err := redis_client.Client.Get(ctx, key).Bytes()
	if err != nil || !bytes.Equal(got, raw) {
		t.Fatal("invalid rewrite mutated previous record", err)
	}
}
