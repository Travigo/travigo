// Package telemetry records fixed-cardinality realtime processing measurements.
package telemetry

import (
	"sync"
	"sync/atomic"
	"time"
)

type Stage int

const (
	Identification Stage = iota
	Cache
	Geometry
	Persistence
	Diagnostics
	Ack
	Batch
	Redis
	SiriServices
	SiriCandidateQuery
	SiriStopIndexQuery
	TrackedJourneyQuery
	GTFSJourneyQuery
	AlertJourneyQuery
	SiriTripIdentification
	GTFSTripIdentification
	SiriTripUpdate
	GTFSTripUpdate
	AlertProcessing
	TrackedStopQuery
	LocationCandidateQuery
	JourneyTrackQuery
	stageCount
)

var names = [stageCount]string{"identification", "cache", "geometry", "persistence", "diagnostics", "ack", "batch", "redis", "siri_services",
	"siri_candidate_query", "siri_stop_index_query", "tracked_journey_query", "gtfs_journey_query", "alert_journey_query",
	"siri_trip_identification", "gtfs_trip_identification", "siri_trip_update", "gtfs_trip_update", "alert_processing", "tracked_stop_query", "location_candidate_query", "journey_track_query",
}

type measurement struct{ count, total, max atomic.Int64 }

var stages [stageCount]measurement

func Observe(stage Stage, d time.Duration) {
	observe(&stages[stage], d)
}

func observe(m *measurement, d time.Duration) {
	m.count.Add(1)
	m.total.Add(int64(d))
	maximum(&m.max, int64(d))
}
func maximum(a *atomic.Int64, n int64) {
	for old := a.Load(); n > old; old = a.Load() {
		if a.CompareAndSwap(old, n) {
			return
		}
	}
}

type Counter int

const (
	Received Counter = iota
	Handled
	UpdateFailed
	Malformed
	Stale
	CacheHit
	CacheMiss
	CacheEvicted
	RedisCommands
	RedisErrors
	SiriGTFSSuppressedFresh
	SiriGTFSSuppressedCached
	ServiceAlerts
	ServiceAlertReferences
	ServiceAlertJourneyLookups
	SiriCandidateDocuments
	// Retain the retired MongoDB probe counters in the diagnostics response.
	SiriExactProbeDocuments
	SiriExactMatches
	AlertJourneyCacheHits
	TrackedJourneyBytes
	SiriStopCandidateCacheHit
	SiriStopCandidateCacheOversize
	CompactCacheHit
	AckPipelines
	AckPipelineCommands
	CompactCacheEvicted
	TrackCacheHit
	TrackCacheReused
	TrackCacheMiss
	TrackCacheNegative
	TrackCacheEvicted
	counterCount
)

var counterNames = [counterCount]string{
	"received", "handled", "update_failed", "malformed", "stale", "cache_hit", "cache_miss", "cache_evicted",
	"redis_commands", "redis_errors", "siri_gtfs_suppressed_fresh", "siri_gtfs_suppressed_cached",
	"service_alerts", "service_alert_references", "service_alert_journey_lookups",
	"siri_candidate_documents", "siri_exact_probe_documents", "siri_exact_matches", "alert_journey_cache_hits", "tracked_journey_bson_bytes", "siri_stop_candidate_cache_hit", "siri_stop_candidate_cache_oversize", "cache_compact_hit", "ack_pipelines", "ack_pipeline_commands",
	"cache_compact_evicted", "track_cache_hit", "track_cache_reused", "track_cache_miss", "track_cache_negative", "track_cache_evicted",
}
var counters [counterCount]atomic.Int64

func Add(c Counter, n int64) { counters[c].Add(n) }

var committedAge measurement
var age measurement
var queueWaitAge measurement
var progress atomic.Int64

func HandledEvent(recorded time.Time) {
	Add(Handled, 1)
	progress.Store(time.Now().UnixMilli())
	recordAge(&age, recorded)
}

// QueueWaitEvent records time from producer submission to consumer handling.
func QueueWaitEvent(submitted time.Time) {
	recordAge(&queueWaitAge, submitted)
}

func recordAge(m *measurement, timestamp time.Time) {
	if timestamp.IsZero() {
		return
	}
	d := time.Since(timestamp)
	if d < 0 {
		d = 0
	}
	m.count.Add(1)
	m.total.Add(d.Milliseconds())
	maximum(&m.max, d.Milliseconds())
}

type Timing struct {
	Count   int64 `json:"count"`
	TotalNS int64 `json:"total_ns"`
	MaxNS   int64 `json:"max_ns"`
}

func timing(m *measurement) Timing { return Timing{m.count.Load(), m.total.Load(), m.max.Load()} }

