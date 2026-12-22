package vehicletracker

import (
	"container/list"
	"context"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"weak"

	"github.com/cespare/xxhash/v2"
	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/realtime/telemetry"
	"go.mongodb.org/mongo-driver/bson"
	"golang.org/x/sync/singleflight"
)

const (
	journeyTrackCacheMaxEntries = 1024
	sharedTrackSlots            = 1 << 17 // 1 MiB on 64-bit platforms
	journeyTrackCacheMaxBytes   = 64 << 20
	journeyTrackCacheTTL        = 5 * time.Minute
	journeyTrackMissCacheTTL    = 15 * time.Second
)

type journeyTrackCacheEntry struct {
	reference string
	ctdf.JourneyTrack
	expiresAt time.Time
	bytes     int64
	missing   bool
}

type journeyTrackCache struct {
	// An evicted shape can still be in use by a hydrated journey. Index
	// those records without extending their lifetime. A collision loses
	// only a possible hit, never the identity or expiry check.
	shared  []weak.Pointer[journeyTrackCacheEntry]
	mu      sync.Mutex
	entries map[string]*list.Element
	lru     list.List
	bytes   int64
}

var (
	processJourneyTrackCache journeyTrackCache
	journeyTrackFetches      singleflight.Group
)

func hydrateJourneyTracksWithCache(journeys ...*ctdf.Journey) ([]*journeyTrackCacheEntry, bool, bool) {
	var refs []string
	seen := make(map[string]struct{})
	add := func(ref string) {
		if _, ok := seen[ref]; ref != "" && !ok {
			refs = append(refs, ref)
			seen[ref] = struct{}{}
		}
	}
	for _, journey := range journeys {
		if journey == nil {
			return nil, false, false
		}
		add(journey.TrackRef)
		for _, call := range journey.Calls {
			if call.Outgoing != nil {
				add(call.Outgoing.TrackRef)
			}
		}
	}
	if len(refs) == 0 {
		return nil, true, true
	}

	tracks := make(map[string]*journeyTrackCacheEntry, len(refs))
	missingRefs := make([]string, 0, len(refs))
	now := time.Now()
	for _, reference := range refs {
		track, cached, missing := processJourneyTrackCache.get(reference, now)
		if !cached {
			missingRefs = append(missingRefs, reference)
		} else if !missing {
			tracks[reference] = track
		}
	}

	var queryErr error
	sort.Strings(missingRefs)
	const trackQueryBatchSize = 128
	for batch := range slices.Chunk(missingRefs, trackQueryBatchSize) {
		loadedTracks, err := fetchJourneyTracksCoalesced(batch)
		if err != nil {
			queryErr = err
		}
		for _, reference := range batch {
			track, found := loadedTracks[reference]
			if !found && err != nil {
				if existing, cached, missing := processJourneyTrackCache.get(reference, time.Now()); cached && !missing {
					tracks[reference] = existing
				}
				continue
			}
			if entry, ok := processJourneyTrackCache.put(reference, track, !found, time.Now()); ok {
				tracks[reference] = entry
			}
		}
	}

	if queryErr != nil {
		log.Warn().Err(queryErr).Int("journeys", len(journeys)).Int("track_references", len(missingRefs)).Msg("Failed to hydrate journey tracks")
	}
	for _, journey := range journeys {
		applyCachedJourneyTracks(journey, tracks)
	}
	var retained []*journeyTrackCacheEntry
	if len(journeys) == 1 {
		retained = make([]*journeyTrackCacheEntry, 0, len(tracks))
		for _, entry := range tracks {
			retained = append(retained, entry)
		}
	}
	return retained, queryErr == nil, len(tracks) == len(refs)
}

func applyCachedJourneyTracks(journey *ctdf.Journey, tracks map[string]*journeyTrackCacheEntry) {
	if journey.TrackRef != "" {
		if track, ok := tracks[journey.TrackRef]; ok {
			journey.Track = track.Track
			journey.TrackDataSource = track.DataSource
		}
	}
	for _, call := range journey.Calls {
		path := call.Outgoing
		if path == nil || path.TrackRef == "" {
			continue
		}
		if track, ok := tracks[path.TrackRef]; ok {
			path.Track = track.Track
			path.TrackDataSource = track.DataSource
		}
	}
}

func fetchJourneyTracksCoalesced(refs []string) (map[string]ctdf.JourneyTrack, error) {
	key := strings.Join(refs, "\x00")
	result, err, _ := journeyTrackFetches.Do(key, func() (interface{}, error) {
		return loadJourneyTracks(refs)
	})
	if result == nil {
		return nil, err
	}
	return result.(map[string]ctdf.JourneyTrack), err
}

func loadJourneyTracks(refs []string) (map[string]ctdf.JourneyTrack, error) {
	started := time.Now()
	defer func() { telemetry.Observe(telemetry.JourneyTrackQuery, time.Since(started)) }()
	cursor, err := database.GetCollection("journey_tracks").Find(context.Background(), bson.M{"primaryidentifier": bson.M{"$in": refs}})
	if err != nil {
		return nil, err
	}
	defer cursor.Close(context.Background())

	tracks := make(map[string]ctdf.JourneyTrack, len(refs))
	var loadErr error
	for cursor.Next(context.Background()) {
		var shape trackedShape
		if err := cursor.Decode(&shape); err != nil {
			if loadErr == nil {
				loadErr = err
			}
			continue
		}
		shape.JourneyTrack.Track = shape.Points
		tracks[shape.PrimaryIdentifier] = shape.JourneyTrack
	}
	if err := cursor.Err(); err != nil && loadErr == nil {
		loadErr = err
	}
	return tracks, loadErr
}

