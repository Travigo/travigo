package gtfs

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/adjust/rmq/v5"
	"github.com/travigo/travigo/pkg/realtime/vehicletracker"
)

// Spread unchanged refreshes across the third to fifth minute rather than
// republishing a whole poll at once. Do not extend the old five-minute ceiling
// (the tracker expires ordinary snapshots after ten minutes).
const (
	gtfsObservationRefresh       = 5 * time.Minute
	gtfsObservationRefreshSpread = 2 * time.Minute
	gtfsObservationWays          = 4
	gtfsObservationSets          = 1024
	gtfsObservationFeedLimit     = gtfsObservationWays * gtfsObservationSets / 2
)

var errGTFSObservationEncoding = errors.New("encode GTFS-RT observation")

const (
	gtfsPositionObservation = iota
	gtfsPredictionObservation
	gtfsCombinedObservation
	gtfsObservationKinds
)

type gtfsObservation struct {
	content      [sha256.Size]byte
	observedAt   int64
	refreshAfter int64 // zero is an empty stream kind
}

type gtfsObservationRun struct {
	stream      [sha256.Size]byte
	dataset     uint64
	publishedAt int64
	entries     [gtfsObservationKinds]gtfsObservation
}

type gtfsObservationSet [gtfsObservationWays]gtfsObservationRun

type gtfsObservationCache [64]struct {
	sync.Mutex
	sets [gtfsObservationSets]gtfsObservationSet
	// Counts only resident feeds, so this map is bounded by the slots.
	datasetEntries map[uint64]int
}

// Importers are created per poll. A four-way bounded process cache survives
// polls with no Redis lookups. Keep each run's position, prediction and
// combination together. One busy feed cannot take the whole cache.
var recentGTFSObservations gtfsObservationCache

func gtfsRefreshAfter(stream [sha256.Size]byte, now time.Time) int64 {
	phase := time.Duration(binary.LittleEndian.Uint64(stream[8:16]) % uint64(gtfsObservationRefreshSpread+1))
	return now.Add(gtfsObservationRefresh - gtfsObservationRefreshSpread + phase).UnixNano()
}

func suppressibleObservation(event *vehicletracker.VehicleUpdateEvent) bool {
	u := event.VehicleLocationUpdate
	if u == nil || len(u.ActualStopUpdates) > 0 || u.ClearVehicleOccupancy || u.ClearRailCarriageOccupancy ||
		(event.MessageType != vehicletracker.VehicleUpdateEventTypeTrip && event.MessageType != vehicletracker.VehicleUpdateEventTypeLocationOnly) {
		return false
	}
	if u.AtStop != nil && (u.AtStop.ExcludeForecast || u.AtStop.ClearOccupancy || u.AtStop.ClearBoardingRestriction) {
		return false
	}
	for _, s := range u.StopUpdates {
		if s.ExcludeForecast || s.ClearOccupancy || s.ClearBoardingRestriction {
			return false
		}
	}
	return true
}

// Serialise overlapping polls of the same feed. Shards are never held during
// Redis I/O. Different feeds sharing a cache set may evict, never suppress,
// each other's entries.
var gtfsPollLocks [256]sync.Mutex

type pendingGTFSObservation struct {
	stream             [sha256.Size]byte
	kind               int
	slot               gtfsObservation
	publishedAt        int64
	replacesPrediction bool
}

type gtfsBatch struct {
	cache        *gtfsObservationCache
	queue        rmq.Queue
	feed         uint64
	pending      []pendingGTFSObservation
	payloads     [][]byte
	payloadBytes int
	writes       int
	seen         map[[sha256.Size]byte]bool
}

func (b *gtfsBatch) flush() error {
	if len(b.payloads) == 0 {
		return nil
	}
	if err := b.queue.PublishBytes(b.payloads...); err != nil {
		return err
	}
	b.writes++
	for _, item := range b.pending {
		b.cache.commit(b.feed, item)
	}
	b.payloadBytes = 0
	clear(b.payloads)
	b.payloads = b.payloads[:0]
	b.pending = b.pending[:0]
	clear(b.seen)
	return nil
}

func gtfsObservationFeed(dataset string) uint64 {
	id := sha256.Sum256([]byte(dataset))
	return binary.LittleEndian.Uint64(id[:8])
}