type Report struct {
	Stages                map[string]Timing             `json:"stages"`
	Counters              map[string]int64              `json:"counters"`
	DatasetProcessing     map[string]DatasetProcessing  `json:"dataset_processing"`
	DatasetMetricsOmitted int64                         `json:"dataset_metrics_omitted"`
	CommittedEventAge     AgeTiming                     `json:"committed_event_age"`
	HandledEventAge       AgeTiming                     `json:"handled_event_age"`
	QueueWaitAge          AgeTiming                     `json:"queue_wait_age"`
	LastHandledUnixMS     int64                         `json:"last_handled_unix_ms"`
	TrackedJourneyLoads   JourneyLoadSample             `json:"tracked_journey_load_sample"`
	SiriMatching          map[string]SiriFallbackReport `json:"siri_matching"`
}

// DatasetProcessingOutcome describes a journey event's path through the tracker.
type DatasetProcessingOutcome int

const (
	DatasetEventReceived DatasetProcessingOutcome = iota
	DatasetEventStale
	DatasetEventMatched
	DatasetEventUnmatched
	DatasetEventNoUsableUpdate
	DatasetEventHandlerSucceeded
	DatasetEventUpdateFailed
	DatasetEventPersisted
	DatasetEventNoResolvedPrediction
	DatasetEventSuppressed
	DatasetEventCachedMiss
	DatasetEventLookupFailed
	DatasetEventSuperseded
)

// DatasetProcessing is cumulative, process-local journey event telemetry keyed
// by the source dataset ID. It lets operators distinguish queue delivery,
// matching, and persistence outcomes without storing trip-level identifiers.
type DatasetProcessing struct {
	LookupFailed         int64 `json:"lookup_failed"`
	CachedMiss           int64 `json:"cached_miss"`
	Suppressed           int64 `json:"suppressed"`
	Received             int64 `json:"received"`
	Stale                int64 `json:"stale"`
	Matched              int64 `json:"matched"`
	Unmatched            int64 `json:"unmatched"`
	NoUsableUpdate       int64 `json:"no_usable_update"`
	HandlerSucceeded     int64 `json:"handler_succeeded"`
	UpdateFailed         int64 `json:"update_failed"`
	Persisted            int64 `json:"persisted"`
	NoResolvedPrediction int64 `json:"no_resolved_prediction"`
	Superseded           int64 `json:"superseded"`
}

type datasetProcessingCounters struct {
	lookupFailed                                   atomic.Int64
	cachedMiss                                     atomic.Int64
	suppressed                                     atomic.Int64
	received, stale, matched, unmatched            atomic.Int64
	noUsableUpdate, handlerSucceeded, updateFailed atomic.Int64
	persisted, noResolvedPrediction, superseded    atomic.Int64
}

const maxDatasetProcessingEntries = 1024

var datasetProcessingCountersByID = struct {
	sync.RWMutex
	entries map[string]*datasetProcessingCounters
	omitted atomic.Int64
}{entries: make(map[string]*datasetProcessingCounters)}

// RecordDatasetProcessing increments a bounded per-dataset journey counter.
func RecordDatasetProcessing(datasetID string, outcome DatasetProcessingOutcome) {
	if datasetID == "" {
		return
	}
	datasetProcessingCountersByID.RLock()
	counters := datasetProcessingCountersByID.entries[datasetID]
	datasetProcessingCountersByID.RUnlock()
	if counters == nil {
		datasetProcessingCountersByID.Lock()
		counters = datasetProcessingCountersByID.entries[datasetID]
		if counters == nil {
			if len(datasetProcessingCountersByID.entries) >= maxDatasetProcessingEntries {
				datasetProcessingCountersByID.omitted.Add(1)
				datasetProcessingCountersByID.Unlock()
				return
			}
			counters = &datasetProcessingCounters{}
			datasetProcessingCountersByID.entries[datasetID] = counters
		}
		datasetProcessingCountersByID.Unlock()
	}

	switch outcome {
	case DatasetEventReceived:
		counters.received.Add(1)
	case DatasetEventStale:
		counters.stale.Add(1)
	case DatasetEventMatched:
		counters.matched.Add(1)
	case DatasetEventUnmatched:
		counters.unmatched.Add(1)
	case DatasetEventNoUsableUpdate:
		counters.noUsableUpdate.Add(1)
	case DatasetEventHandlerSucceeded:
		counters.handlerSucceeded.Add(1)
	case DatasetEventUpdateFailed:
		counters.updateFailed.Add(1)
	case DatasetEventPersisted:
		counters.persisted.Add(1)
	case DatasetEventNoResolvedPrediction:
		counters.noResolvedPrediction.Add(1)
	case DatasetEventSuppressed:
		counters.suppressed.Add(1)
	case DatasetEventCachedMiss:
		counters.cachedMiss.Add(1)
	case DatasetEventLookupFailed:
		counters.lookupFailed.Add(1)
	case DatasetEventSuperseded:
		counters.superseded.Add(1)
	}
}

