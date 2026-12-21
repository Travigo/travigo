package realtimestore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/redis_client"
)

func TestStandaloneMessagePackCodecParity(t *testing.T) {
	var rail ctdf.JourneyDetailedRail
	fillDetailsTestValue(reflect.ValueOf(&rail).Elem())
	now := detailsTestClock
	alloc := storedRailAllocation{JourneyDetailedRail: rail, Enriched: true, ObservedAt: &now, ObservedAtUnixMillis: now.UnixMilli(), ReceivedAtOrder: "worker-14", ReceivedAtUnixMillis: now.Add(time.Second).UnixMilli(), ProviderObservedAtWatermarkUnixMillis: now.UnixMilli()}
	loc := storedVehicleLocation{Location: ctdf.Location{Type: "Point", Coordinates: []float64{0, 1}}, ObservedAt: now, Bearing: 0, Position: &RailObservation{ObservedAt: now, Source: "rail feed", Confidence: "matched", SignallingArea: "A", BerthID: "1234"}}
	check := func(want, got any, raw []byte, err error, parse func([]byte) error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if err = parse(raw); err != nil {
			t.Fatal(err)
		}
		a, _ := json.Marshal(want)
		b, _ := json.Marshal(got)
		if !bytes.Equal(a, b) {
			t.Fatalf("unmatched %T: %s vs %s", want, a, b)
		}
		if err = parse(a); err != nil {
			t.Fatalf("legacy JSON unreadable: %v", err)
		}
	}
	var decodedRail ctdf.JourneyDetailedRail
	b, e := marshalLoading(rail)
	if !bytes.HasPrefix(b, []byte(loadingMessagePackFamily)) {
		t.Fatal("loading writer did not encode MessagePack")
	}
	check(rail, &decodedRail, b, e, func(b []byte) error { return unmarshalLoading(b, &decodedRail) })
	var decodedAlloc storedRailAllocation
	b, e = marshalCacheAllocation(alloc)
	check(alloc, &decodedAlloc, b, e, func(b []byte) error { return unmarshalCacheAllocation(b, &decodedAlloc) })
	var decodedLoc storedVehicleLocation
	b, e = marshalCacheLocation(loc)
	check(loc, &decodedLoc, b, e, func(b []byte) error { return unmarshalCacheLocation(b, &decodedLoc) })
}

