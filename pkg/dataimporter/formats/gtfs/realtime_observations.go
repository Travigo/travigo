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

func (cache *gtfsObservationCache) publish(queue rmq.Queue, dataset string, event *vehicletracker.VehicleUpdateEvent, sourceTime, deduplicate bool, now time.Time) (bool, error) {
	return cache.publishForFeed(queue, dataset, gtfsObservationFeed(dataset), event, sourceTime, deduplicate, now)
}

func gtfsObservationFeed(dataset string) uint64 {
	id := sha256.Sum256([]byte(dataset))
	return binary.LittleEndian.Uint64(id[:8])
}

func (cache *gtfsObservationCache) publishForFeed(queue rmq.Queue, dataset string, feed uint64, event *vehicletracker.VehicleUpdateEvent, sourceTime, deduplicate bool, now time.Time) (bool, error) {
	stream := sha256.Sum256([]byte(dataset + "\x00" + event.LocalID))
	index := binary.LittleEndian.Uint32(stream[:4])
	shard := &cache[index%uint32(len(cache))]
	set := &shard.sets[index/uint32(len(cache))%uint32(len(shard.sets))]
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
	var location []byte
	var content [sha256.Size]byte
	if deduplicate {
		var typed bool
		content, typed = typedObservationFingerprint(update, event.MessageType)
		if !typed {
			var err error
			location, err = json.Marshal(update)
			if err != nil {
				return false, fmt.Errorf("%w: %w", errGTFSObservationEncoding, err)
			}
			content = sha256.Sum256(append(location, event.MessageType...))
		}
	}
	nowNS := now.UnixNano()

	shard.Lock()
	defer shard.Unlock()
	var run *gtfsObservationRun
	for i := range set {
		if set[i].publishedAt != 0 && set[i].stream == stream {
			run = &set[i]
			break
		}
	}
	if deduplicate && run != nil {
		slot := run.entries[kind]
		if nowNS < slot.refreshAfter && slot.content == content && slot.observedAt == observedAt {
			return false, nil
		}
	}
	if location == nil {
		var err error
		location, err = json.Marshal(update)
		if err != nil {
			return false, fmt.Errorf("%w: %w", errGTFSObservationEncoding, err)
		}
	}
	submission := *event
	submission.SubmittedAt = now
	payload, err := json.Marshal(struct {
		*vehicletracker.VehicleUpdateEvent
		VehicleLocationUpdate json.RawMessage
	}{&submission, location})
	if err != nil {
		return false, fmt.Errorf("%w: %w", errGTFSObservationEncoding, err)
	}
	if err := queue.PublishBytes(payload); err != nil {
		return false, err
	}
	// Only successful admission can invalidate or commit a cached message.
	if !deduplicate {
		if run != nil {
			forgetGTFSObservationRun(shard.datasetEntries, run)
		}
		return true, nil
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
			return true, nil
		}
		if shard.datasetEntries == nil {
			shard.datasetEntries = make(map[uint64]int)
		}
		forgetGTFSObservationRun(shard.datasetEntries, run)
		*run = gtfsObservationRun{stream: stream, dataset: feed}
		shard.datasetEntries[feed]++
	}
	run.publishedAt = nowNS
	run.entries[gtfsCombinedObservation] = gtfsObservation{}
	if kind == gtfsCombinedObservation {
		run.entries[gtfsPositionObservation] = gtfsObservation{}
		run.entries[gtfsPredictionObservation] = gtfsObservation{}
	} else if kind == gtfsPositionObservation && hasPosition && event.MessageType == vehicletracker.VehicleUpdateEventTypeTrip {
		// A position-only trip can replace the previous explicit forecasts.
		run.entries[gtfsPredictionObservation] = gtfsObservation{}
	}
	run.entries[kind] = gtfsObservation{content, observedAt, gtfsRefreshAfter(stream, now)}
	return true, nil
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