func (cache *journeyTrackCache) sharedLocked(reference string, now time.Time) *journeyTrackCacheEntry {
	if cache.shared == nil {
		return nil
	}
	entry := cache.shared[xxhash.Sum64String(reference)%sharedTrackSlots].Value()
	if entry == nil || entry.reference != reference || !entry.expiresAt.After(now) {
		return nil
	}
	return entry
}

func (cache *journeyTrackCache) get(reference string, now time.Time) (*journeyTrackCacheEntry, bool, bool) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if element := cache.entries[reference]; element != nil {
		entry := element.Value.(*journeyTrackCacheEntry)
		if entry.expiresAt.After(now) {
			cache.lru.MoveToFront(element)
			if entry.missing {
				telemetry.Add(telemetry.TrackCacheNegative, 1)
			} else {
				telemetry.Add(telemetry.TrackCacheHit, 1)
			}
			return entry, true, entry.missing
		}
	} else if entry := cache.sharedLocked(reference, now); entry != nil {
		telemetry.Add(telemetry.TrackCacheReused, 1)
		return entry, true, false
	}
	telemetry.Add(telemetry.TrackCacheMiss, 1)
	return nil, false, false
}

// put returns the retained positive entry when a concurrent fetch has already
// populated it; an in-flight miss never replaces a still-fresh positive value.
func (cache *journeyTrackCache) put(reference string, track ctdf.JourneyTrack, missing bool, now time.Time) (*journeyTrackCacheEntry, bool) {
	entryBytes := int64(64)
	ttl := journeyTrackMissCacheTTL
	if !missing {
		entryBytes = journeyTrackApproxBytes(track)
		ttl = journeyTrackCacheTTL
	}

	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.entries == nil {
		cache.entries = make(map[string]*list.Element)
	}
	if existing := cache.entries[reference]; existing != nil {
		current := existing.Value.(*journeyTrackCacheEntry)
		if current.expiresAt.After(now) {
			if !current.missing && (missing || !track.ModificationDateTime.After(current.ModificationDateTime)) {
				cache.lru.MoveToFront(existing)
				return current, true
			}
			if missing {
				cache.lru.MoveToFront(existing)
				return nil, false
			}
		}
		if !missing && !current.missing && slices.EqualFunc(current.Track, track.Track, func(a, b ctdf.Location) bool {
			return a.Type == b.Type && slices.Equal(a.Coordinates, b.Coordinates)
		}) {
			// Keep the shape identity for cached lengths and stop projections.
			// The refreshed record still supplies the latest provenance.
			track.Track = current.Track
		}
		cache.removeLocked(existing)
	} else if old := cache.sharedLocked(reference, now); old != nil {
		if missing || !track.ModificationDateTime.After(old.ModificationDateTime) {
			return old, true
		}
		cache.shared[xxhash.Sum64String(reference)%sharedTrackSlots] = weak.Pointer[journeyTrackCacheEntry]{}
	}
	entry := &journeyTrackCacheEntry{
		reference:    reference,
		JourneyTrack: track,
		expiresAt:    now.Add(ttl),
		bytes:        entryBytes,
		missing:      missing,
	}
	if entryBytes > journeyTrackCacheMaxBytes {
		return entry, true
	}
	cache.entries[reference] = cache.lru.PushFront(entry)
	cache.bytes += entryBytes
	cache.pruneLocked()
	return entry, !missing
}

func (cache *journeyTrackCache) pruneLocked() {
	for len(cache.entries) > journeyTrackCacheMaxEntries || cache.bytes > journeyTrackCacheMaxBytes {
		oldest := cache.lru.Back()
		if oldest == nil {
			return
		}
		entry := oldest.Value.(*journeyTrackCacheEntry)
		if !entry.missing {
			if cache.shared == nil {
				cache.shared = make([]weak.Pointer[journeyTrackCacheEntry], sharedTrackSlots)
			}
			cache.shared[xxhash.Sum64String(entry.reference)%sharedTrackSlots] = weak.Make(entry)
		}
		telemetry.Add(telemetry.TrackCacheEvicted, 1)
		cache.removeLocked(oldest)
	}
}

func (cache *journeyTrackCache) removeLocked(element *list.Element) {
	entry := element.Value.(*journeyTrackCacheEntry)
	delete(cache.entries, entry.reference)
	cache.bytes -= entry.bytes
	cache.lru.Remove(element)
}

func journeyTrackApproxBytes(track ctdf.JourneyTrack) int64 {
	// Include coordinate arrays and strings, plus a conservative allowance for
	// each Location, slice header, track record, and datasource.
	bytes := int64(256+len(track.PrimaryIdentifier)) + int64(cap(track.Track))*48
	if track.DataSource != nil {
		bytes += int64(len(track.DataSource.DatasetID) + len(track.DataSource.ProviderID) + len(track.DataSource.ProviderName) + len(track.DataSource.OriginalFormat) + len(track.DataSource.Timestamp) + 128)
	}
	for _, location := range track.Track {
		bytes += int64(len(location.Type) + 8*cap(location.Coordinates))
	}
	return bytes
}