// Run against a fresh, isolated Redis server with persistence turned off.
func TestStandaloneMessagePackRealRedis(t *testing.T) {
	addr := os.Getenv("TRAVIGO_CACHE_TEST_REDIS")
	if !strings.HasPrefix(addr, "127.0.0.1:") {
		t.Skip("set TRAVIGO_CACHE_TEST_REDIS to an isolated loopback Redis")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	client := redis.NewClient(&redis.Options{Addr: addr})
	defer client.Close()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	prev := redis_client.Client
	redis_client.Client = client
	defer func() { redis_client.Client = prev }()
	id := fmt.Sprintf("msgp-test-%d", time.Now().UnixNano())
	defer client.ZRem(context.Background(), realtimeJourneyLocationGeoIndexKey(), id)
	defer client.Del(context.Background(), realtimeJourneyDetailsKey(id), realtimeJourneyLocationKey(id), realtimeJourneyRailDetailedKey("allocation", id), realtimeJourneyRailDetailedKey("loading", id), realtimeJourneyRailAllocationWatermarkKey(id))
	point := ctdf.Location{Type: "Point", Coordinates: []float64{-.12, 52.1}}
	newer := ctdf.Location{Type: "Point", Coordinates: []float64{-.13, 52.2}}
	now := time.Now().UTC().Truncate(time.Millisecond)
	rail := ctdf.JourneyDetailedRail{Trains: []ctdf.RailTrain{{ID: "unit-ab", Carriages: []ctdf.RailCarriage{{ID: "A", Occupancy: 64, OccupancyObservedAt: now, OccupancyDataSourceID: "provider"}}}}}
	j := &ctdf.RealtimeJourney{PrimaryIdentifier: id, TimeoutDurationMinutes: 18, ModificationDateTime: now}
	raw := func(k string) []byte {
		v, err := client.Get(ctx, k).Bytes()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	lk := realtimeJourneyLocationKey(id)
	ak := realtimeJourneyRailDetailedKey("allocation", id)
	sk := realtimeJourneyRailDetailedKey("loading", id)
	// Seed values from a pre-upgrade deployment, using the old wire format.
	seedLegacy := func(key string, value any) {
		t.Helper()
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := client.Set(ctx, key, data, 18*time.Minute).Err(); err != nil {
			t.Fatal(err)
		}
	}
	seedLegacy(lk, storedVehicleLocation{Location: point, Position: &RailObservation{ObservedAt: now, Source: "TRUST"}})
	seedLegacy(ak, storedRailAllocation{JourneyDetailedRail: rail, Enriched: true, ObservedAt: &now,
		ObservedAtUnixMillis: now.UnixMilli(), ReceivedAtUnixMillis: now.UnixMilli(), ReceivedAtOrder: "1"})
	seedLegacy(sk, rail)
	if err := client.Set(ctx, realtimeJourneyRailAllocationWatermarkKey(id), now.UnixMilli(), 18*time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	if e := SaveRealtimeJourney(ctx, j); e != nil {
		t.Fatal(e)
	}
	details := raw(realtimeJourneyDetailsKey(id))
	if !bytes.HasPrefix(details, []byte(msgpDetailsHeader)) {
		t.Fatalf("not binary: %.5q", details)
	}
	val, _, e := decodeMsgpDetails(details)
	if e != nil || val.PrimaryIdentifier != id {
		t.Fatal(val, e)
	}
	if e := UpdateLocation(ctx, id, newer, 61, now.Add(-time.Second)); e != nil {
		t.Fatal(e)
	}
	if bytes.HasPrefix(raw(lk), []byte(locationMessagePackFamily)) {
		t.Fatal("older binary position replaced legacy JSON")
	}
	if e := UpdateLocation(ctx, id, newer, 61, now.Add(time.Second)); e != nil {
		t.Fatal(e)
	}
	if !bytes.HasPrefix(raw(lk), []byte(locationMessagePackFamily)) {
		t.Fatal("newer binary position not stored")
	}
	stale, err := FindForTrackerUpdate(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := FindForTrackerUpdate(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	fresh.Journey.NextStopRef = "fresh-marker"
	if err = fresh.SetLocation(point, 0, now); err != nil {
		t.Fatal(err)
	}
	if err = SaveRealtimeJourneySnapshot(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	if err = SaveRealtimeJourneySnapshot(ctx, stale); !errors.Is(err, ErrRealtimeJourneyConflict) {
		t.Fatalf("old binary CAS: %v", err)
	}
	if loc, bearing, e := GetLocation(ctx, id); e != nil || loc.Coordinates[0] != newer.Coordinates[0] || bearing != 61 {
		t.Fatal(loc, bearing, e)
	}

	if ttl, e := client.TTL(ctx, lk).Result(); e != nil || ttl <= 17*time.Minute || ttl > 18*time.Minute {
		t.Fatal(ttl, e)
	}
	if ok, e := UpdateRailDetailedAllocationAt(ctx, id, rail, now.Add(-time.Second), now, now.Add(time.Second), "2"); e != nil || ok {
		t.Fatal(ok, e)
	}
	if ok, e := UpdateRailDetailedAllocationAt(ctx, id, rail, now, now, now.Add(time.Second), "2,receipt\x00id"); e != nil || !ok {
		t.Fatal(ok, e)
	}
	if !bytes.HasPrefix(raw(ak), []byte(allocationMessagePackFamily)) {
		t.Fatal("new binary allocation not stored")
	}
	var gotAlloc storedRailAllocation
	if err := unmarshalCacheAllocation(raw(ak), &gotAlloc); err != nil || gotAlloc.ReceivedAtOrder != "2,receipt\x00id" {
		t.Fatalf("allocation order did not survive binary encoding: %q, %v", gotAlloc.ReceivedAtOrder, err)
	}
	if ok, err := UpdateRailDetailedAllocationAt(ctx, id, rail, now, now, now.Add(time.Second), "2"); err != nil || ok {
		t.Fatalf("shorter receipt order replaced binary allocation: %v, %v", ok, err)
	}
	longOrder := strings.Repeat("z", 65536)
	if ok, e := UpdateRailDetailedAllocationAt(ctx, id, rail, now, now, now.Add(time.Second), longOrder); e != nil || !ok {
		t.Fatalf("extended envelope write: %v %v", ok, e)
	}
	if data := raw(ak); data[4] != 2 {
		t.Fatal("expected extended allocation envelope")
	} else if e := unmarshalCacheAllocation(data, &gotAlloc); e != nil || gotAlloc.ReceivedAtOrder != longOrder {
		t.Fatalf("extended allocation read: %v", e)
	}
	if ok, e := UpdateRailDetailedAllocationAt(ctx, id, rail, now, now, now.Add(time.Second), "a"); e != nil || ok {
		t.Fatalf("stale write bypassed extended ordering: %v %v", ok, e)
	}
	if e := UpdateRailDetailedLoading(ctx, id, rail); e != nil {
		t.Fatal(e)
	}
	if !bytes.HasPrefix(raw(sk), []byte(loadingMessagePackFamily)) {
		t.Fatal("new binary loading not stored")
	}
	if e := UpdateLocation(ctx, id, point, 0, now); e != nil {
		t.Fatal(e)
	}
	if !bytes.HasPrefix(raw(lk), []byte(locationMessagePackFamily)) {
		t.Fatal("older update replaced binary location")
	}
	if ok, e := UpdateRailDetailedAllocationAt(ctx, id, rail, now.Add(-time.Second), now, now.Add(2*time.Second), "3"); e != nil || ok {
		t.Fatal(ok, e)
	}
	if loc, bearing, e := GetLocation(ctx, id); e != nil || loc.Coordinates[0] != newer.Coordinates[0] || bearing != 61 {
		t.Fatal(loc, bearing, e)
	}
	if pos, e := client.GeoPos(ctx, realtimeJourneyLocationGeoIndexKey(), id).Result(); e != nil || len(pos) != 1 || pos[0] == nil {
		t.Fatal(pos, e)
	}
	if merged, e := GetRailDetailed(ctx, id); e != nil || len(merged.Trains) != 1 || merged.Trains[0].Carriages[0].Occupancy != 64 {
		t.Fatal(merged, e)
	}
	if changed, e := ClearRailDetailedLoadingFormationSourceAt(ctx, id, "unit-ab", "provider", now.Add(-time.Second)); e != nil || changed {
		t.Fatal(changed, e)
	}
	if changed, e := ClearRailDetailedLoadingFormationSourceAt(ctx, id, "unit-ab", "provider", now.Add(time.Second)); e != nil || !changed {
		t.Fatal(changed, e)
	}

}

func TestMessagePackBeyondOldSizeLimits(t *testing.T) {
	big := strings.Repeat("G", 16<<20)
	st := &storedRealtimeJourney{PrimaryIdentifier: "oversized", Journey: &storedJourney{DestinationDisplay: big}, DetailedRail: &ctdf.JourneyDetailedRail{CateringDescription: "lots of stops"}}
	b, err := encodeFullDetails(st)
	if err != nil {
		t.Fatal(err)
	}
	got, tt, err := decodeMsgpDetails(b)
	if err != nil {
		t.Fatal(err)
	}
	if err := readSnapshotTimetable(got, tt); err != nil || got.Journey.DestinationDisplay != big {
		t.Fatalf("large timetable: %v", err)
	}
	loc := storedVehicleLocation{Position: &RailObservation{Source: big}}
	b, err = marshalCacheLocation(loc)
	if err != nil {
		t.Fatal(err)
	}
	var after storedVehicleLocation
	if !bytes.HasPrefix(b, []byte(locationMessagePackFamily)) {
		t.Fatal("location is not binary")
	}
	if err = unmarshalCacheLocation(b, &after); err != nil || after.Position.Source != big {
		t.Fatalf("large location: %v", err)
	}
}
