package vehicletracker

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/redis_client"
)

func TestVehicleHistoryMessagePackMigration(t *testing.T) {
	if addr := os.Getenv("TRAVIGO_TEST_REAL_REDIS_HISTORY"); addr != "" {
		old := redis_client.Client
		client := redis.NewClient(&redis.Options{Addr: addr})
		redis_client.Client = client
		t.Cleanup(func() {
			_ = client.Close()
			redis_client.Client = old
		})
	} else {
		setupIdentificationTestRedis(t)
	}

	ctx := context.Background()
	event := &VehicleUpdateEvent{VehicleLocationUpdate: &VehicleLocationUpdate{VehicleIdentifier: t.Name(),
		IdentifyingInformation: map[string]string{"LinkedDataset": "cache-wire-test"}}}
	key := vehicleHistoryKey(event)
	t.Cleanup(func() { _ = redis_client.Client.Del(ctx, key).Err() })
	setRaw := func(value string) {
		t.Helper()
		if err := redis_client.Client.Set(ctx, key, value, vehicleHistoryTTL).Err(); err != nil {
			t.Fatal(err)
		}
	}
	raw := func() []byte {
		t.Helper()
		value, err := redis_client.Client.Get(ctx, key).Bytes()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	at := time.Date(2026, 12, 16, 20, 44, 3, 0, time.UTC)
	legacy := `{"journey_id":"legacy","recorded_at":"2026-12-16T21:44:03+01:00"}`
	setRaw(legacy)
	storeVehicleJourneyHistoryWithFormat(ctx, key, at, "stale", 1, "", true)
	if string(raw()) != legacy {
		t.Fatal("same-time binary write replaced a legacy offset timestamp")
	}
	newer := at.Add(time.Nanosecond)
	storeVehicleJourneyHistory(ctx, key, newer, "new binary", 0.5, "a\x00b")
	binary := raw()
	if !bytes.HasPrefix(binary, []byte(vehicleHistoryVersion)) {
		t.Fatal("expected a MessagePack value")
	}
	got := loadVehicleJourneyHistory(ctx, event)
	if got == nil || got.JourneyID != "new binary" || !got.RecordedAt.Equal(newer) || got.Progress != 0.5 || got.Block != "a\x00b" {
		t.Fatalf("binary value changed: %#v", got)
	}
	storeVehicleJourneyHistoryWithFormat(ctx, key, at, "older JSON", 0, "", false)
	if !bytes.Equal(raw(), binary) {
		t.Fatal("rollback writer replaced newer binary history")
	}
	storeVehicleJourneyHistoryWithFormat(ctx, key, newer.Add(time.Nanosecond), "later JSON", 0, "", false)
	if v := raw(); !bytes.HasPrefix(v, []byte("{")) || !bytes.Contains(v, []byte("later JSON")) {
		t.Fatalf("rollback writer did not store JSON: %q", v)
	}
	if ttl := redis_client.Client.TTL(ctx, key).Val(); ttl < vehicleHistoryTTL-time.Second || ttl > vehicleHistoryTTL {
		t.Fatalf("unexpected expiry: %s", ttl)
	}
	setRaw("TVVH\x02other-format")
	storeVehicleJourneyHistoryWithFormat(ctx, key, at.Add(time.Hour), "must not erase future version", 0, "", false)
	if string(raw()) != "TVVH\x02other-format" || loadVehicleJourneyHistory(ctx, event) != nil {
		t.Fatal("future version was overwritten or accepted")
	}
}

func TestVehicleHistoryMessagePackInvalidValues(t *testing.T) {
	h := vehicleJourneyHistory{JourneyID: "test", RecordedAt: time.Now().UTC(), Progress: math.NaN()}
	if _, err := encodeVehicleHistory(h); err == nil {
		t.Fatal("NaN accepted")
	}
	for _, raw := range []string{"TVVH", "TVVH\x01", "TVVH\x012026-12-16T20:44:03Z\n", "TVVH\x01invalid\n"} {
		if err := decodeVehicleHistory([]byte(raw), &h); err == nil {
			t.Fatalf("accepted malformed binary %q", raw)
		}
	}
}

func storeVehicleJourneyHistoryWithFormat(ctx context.Context, key string, at time.Time, id string, progress float64, block string, binary bool) {
	if binary {
		storeVehicleJourneyHistory(ctx, key, at, id, progress, block)
		return
	}
	raw, err := json.Marshal(vehicleJourneyHistory{JourneyID: id, Progress: progress, Block: block, RecordedAt: at.UTC()})
	if err != nil {
		panic(err)
	}
	saveHistoryValue(ctx, key, at, raw)
}

func TestLargeVehicleHistoryRemainsBinary(t *testing.T) {
	h := vehicleJourneyHistory{RecordedAt: time.Now().UTC(), Block: strings.Repeat("x", 1<<20), JourneyID: "invalid\xff"}
	b, e := encodeVehicleHistory(h)
	if e != nil || !bytes.HasPrefix(b, []byte(vehicleHistoryVersion)) {
		t.Fatalf("encode: %v", e)
	}
	var x vehicleJourneyHistory
	if e = decodeVehicleHistory(b, &x); e != nil || x.Block != h.Block || x.JourneyID != "invalid�" {
		t.Fatalf("decode: %v", e)
	}
}
