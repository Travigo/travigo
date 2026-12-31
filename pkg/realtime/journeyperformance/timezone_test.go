package journeyperformance

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestPerformanceZoneBoundsAndExpiry(t *testing.T) {
	cache := &performanceZoneCache{}
	now := time.Now()
	fallback := time.FixedZone("provider", -3600)
	load := func(name string) (*time.Location, error) {
		return time.FixedZone(name, 3600), nil
	}
	for i := range 2 * performanceZoneCapacity {
		name := fmt.Sprintf("zone-%d", i)
		if got := cache.get(name, fallback, now, load); got.String() != name {
			t.Fatalf("bad load: %s", got)
		}
	}
	if len(cache.entries) != performanceZoneCapacity || cache.entries["zone-0"].location != nil {
		t.Fatalf("zone cache capacity/eviction violated: %d entries", len(cache.entries))
	}
	var misses int
	bad := func(string) (*time.Location, error) {
		misses++
		return nil, errors.New("unknown zone")
	}
	if cache.get("bad", fallback, now, bad) != fallback || cache.get("bad", time.UTC, now, bad) != time.UTC ||
		misses != 2 || len(cache.entries) != performanceZoneCapacity || cache.entries["bad"].location != nil {
		t.Fatal("invalid zones must not be cached or replace caller fallback")
	}
	name := fmt.Sprintf("zone-%d", 2*performanceZoneCapacity-1)
	old := cache.get(name, fallback, now.Add(performanceZoneTTL-time.Nanosecond), load)
	load = func(name string) (*time.Location, error) { return time.FixedZone(name, 7200), nil }
	renewed := cache.get(name, fallback, now.Add(performanceZoneTTL), load)
	if old == renewed || len(cache.entries) != performanceZoneCapacity {
		t.Fatal("expired zone was not refreshed in place")
	}
	_, offset := now.In(renewed).Zone()
	if offset != 7200 {
		t.Fatalf("renewed zone retains previous offset: %d", offset)
	}
	if performanceLocation("", fallback) != fallback || performanceLocation("UTC", fallback) != time.UTC ||
		performanceLocation("Local", fallback) != time.Local {
		t.Fatal("blank, UTC or Local semantics changed")
	}
}

func TestPerformanceZoneConcurrentLoads(t *testing.T) {
	cache := &performanceZoneCache{}
	now := time.Now()
	load := func(name string) (*time.Location, error) { return time.FixedZone(name, 3600), nil }
	warm := cache.get("warm", time.UTC, now, load)
	started, release := make(chan struct{}), make(chan struct{})
	slow := make(chan *time.Location, 1)
	go func() {
		slow <- cache.get("slow", time.UTC, now, func(name string) (*time.Location, error) {
			close(started)
			<-release
			return load(name)
		})
	}()
	<-started
	fast := make(chan *time.Location, 1)
	go func() { fast <- cache.get("warm", time.UTC, now, load) }()
	select {
	case got := <-fast:
		close(release)
		if got != warm {
			t.Fatal("existing zone was unloaded during unrelated lookup")
		}
	case <-time.After(time.Second):
		close(release)
		t.Fatal("timezone loading holds a lock blocking existing entries")
	}
	<-slow

	var wg sync.WaitGroup
	var loads atomic.Int64
	const callers = 32
	ready := make(chan *time.Location, callers)
	for range callers {
		wg.Go(func() {
			ready <- cache.get("shared", time.UTC, now, func(name string) (*time.Location, error) {
				loads.Add(1)
				return load(name)
			})
		})
	}
	wg.Wait()
	close(ready)
	entry := cache.entries["shared"].location
	for got := range ready {
		if got != entry {
			t.Fatal("concurrent lookup did not reuse the published location")
		}
	}
	if loads.Load() < 1 {
		t.Fatal("test did not load its zone")
	}
}

func TestPerformanceStoreWritesServiceZoneExpiryAcrossDST(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	tests := []struct{ date, zone, want string }{
		{"2026-03-25", "Europe/Berlin", "2026-03-31T22:00:00Z"},
		{"2026-10-21", "Europe/Berlin", "2026-10-27T23:00:00Z"},
		{"2026-01-14", "Asia/Kolkata", "2026-01-20T18:30:00Z"},
		{"2026-01-14", "", "2026-01-21T00:00:00Z"},
		{"2026-01-14", "Invalid/Performance-Test", "2026-01-21T00:00:00Z"},
	}
	for _, tc := range tests {
		mt.Run(tc.date+"/"+tc.zone, func(mt *mtest.T) {
			previous := database.Instance
			database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
			mt.Cleanup(func() { database.Instance = previous })
			mt.AddMockResponses(mtest.CreateSuccessResponse(bson.E{Key: "n", Value: 1}, bson.E{Key: "nModified", Value: 1}))
			run := timezonePerformanceRun(tc.zone, tc.date, 8, 0, 9, 20)
			run.Journey.ScheduleAmendmentRef = "fixture" // test the stop write without terminal projection
			actual := run.JourneyRunDate.Midnight(time.UTC).Add(10 * time.Hour).In(time.FixedZone("provider", 30600))
			obs, ok := NewActualObservation(run, 1, EventArrival, actual, "fixture", "timezone", "confirmed", "", time.Time{}, actual)
			if !ok {
				mt.Fatal("invalid observation fixture")
			}
			writes := appendObservationWrites(nil, obs)
			if _, err := storeObservations(mt.Context(), writes, []observationAck{{end: len(writes)}}); err != nil {
				mt.Fatal(err)
			}
			event := mt.GetStartedEvent()
			if event == nil || event.CommandName != "update" {
				mt.Fatalf("did not write observation: %v", event)
			}
			updates, err := event.Command.Lookup("updates").Array().Values()
			if err != nil || len(updates) != 1 {
				mt.Fatalf("unexpected updates: %v, %v", updates, err)
			}
			if got := updates[0].Document().Lookup("u", "$set", "expiresat").Time().UTC().Format(time.RFC3339); got != tc.want {
				mt.Errorf("stored expiry %s; want %s", got, tc.want)
			}
		})
	}
}

func BenchmarkPerformanceTimezoneLookup(b *testing.B) {
	b.Run("uncached", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			loc, err := time.LoadLocation("Europe/Berlin")
			if err != nil || loc.String() != "Europe/Berlin" {
				b.Fatal("cannot load fixture timezone")
			}
		}
	})
	b.Run("cached", func(b *testing.B) {
		if loc := performanceLocation("Europe/Berlin", time.UTC); loc == time.UTC {
			b.Fatal("cannot load fixture timezone")
		}
		b.ReportAllocs()
		for b.Loop() {
			if performanceLocation("Europe/Berlin", time.UTC) == time.UTC {
				b.Fatal("lookup fell back despite warm cache")
			}
		}
	})
}
