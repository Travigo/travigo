package vehicletracker

import (
	"container/list"
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/klauspost/compress/s2"
	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/realtime/realtimestore"
	"github.com/travigo/travigo/pkg/realtime/telemetry"
	"github.com/travigo/travigo/pkg/realtime/vehicletracker/identifiers"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
	"golang.org/x/sync/singleflight"
)

// Performance Review [Set J] [PR148] [P2] (tracker): Consumers now share static
// journeys and coalesce loads. Mutable realtime state stays outside this cache.
const trackedJourneyCacheMaxEntries = 100000

// A regional feed sweep can exceed 100k distinct runs between visits.
// Keep a separate ceiling for the much smaller compressed entries.
const compactJourneyCacheMaxEntries = 256000

// Keep the existing 512-byte estimate per fully hydrated call. Reserve the
// matching copy only for entries that actually need location matching.
const matchingBytesPerCall = 192

var processTrackedJourneyCache = &trackedJourneyCache{}

type trackedJourneyCache struct {
	journeyCacheMu  sync.Mutex
	journeyCache    map[string]*cachedTrackedJourney
	recent, reused  list.List
	reusedBytes     int64
	loads           singleflight.Group
	bytes, maxBytes int64
	compact         map[string]*list.Element
	compactLRU      list.List
	compactBytes    int64
}

type cachedTrackedJourney struct {
	Journey           *ctdf.Journey
	schedule          *realtimestore.TrackerSchedule
	StopOccurrences   map[string][]int
	GTFSStopSequences map[uint32]int
	StopKeys          []string
	LastUsed          time.Time
	journeyID         string
	bytes             int64
	cache             *trackedJourneyCache
	hydrationMu       sync.Mutex
	matching          journeyView
	cachePosition     *list.Element
	reused            bool
	offsetsOnce       sync.Once
	stopOffsets       []int
	legOffsets        []int
}

func (entry *cachedTrackedJourney) callOffsets() {
	entry.offsetsOnce.Do(func() {
		for index := range entry.Journey.Calls {
			call := &entry.Journey.Calls[index]
			if !call.End || index+1 == len(entry.Journey.Calls) {
				entry.stopOffsets = append(entry.stopOffsets, index)
			}
			if index+1 < len(entry.Journey.Calls) && !call.End && !entry.Journey.Calls[index+1].Start {
				entry.legOffsets = append(entry.legOffsets, index)
			}
		}
	})
}

func (entry *cachedTrackedJourney) stopCall(journey *ctdf.Journey, index int) *ctdf.JourneyCall {
	entry.callOffsets()
	if index < 0 || index >= len(entry.stopOffsets) {
		return nil
	}
	return &journey.Calls[entry.stopOffsets[index]]
}

func (entry *cachedTrackedJourney) legEndpoints(journey *ctdf.Journey, index int) (*ctdf.JourneyCall, *ctdf.JourneyCall) {
	entry.callOffsets()
	if index < 0 || index >= len(entry.legOffsets) {
		return nil, nil
	}
	offset := entry.legOffsets[index]
	return &journey.Calls[offset], &journey.Calls[offset+1]
}

func (consumer *BatchConsumer) getCachedTrackedJourney(journeyID string, now time.Time) (*cachedTrackedJourney, error) {
	cache := consumer.trackedJourneyCache
	if cache == nil {
		cache = processTrackedJourneyCache
	}
	return cache.getCachedTrackedJourney(journeyID, now)
}

