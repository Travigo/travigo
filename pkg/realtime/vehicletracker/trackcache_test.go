package vehicletracker

import (
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
)

func TestJourneyTrackCacheSharesImmutableTrackAndFreshness(t *testing.T) {
	cache := journeyTrackCache{}
	now := time.Now()
	firstTrack := ctdf.JourneyTrack{
		PrimaryIdentifier:    "track",
		Track:                []ctdf.Location{{Type: "Point", Coordinates: []float64{-0.1, 51.5}}},
		ModificationDateTime: now,
	}
	cache.put("track", firstTrack, false, now)

	got, found, missing := cache.get("track", now.Add(time.Second))
	if !found || missing {
		t.Fatalf("track lookup = found %v, missing %v; want positive hit", found, missing)
	}
	if &got.Track[0] != &firstTrack.Track[0] {
		t.Fatal("cached track should reuse the immutable track slice")
	}

	newerTrack := ctdf.JourneyTrack{
		PrimaryIdentifier:    "track",
		Track:                []ctdf.Location{{Type: "Point", Coordinates: []float64{-0.2, 51.6}}},
		ModificationDateTime: now.Add(time.Minute),
	}
	cache.put("track", newerTrack, false, now.Add(2*time.Second))
	got, found, missing = cache.get("track", now.Add(3*time.Second))
	if !found || missing || &got.Track[0] != &newerTrack.Track[0] {
		t.Fatal("a newer fetched track should replace an older concurrent cache value")
	}

	expired := now.Add(journeyTrackCacheTTL + time.Minute)
	if _, found, _ := cache.get("track", expired); found {
		t.Fatal("expired tracks must be fetched again")
	}
	refresh := newerTrack
	refresh.Track = append([]ctdf.Location(nil), newerTrack.Track...)
	refresh.ModificationDateTime = expired
	refreshed, ok := cache.put("track", refresh, false, expired)
	if !ok || &refreshed.Track[0] != &newerTrack.Track[0] || !refreshed.ModificationDateTime.Equal(expired) {
		t.Fatal("unchanged geometry should retain its projection identity and update its metadata")
	}
}

func TestJourneyTrackCacheBoundsEntriesAndExpiresNegativeMisses(t *testing.T) {
	cache := journeyTrackCache{}
	now := time.Now()
	for index := 0; index < journeyTrackCacheMaxEntries+1; index++ {
		reference := fmt.Sprintf("track-%d", index)
		cache.put(reference, ctdf.JourneyTrack{PrimaryIdentifier: reference}, false, now)
	}
	if len(cache.entries) != journeyTrackCacheMaxEntries {
		t.Fatalf("cache entries = %d, want %d", len(cache.entries), journeyTrackCacheMaxEntries)
	}
	if cache.entries["track-0"] != nil {
		t.Fatal("expected the least recently used track to be evicted")
	}

	cache.put("missing", ctdf.JourneyTrack{}, true, now)
	if _, found, missing := cache.get("missing", now.Add(time.Second)); !found || !missing {
		t.Fatal("expected the recent missing reference to be negatively cached")
	}
	if _, found, _ := cache.get("missing", now.Add(journeyTrackMissCacheTTL+time.Second)); found {
		t.Fatal("expected the negative cache entry to expire")
	}
}

func TestCloneJourneyPathCopiesPathsWithoutChangingBase(t *testing.T) {
	base := &ctdf.Journey{
		PrimaryIdentifier: "journey",
		Calls: ctdf.JourneyCallsFromLegs([]*ctdf.JourneyPathItem{{
			OriginStopRef:      "origin",
			DestinationStopRef: "destination", TrackRef: "leg",
		}}...),
	}
	clone := cloneJourneyPath(base)
	clone.Calls[1].StopRef = "changed"
	clone.Calls[0].Outgoing.Track = []ctdf.Location{{Type: "Point"}}

	if base.Calls[1].StopRef != "destination" || len(base.Calls[0].Outgoing.Track) != 0 {
		t.Fatalf("event view mutation changed cached schedule: %#v", base.Calls)
	}
}

func TestEvictedTrackReuseRespectsExpiryAndReplacement(t *testing.T) {
	var cache journeyTrackCache
	now := time.Now()
	shape := ctdf.JourneyTrack{Track: []ctdf.Location{{Type: "Point", Coordinates: []float64{0, 51}}}, ModificationDateTime: now}
	first, _ := cache.put("a", shape, false, now)
	evict := func(ref string) {
		t.Helper()
		for i := range journeyTrackCacheMaxEntries {
			cache.put(fmt.Sprintf("%s-%d", ref, i), ctdf.JourneyTrack{}, true, now)
		}
	}
	evict("missing")
	if cache.entries["a"] != nil {
		t.Fatal("shape still in strong cache")
	}
	runtime.GC()
	got, hit, miss := cache.get("a", now.Add(time.Minute))
	if !hit || miss || got != first {
		t.Fatal("did not reuse geometry still in use")
	}
	if _, hit, _ := cache.get("a", now.Add(journeyTrackCacheTTL)); hit {
		t.Fatal("weak lookup extended expiry")
	}
	if got, ok := cache.put("a", ctdf.JourneyTrack{}, true, now); !ok || got != first {
		t.Fatal("concurrent miss replaced a live track")
	}
	shape.ModificationDateTime = now.Add(time.Second)
	shape.Track = []ctdf.Location{{Type: "Point", Coordinates: []float64{1, 52}}}
	replacement, _ := cache.put("a", shape, false, now)
	evict("second")
	if got, ok, _ := cache.get("a", now); !ok || got != replacement || got == first {
		t.Fatal("stale track resurfaced")
	}
	runtime.KeepAlive(first)
}

func TestTrackReuseAcrossHydratedJourneys(t *testing.T) {
	ref := t.Name()
	now := time.Now()
	processJourneyTrackCache.put(ref, ctdf.JourneyTrack{Track: []ctdf.Location{{Type: "Point", Coordinates: []float64{1, 52}}}}, false, now)
	first := &cachedTrackedJourney{Journey: &ctdf.Journey{TrackRef: ref}}
	view := first.journeyForMatching()
	for i := range journeyTrackCacheMaxEntries {
		processJourneyTrackCache.put(fmt.Sprintf("%s-%d", ref, i), ctdf.JourneyTrack{}, true, now)
	}
	runtime.GC()
	if _, ok, _ := processJourneyTrackCache.get(ref, time.Now()); !ok {
		t.Fatal("view failed to retain shared track")
	}
	second := &cachedTrackedJourney{Journey: &ctdf.Journey{TrackRef: ref}}
	if &second.journeyForMatching().Track[0] != &view.Track[0] {
		t.Fatal("shape was duplicated")
	}
	if !second.matching.expires.Equal(now.Add(journeyTrackCacheTTL)) {
		t.Fatal("shape expiry extended by reuse")
	}
	runtime.KeepAlive(first)
}