func (b *gtfsBatch) add(dataset string, event *vehicletracker.VehicleUpdateEvent, sourceTime, deduplicate bool, now time.Time) (bool, error) {
	stream := sha256.Sum256([]byte(dataset + "\x00" + event.LocalID))
	// Preserve ordering and invalidation when a run occurs twice in one poll.
	if b.seen[stream] || len(b.pending) >= 128 {
		if err := b.flush(); err != nil {
			return false, err
		}
	}
	update := event.VehicleLocationUpdate
	hasPosition := update != nil && update.Location.Type != ""
	hasPredictions := update != nil && (len(update.StopUpdates) != 0 || update.TripDelaySeconds != nil)
	kind := gtfsPositionObservation
	if hasPredictions {
		kind = gtfsPredictionObservation
		if hasPosition {
			kind = gtfsCombinedObservation
		}
	}
	deduplicate = deduplicate && suppressibleObservation(event)
	// Absence of provider time is distinct from an explicitly dated observation.
	var observedAt int64
	if sourceTime {
		observedAt = event.RecordedAt.UnixNano()
	}
	var content [sha256.Size]byte
	if deduplicate {
		var typed bool
		content, typed = vehicletracker.TypedObservationFingerprint(update, event.MessageType)
		if !typed {
			// The fallback fingerprint still uses the preexisting JSON bytes.
			// Only the queue payload uses the wire codec.
			location, err := json.Marshal(update)
			if err != nil {
				return false, fmt.Errorf("%w: %w", errGTFSObservationEncoding, err)
			}
			content = sha256.Sum256(append(location, event.MessageType...))
		}
	}
	nowNS := now.UnixNano()

	if deduplicate {
		cache := b.cache
		index := binary.LittleEndian.Uint32(stream[:4])
		shard := &cache[index%uint32(len(cache))]
		set := &shard.sets[index/uint32(len(cache))%uint32(len(shard.sets))]
		shard.Lock()
		for i := range set {
			run := &set[i]
			if run.publishedAt != 0 && run.stream == stream {
				slot := run.entries[kind]
				if nowNS < slot.refreshAfter && slot.content == content && slot.observedAt == observedAt {
					shard.Unlock()
					return false, nil
				}
				break
			}
		}
		shard.Unlock()
	}
	submission := *event
	submission.SubmittedAt = now
	payload, err := vehicletracker.EncodeRealtimeQueueEvent(&submission)
	if err != nil {
		return false, fmt.Errorf("%w: %w", errGTFSObservationEncoding, err)
	}
	if b.seen == nil {
		b.seen = make(map[[sha256.Size]byte]bool, 128)
	}
	b.seen[stream] = true
	item := pendingGTFSObservation{stream: stream, kind: kind, publishedAt: nowNS, replacesPrediction: hasPosition && event.MessageType == vehicletracker.VehicleUpdateEventTypeTrip}
	if deduplicate {
		item.slot = gtfsObservation{content, observedAt, gtfsRefreshAfter(stream, now)}
	}
	b.pending = append(b.pending, item)
	b.payloads = append(b.payloads, payload)
	b.payloadBytes += len(payload)
	// Avoid retaining a full batch of exceptionally large trip updates.
	if b.payloadBytes >= 1<<20 {
		if err := b.flush(); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (cache *gtfsObservationCache) commit(feed uint64, item pendingGTFSObservation) {
	stream, kind := item.stream, item.kind
	index := binary.LittleEndian.Uint32(stream[:4])
	shard := &cache[index%uint32(len(cache))]
	set := &shard.sets[index/uint32(len(cache))%uint32(len(shard.sets))]
	shard.Lock()
	defer shard.Unlock()
	var run *gtfsObservationRun
	for i := range set {
		if set[i].publishedAt != 0 && set[i].stream == stream {
			run = &set[i]
			break
		}
	}
	if item.slot.refreshAfter == 0 {
		if run != nil {
			forgetGTFSObservationRun(shard.datasetEntries, run)
		}
		return
	}
	if run == nil {
		atLimit := shard.datasetEntries[feed] >= gtfsObservationFeedLimit
		for i := range set {
			candidate := &set[i]
			// At its share limit a feed can only replace itself. An
			// uncached observation is sent, never dropped.
			if atLimit && (candidate.publishedAt == 0 || candidate.dataset != feed) {
				continue
			}
			if run == nil || candidate.publishedAt < run.publishedAt {
				run = candidate
			}
		}
		if run == nil {
			return
		}
		if shard.datasetEntries == nil {
			shard.datasetEntries = make(map[uint64]int)
		}
		forgetGTFSObservationRun(shard.datasetEntries, run)
		*run = gtfsObservationRun{stream: stream, dataset: feed}
		shard.datasetEntries[feed]++
	}
	run.publishedAt = item.publishedAt
	run.entries[gtfsCombinedObservation] = gtfsObservation{}
	if kind == gtfsCombinedObservation {
		run.entries[gtfsPositionObservation] = gtfsObservation{}
		run.entries[gtfsPredictionObservation] = gtfsObservation{}
	} else if kind == gtfsPositionObservation && item.replacesPrediction {
		// A position-only trip can replace the previous explicit forecasts.
		run.entries[gtfsPredictionObservation] = gtfsObservation{}
	}
	run.entries[kind] = item.slot
}

func forgetGTFSObservationRun(counts map[uint64]int, run *gtfsObservationRun) {
	if run.publishedAt == 0 {
		return
	}
	counts[run.dataset]--
	if counts[run.dataset] == 0 {
		delete(counts, run.dataset)
	}
	*run = gtfsObservationRun{}
}