func (cache *trackedJourneyCache) getCachedTrackedJourney(journeyID string, now time.Time) (*cachedTrackedJourney, error) {
	started := time.Now()
	defer func() { telemetry.Observe(telemetry.Cache, time.Since(started)) }()
	cacheKey := identifiers.JourneyCacheKey(journeyID)
	cache.journeyCacheMu.Lock()
	cachedJourney := cache.journeyCache[cacheKey]
	if cachedJourney != nil {
		telemetry.Add(telemetry.CacheHit, 1)
		cache.touchJourneyCacheLocked(cachedJourney)
		cache.journeyCacheMu.Unlock()
		return cachedJourney, nil
	}
	cache.journeyCacheMu.Unlock()

	value, err, _ := cache.loads.Do(cacheKey, func() (interface{}, error) {
		// A previous load may have completed between the first lookup and Do.
		cache.journeyCacheMu.Lock()
		existing := cache.journeyCache[cacheKey]
		if existing != nil {
			cache.touchJourneyCacheLocked(existing)
		}
		var packed packedJourney
		if e := cache.compact[cacheKey]; e != nil {
			packed = e.Value.(packedJourney)
			cache.compactLRU.MoveToFront(e)
		}
		cache.journeyCacheMu.Unlock()
		if existing != nil {
			return existing, nil
		}

		var raw bson.Raw
		var err error
		journey := new(ctdf.Journey)
		if packed.data != nil {
			raw, err = s2.Decode(nil, packed.data)
			if err == nil {
				err = decodePackedJourney(raw, packed.calls, journey)
			}
			telemetry.Add(telemetry.CacheHit, 1)
			telemetry.Add(telemetry.CompactCacheHit, 1)
		} else {
			telemetry.Add(telemetry.CacheMiss, 1)
			raw, err = loadTrackedJourney(journeyID)
			if err == nil {
				err = bson.Unmarshal(raw, journey)
			}
		}
		if err != nil {
			return nil, err
		}
		bsonBytes := len(raw)
		if len(journey.Calls) == 0 {
			return nil, fmt.Errorf("tracked journey %q has no path", journeyID)
		}
		if err := journey.ValidatePath(); err != nil {
			return nil, err
		}
		service, serviceErr := cachedTrackedService(journey.ServiceRef)
		journey.Service = service
		schedule := realtimestore.PrepareTrackerSchedule(journey)
		entry := &cachedTrackedJourney{
			Journey:           journey,
			schedule:          schedule,
			StopOccurrences:   journeyStopOccurrences(journey),
			GTFSStopSequences: journeyGTFSStopSequences(journey),
			StopKeys:          journeyDestinationKeys(journey),
			LastUsed:          now,
			journeyID:         cacheKey,
			cache:             cache,
			// Include decoded calls, occurrence maps, and indexes. Charge the optional
			// matching view only when materialised. Shared stop and track caches have separate limits.
			bytes: int64(bsonBytes)*2 + int64(len(journey.Calls))*(512-matchingBytesPerCall) + int64(schedule.EncodedSize()) + 1024,
		}
		// Keep processing the current event if the service database is temporarily
		// unavailable, but retry the lookup on the next event for this journey.
		if serviceErr != nil || (cache.maxBytes > 0 && entry.bytes > cache.maxBytes) {
			return entry, nil
		}
		var encoded []byte
		if packed.data == nil && cache.maxBytes > 0 {
			encoded = s2.Encode(nil, raw)
		}
		cache.journeyCacheMu.Lock()
		if encoded != nil {
			cache.keepPackedLocked(cacheKey, encoded, len(journey.Calls))
		}
		if cache.journeyCache == nil {
			cache.journeyCache = map[string]*cachedTrackedJourney{}
		}
		cache.journeyCache[cacheKey] = entry
		cache.bytes += entry.bytes
		cache.touchJourneyCacheLocked(entry)
		cache.pruneJourneyCacheLocked()
		cache.journeyCacheMu.Unlock()
		return entry, nil
	})
	if err != nil {
		return nil, err
	}
	return value.(*cachedTrackedJourney), nil
}

func journeyGTFSStopSequences(journey *ctdf.Journey) map[uint32]int {
	var sequences map[uint32]int
	for index, call := range journey.StopCalls() {
		if !call.HasGTFSStopSequence || call.GTFSStopSequence < 0 {
			continue
		}
		if sequences == nil {
			sequences = make(map[uint32]int, len(journey.Calls))
		}
		sequence := uint32(call.GTFSStopSequence)
		if _, exists := sequences[sequence]; exists {
			sequences[sequence] = -1
			continue
		}
		sequences[sequence] = index
	}
	return sequences
}

func journeyStopOccurrences(journey *ctdf.Journey) map[string][]int {
	occurrences := make(map[string][]int, len(journey.Calls))
	indices := make([]int, len(journey.Calls))
	for index, call := range journey.StopCalls() {
		indices[index] = index
		if prev := occurrences[call.StopRef]; prev != nil {
			occurrences[call.StopRef] = append(prev, index)
		} else {
			occurrences[call.StopRef] = indices[index : index+1 : index+1]
		}
	}
	return occurrences
}