func datasetProcessingSnapshot() map[string]DatasetProcessing {
	datasetProcessingCountersByID.RLock()
	defer datasetProcessingCountersByID.RUnlock()

	result := make(map[string]DatasetProcessing, len(datasetProcessingCountersByID.entries))
	for datasetID, counters := range datasetProcessingCountersByID.entries {
		result[datasetID] = DatasetProcessing{
			LookupFailed: counters.lookupFailed.Load(),
			CachedMiss:   counters.cachedMiss.Load(),
			Suppressed:   counters.suppressed.Load(),
			Received:     counters.received.Load(), Stale: counters.stale.Load(),
			Matched: counters.matched.Load(), Unmatched: counters.unmatched.Load(),
			NoUsableUpdate: counters.noUsableUpdate.Load(), HandlerSucceeded: counters.handlerSucceeded.Load(),
			UpdateFailed: counters.updateFailed.Load(), Persisted: counters.persisted.Load(),
			NoResolvedPrediction: counters.noResolvedPrediction.Load(), Superseded: counters.superseded.Load(),
		}
	}
	return result
}

func Snapshot() Report {
	r := Report{
		Stages: map[string]Timing{}, Counters: map[string]int64{},
		DatasetProcessing:     datasetProcessingSnapshot(),
		DatasetMetricsOmitted: datasetProcessingCountersByID.omitted.Load(),
		HandledEventAge:       ageTiming(&age), QueueWaitAge: ageTiming(&queueWaitAge),
		LastHandledUnixMS: progress.Load(), CommittedEventAge: ageTiming(&committedAge),
	}
	for i, name := range names {
		r.Stages[name] = timing(&stages[i])
	}
	for i, name := range counterNames {
		r.Counters[name] = counters[i].Load()
	}
	r.TrackedJourneyLoads = trackedJourneyLoadSample()
	r.SiriMatching = make(map[string]SiriFallbackReport, len(siriFallbackNames))
	for i, name := range siriFallbackNames {
		m := &siriFallbacks[i]
		report := SiriFallbackReport{
			Lookup: timing(&m.lookup), Narrowing: timing(&m.narrowing),
			Candidates: m.candidates.Load(), Available: m.available.Load(), Matches: m.matches.Load(),
		}
		if SiriFallback(i) == SiriStops {
			report.LookupBuckets = siriStopBuckets()
		}
		r.SiriMatching[name] = report
	}
	return r
}

type consumerProgress struct{ started, finished, batches atomic.Int64 }

var consumers atomic.Pointer[[]consumerProgress]

func ConfigureConsumers(count int) {
	workers := make([]consumerProgress, count)
	consumers.Store(&workers)
}

func BatchStarted(id int) {
	if workers := consumers.Load(); workers != nil && id >= 0 && id < len(*workers) {
		(*workers)[id].started.Store(time.Now().UnixMilli())
	}
}
func BatchFinished(id int) {
	if workers := consumers.Load(); workers != nil && id >= 0 && id < len(*workers) {
		(*workers)[id].finished.Store(time.Now().UnixMilli())
		(*workers)[id].batches.Add(1)
	}
}

type ConsumerProgress struct {
	ID                 int   `json:"id"`
	LastStartedUnixMS  int64 `json:"last_started_unix_ms"`
	LastFinishedUnixMS int64 `json:"last_finished_unix_ms"`
	Batches            int64 `json:"batches"`
}

func Progress() []ConsumerProgress {
	workers := consumers.Load()
	if workers == nil {
		return []ConsumerProgress{}
	}
	result := make([]ConsumerProgress, len(*workers))
	for i := range *workers {
		c := &(*workers)[i]
		result[i] = ConsumerProgress{i, c.started.Load(), c.finished.Load(), c.batches.Load()}
	}
	return result
}

// Commit means the trip snapshot or location write returned success. It does
// not imply atomic location/history/event publication (covered by Set L).
func CommittedEvent(recorded time.Time) {
	recordAge(&committedAge, recorded)
}

// Event ages can span days during replay; milliseconds avoid overflowing totals
// after only ~100,000 day-old observations. Stage timings remain nanoseconds.
type AgeTiming struct {
	Count   int64 `json:"count"`
	TotalMS int64 `json:"total_ms"`
	MaxMS   int64 `json:"max_ms"`
}

func ageTiming(m *measurement) AgeTiming {
	return AgeTiming{m.count.Load(), m.total.Load(), m.max.Load()}
}