func loadTrackedJourney(journeyID string) (bson.Raw, error) {
	journeysCollection := database.GetCollection("journeys")
	// Read ordered calls directly from MongoDB.
	// Geometry and stops are hydrated lazily from their shared collections.
	projection := options.FindOne().SetProjection(bson.M{
		"_id": 0, "primaryidentifier": 1, "modificationdatetime": 1,
		"availability": 1, "scheduleamendmentref": 1, "otheridentifiers.BlockNumber": 1,
		"serviceref": 1, "operatorref": 1, "departuretime": 1, "departuretimezone": 1,
		"destinationdisplay": 1, "replacesjourneyrefs": 1, "calls": 1,
		"trackref": 1,
	})
	started := time.Now()
	result := journeysCollection.FindOne(context.Background(), bson.M{"primaryidentifier": journeyID}, projection)
	raw, err := result.Raw()
	if err == nil {
		telemetry.Add(telemetry.TrackedJourneyBytes, int64(len(raw)))
	}
	telemetry.ObserveTrackedJourneyLoad(journeyID, time.Since(started))

	return raw, err
}

type journeyView struct {
	// Keep the track records discoverable while this view uses their geometry.
	tracks    []*journeyTrackCacheEntry
	stopsOnly bool
	journey   *ctdf.Journey
	expires   time.Time
}

func (entry *cachedTrackedJourney) journeyForMatching() *ctdf.Journey {
	return entry.hydratedJourney(true)
}

// Arrival evidence needs only stop coordinates. Never mutate a view already held by a reader.
func (entry *cachedTrackedJourney) hydratedJourney(withTracks bool) *ctdf.Journey {
	entry.hydrationMu.Lock()
	defer entry.hydrationMu.Unlock()
	fresh := entry.matching.expires.After(time.Now())
	if fresh && (!withTracks || !entry.matching.stopsOnly) {
		return entry.matching.journey
	}

	var journey *ctdf.Journey
	var stopErr error
	stopsComplete := true
	if fresh {
		// Upgrade the stop view without fetching the same stops again.
		// A whole-journey track only changes the header. Per-leg tracks
		// need private calls and legs so earlier readers keep their view.
		view := *entry.matching.journey
		journey = &view
		for _, call := range view.Calls {
			if call.Outgoing != nil && call.Outgoing.TrackRef != "" {
				journey = cloneJourneyPath(&view)
				break
			}
		}
	} else {
		if withTracks {
			journey = cloneJourneyPath(entry.Journey)
		} else {
			view := *entry.Journey
			view.Calls = slices.Clone(view.Calls)
			journey = &view
		}
		stopsComplete, stopErr = hydrateDestinationStops(journey)
		if stopErr != nil {
			log.Warn().Err(stopErr).Str("journey", entry.journeyID).Msg("Failed to hydrate journey destination stops")
		}
	}
	var tracks []*journeyTrackCacheEntry
	tracksOK, tracksComplete := true, true
	if withTracks {
		tracks, tracksOK, tracksComplete = hydrateJourneyTracksWithCache(journey)
	}
	if stopErr == nil && tracksOK {
		ttl := journeyTrackMissCacheTTL
		if tracksComplete && stopsComplete {
			ttl = journeyTrackCacheTTL
		}
		// Prediction-only entries never clone the path. Charge once, including
		// the protected segment, and recheck both limits before retaining it.
		if entry.matching.journey == nil && entry.cache != nil {
			cache := entry.cache
			cache.journeyCacheMu.Lock()
			if cache.journeyCache[entry.journeyID] == entry {
				extra := int64(len(journey.Calls)) * matchingBytesPerCall
				entry.bytes += extra
				cache.bytes += extra
				if entry.reused {
					cache.reusedBytes += extra
					cache.trimReusedLocked()
				}
				cache.pruneJourneyCacheLocked()
			}
			cache.journeyCacheMu.Unlock()
		}
		expires := time.Now().Add(ttl)
		if fresh && entry.matching.expires.Before(expires) {
			expires = entry.matching.expires
		}
		// Sharing an older shape must not renew its freshness window.
		for _, track := range tracks {
			if track.expiresAt.Before(expires) {
				expires = track.expiresAt
			}
		}
		entry.matching = journeyView{tracks: tracks, journey: journey, stopsOnly: !withTracks, expires: expires}
	}
	return journey
}

func cloneJourneyPath(journey *ctdf.Journey) *ctdf.Journey {
	if journey == nil {
		return nil
	}
	clone := *journey
	clone.Calls = slices.Clone(journey.Calls)
	for index, call := range clone.Calls {
		if call.Outgoing != nil {
			leg := *call.Outgoing
			clone.Calls[index].Outgoing = &leg
		}
	}
	return &clone
}

func (consumer *BatchConsumer) loadLocation(name string) *time.Location {
	if name == "" {
		return time.Local
	}

	consumer.locationCacheMu.RLock()
	location := consumer.locationCache[name]
	consumer.locationCacheMu.RUnlock()
	if location != nil {
		return location
	}

	loadedLocation, err := time.LoadLocation(name)
	if err != nil {
		log.Warn().Err(err).Str("location", name).Msg("Failed to load location")
		return time.Local
	}

	consumer.locationCacheMu.Lock()
	if consumer.locationCache == nil {
		consumer.locationCache = map[string]*time.Location{}
	}
	consumer.locationCache[name] = loadedLocation
	consumer.locationCacheMu.Unlock()

	return loadedLocation
}

// A first read enters the recent list. A second access protects the journey
// from one pass over a large feed, within half the existing cache budget.
func (consumer *trackedJourneyCache) touchJourneyCacheLocked(entry *cachedTrackedJourney) {
	if entry.cachePosition == nil {
		entry.cachePosition = consumer.recent.PushFront(entry)
		return
	}
	if entry.reused {
		consumer.reused.MoveToFront(entry.cachePosition)
		return
	}
	consumer.recent.Remove(entry.cachePosition)
	entry.reused = true
	entry.cachePosition = consumer.reused.PushFront(entry)
	consumer.reusedBytes += entry.bytes
	consumer.trimReusedLocked()
}

func (consumer *trackedJourneyCache) trimReusedLocked() {
	for consumer.reused.Len() > trackedJourneyCacheMaxEntries/2 ||
		(consumer.maxBytes > 0 && consumer.reusedBytes > consumer.maxBytes/2) {
		oldest := consumer.reused.Back()
		demoted := oldest.Value.(*cachedTrackedJourney)
		consumer.reused.Remove(oldest)
		consumer.reusedBytes -= demoted.bytes
		demoted.reused = false
		demoted.cachePosition = consumer.recent.PushFront(demoted)
	}
}

// A large feed can cycle through more journeys than fit decoded. Keep the
// projected BSON under the same publication key, using at most one third
// of the existing byte budget. Stops and geometry retain their own TTLs.
type packedJourney struct {
	key   string
	data  []byte
	calls int
}

func (j packedJourney) size() int64 { return int64(len(j.key) + cap(j.data) + 160) }

func (cache *trackedJourneyCache) keepPackedLocked(key string, encoded []byte, calls int) {
	limit := cache.maxBytes / 3
	if int64(len(encoded)+len(key)+160) > limit {
		return
	}
	if cache.compact == nil {
		cache.compact = make(map[string]*list.Element)
	}
	// s2.Encode reserves space for incompressible input. Retain only the result.
	item := packedJourney{key: key, calls: calls, data: slices.Clone(encoded)}
	cache.compact[key] = cache.compactLRU.PushFront(item)
	cache.compactBytes += item.size()
	for cache.compactBytes > limit || len(cache.compact) > compactJourneyCacheMaxEntries {
		e := cache.compactLRU.Back()
		old := cache.compactLRU.Remove(e).(packedJourney)
		delete(cache.compact, old.key)
		cache.compactBytes -= old.size()
		telemetry.Add(telemetry.CompactCacheEvicted, 1)
	}
}

func (consumer *trackedJourneyCache) pruneJourneyCacheLocked() {
	for len(consumer.journeyCache) > trackedJourneyCacheMaxEntries || (consumer.maxBytes > 0 && consumer.bytes+consumer.compactBytes > consumer.maxBytes) {
		oldest := consumer.recent.Back()
		if oldest == nil {
			oldest = consumer.reused.Back()
		}
		entry := oldest.Value.(*cachedTrackedJourney)
		if entry.reused {
			consumer.reused.Remove(oldest)
			consumer.reusedBytes -= entry.bytes
		} else {
			consumer.recent.Remove(oldest)
		}
		delete(consumer.journeyCache, entry.journeyID)
		consumer.bytes -= entry.bytes
		entry.cachePosition = nil
		entry.reused = false
		telemetry.Add(telemetry.CacheEvicted, 1)
	}
}

func journeyDestinationKeys(journey *ctdf.Journey) []string {
	keys := make([]string, 0, len(journey.Calls))
	for _, destination := range journey.LegCalls() {
		keys = append(keys, ctdf.RealtimeJourneyStopKey(destination.StopRef, len(keys)+1))
	}
	return keys
}
