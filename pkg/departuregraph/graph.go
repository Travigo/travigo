package departuregraph

import (
	"context"
	"fmt"
	"math"
	"math/bits"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"golang.org/x/sync/singleflight"
)

const snapshotVersion = 12

const journeyUsesGTFSClock uint8 = 1 << 1

const (
	maximumPendingStopFills     = 4096
	asyncFillInsertionBatchSize = 64
)

type stringID uint32
type journeyID uint32
type dayKey int32

type journeyKey struct {
	PrimaryID stringID
}

type journeyDayKey struct {
	Day     dayKey
	Journey journeyID
}

type bucketKey struct {
	Day     dayKey
	StopRef stringID
}

type departureBucket struct {
	DepartureStart uint32
	DepartureCount uint32
	GroupStart     uint32
	GroupCount     uint32
}

type patternDepartureGroup struct {
	Pattern    uint32
	IndexStart uint32
	IndexCount uint32
}

// departureEntry packs the journey, boarding path and departure time into one
// word. The previous index stored only a journey ID, forcing every planner and
// board lookup to scan that journey's entire path again to rediscover where it
// boarded.
type departureEntry uint64

const (
	departureJourneyBits = 28
	departurePathBits    = 16
	departureTimeBits    = 20
	departureTimeBias    = 1 << (departureTimeBits - 1)
	departureJourneyMask = 1<<departureJourneyBits - 1
	departurePathMask    = 1<<departurePathBits - 1
	departureTimeMask    = 1<<departureTimeBits - 1
)

func packDepartureEntry(journey journeyID, pathIndex uint32, departureSeconds int32) (departureEntry, bool) {
	encodedTime := int64(departureSeconds) + departureTimeBias
	if uint64(journey) > departureJourneyMask || uint64(pathIndex) > departurePathMask || encodedTime < 0 || encodedTime > departureTimeMask {
		return 0, false
	}
	return departureEntry(uint64(journey)<<uint(departurePathBits+departureTimeBits) |
		uint64(pathIndex)<<departureTimeBits | uint64(encodedTime)), true
}

func (entry departureEntry) journey() journeyID {
	return journeyID(uint64(entry) >> uint(departurePathBits+departureTimeBits))
}

func (entry departureEntry) pathIndex() uint32 {
	return uint32(uint64(entry)>>departureTimeBits) & departurePathMask
}

func (entry departureEntry) departureSeconds() int32 {
	return int32(uint64(entry)&departureTimeMask) - departureTimeBias
}

type journeyRecord struct {
	PrimaryID          stringID
	ServiceRef         stringID
	OperatorRef        stringID
	DepartureTimezone  stringID
	DestinationDisplay stringID
	DatasetID          stringID
	BlockNumber        stringID
	DepartureSeconds   int32
	InitialArrival     int32
	PathStart          uint32
	TemplateStart      uint32
	PathCount          uint32
	ReplacementStart   uint32
	ReplacementCount   uint32
	Flags              uint8
}

type pathTemplateRecord struct {
	OriginStopRef       stringID
	DestinationStopRef  stringID
	OriginPlatform      stringID
	DestinationDisplay  stringID
	OriginActivity      uint8
	DestinationActivity uint8
}

type pathTimeRecord struct {
	OriginDeparture    int32
	DestinationArrival int32
}

// Legacy v1-v9 snapshot record format retained for backwards-compatible decode.
type pathRecord struct {
	OriginStopRef       stringID
	DestinationStopRef  stringID
	OriginPlatform      stringID
	DestinationDisplay  stringID
	OriginDeparture     int32
	DestinationArrival  int32
	OriginActivity      uint8
	DestinationActivity uint8
}

type staticPatternRecord struct {
	StopStart  uint32
	StopCount  uint32
	ServiceRef stringID
}

type graphData struct {
	amendments atomic.Pointer[planAmendments]
	mu         sync.RWMutex
	// Checkpoints retain immutable array prefixes. Appends can continue, while
	// compaction and topology replacement wait here before taking mu.
	pendingGTFSClocks   []uint64
	checkpointMu        sync.RWMutex
	lastStats           atomic.Pointer[Stats]
	fillGeneration      atomic.Uint64
	rejectedJourneyDays uint64
	DatasetVersions     map[string]datasetStamp
	FullRevision        int64
	TopologyVersion     topologyStamp
	VersionsReady       bool

	StringData              []byte
	StringOffsets           []uint32
	StringIDs               map[string]stringID
	StopIDs                 map[string]stringID
	StopIdentifiers         []stopIdentifierRecord
	StopIndexByStringID     []uint32
	Stops                   []stopRecord
	StopAliasOffsets        []uint32
	StopAliases             []stringID
	StopGrid                map[spatialCell][]uint32
	TransferOffsets         []uint32
	Transfers               []transferRecord
	TransferRestrictions    []transferRestriction
	TopologyReady           bool
	ReverseTransferOffsets  []uint32
	ReverseTransferOrigins  []uint32
	ArrivalPatternOffsets   []uint32
	ArrivalPatterns         []uint64
	StaticPatterns          []staticPatternRecord
	StaticPatternStops      []uint32
	JourneyPatterns         []uint32
	PatternDepartureGroups  []patternDepartureGroup
	PatternDepartureIndexes []uint32
	PatternIndexes8         []uint8
	PatternIndexes16        []uint16
	StaticRoutingReady      bool
	Journeys                []journeyRecord
	PathTemplates           []pathTemplateRecord
	PathTimes               []pathTimeRecord
	Replacements            []stringID
	JourneyIDs              map[journeyKey]journeyID
	TemplateHashes          map[uint64][]uint32
	DayJourneyBits          map[dayKey][]uint64
	DepartureBuckets        map[bucketKey]departureBucket
	FlatDepartures          []departureEntry
	Departures              map[bucketKey][]departureEntry
	CompleteStops           map[bucketKey]bool
	CompleteDays            map[dayKey]bool
	ScanDays                []dayKey
	ScanCursor              string
	ScanProcessed           int64
	ScanActive              int64

	IncomingJourneyStateStops []bool

	corridorMu    sync.Mutex
	corridors     map[corridorKey]*corridorCacheEntry
	corridorClock uint64
}

type Loader interface {
	LoadStopJourneys(ctx context.Context, stopRefs []string, serviceDate time.Time) ([]*ctdf.Journey, error)
	ScanJourneys(ctx context.Context, serviceDates []time.Time, after string, visit func(*ctdf.Journey, string) error) error
}

// TopologyLoader supplies the non-timetable edges and canonical stop nodes used
// by the in-memory journey planner. Implementations load this once per graph
// generation; planning requests never query the backing database.
type TopologyLoader interface {
	ScanStops(ctx context.Context, visit func(*ctdf.Stop) error) error
	ScanTransfers(ctx context.Context, visit func(*ctdf.StopTransfer) error) error
}

type JourneyCounter interface {
	JourneyCount(ctx context.Context, serviceDates []time.Time) (int64, error)
}

// Provider is the query boundary used by departure-board consumers. Graph
// implements it in the graph service and Client implements it in web-api.
type Provider interface {
	JourneysForStopWindow(ctx context.Context, stop *ctdf.Stop, serviceDate time.Time, notBefore time.Time, limit int) ([]*ctdf.Journey, error)
}

type Config struct {
	Enabled           bool
	SnapshotPath      string
	BackgroundEnabled bool
	DaysBehind        int
	DaysAhead         int
	BatchSize         int
	BatchPause        time.Duration
	InitialBuildDelay time.Duration
	RefreshInterval   time.Duration
	RetryInterval     time.Duration
	SnapshotInterval  time.Duration
}

func DefaultConfig() Config {
	return Config{
		Enabled:           true,
		BackgroundEnabled: true,
		DaysBehind:        1,
		DaysAhead:         1,
		BatchSize:         1000,
		BatchPause:        250 * time.Millisecond,
		InitialBuildDelay: 30 * time.Second,
		RefreshInterval:   24 * time.Hour,
		RetryInterval:     time.Minute,
		SnapshotInterval:  15 * time.Minute,
	}
}

func ConfigFromEnvironment(env map[string]string) Config {
	config := DefaultConfig()
	config.Enabled = envBool(env, "TRAVIGO_DEPARTURE_GRAPH_ENABLED", config.Enabled)
	config.BackgroundEnabled = envBool(env, "TRAVIGO_DEPARTURE_GRAPH_BACKGROUND_ENABLED", config.BackgroundEnabled)
	config.SnapshotPath = strings.TrimSpace(env["TRAVIGO_DEPARTURE_GRAPH_SNAPSHOT_PATH"])
	config.DaysBehind = envInt(env, "TRAVIGO_DEPARTURE_GRAPH_DAYS_BEHIND", config.DaysBehind)
	config.DaysAhead = envInt(env, "TRAVIGO_DEPARTURE_GRAPH_DAYS_AHEAD", config.DaysAhead)
	config.BatchSize = envInt(env, "TRAVIGO_DEPARTURE_GRAPH_BATCH_SIZE", config.BatchSize)
	config.BatchPause = envDuration(env, "TRAVIGO_DEPARTURE_GRAPH_BATCH_PAUSE", config.BatchPause)
	config.InitialBuildDelay = envDuration(env, "TRAVIGO_DEPARTURE_GRAPH_INITIAL_BUILD_DELAY", config.InitialBuildDelay)
	config.RefreshInterval = envDuration(env, "TRAVIGO_DEPARTURE_GRAPH_REFRESH_INTERVAL", config.RefreshInterval)
	config.RetryInterval = envDuration(env, "TRAVIGO_DEPARTURE_GRAPH_RETRY_INTERVAL", config.RetryInterval)
	config.SnapshotInterval = envDuration(env, "TRAVIGO_DEPARTURE_GRAPH_SNAPSHOT_INTERVAL", config.SnapshotInterval)
	if config.DaysBehind < 0 {
		config.DaysBehind = 0
	}
	if config.DaysAhead < 0 {
		config.DaysAhead = 0
	}
	if config.BatchSize <= 0 {
		config.BatchSize = 1000
	}
	if config.RefreshInterval <= 0 {
		config.RefreshInterval = 24 * time.Hour
	}
	if config.RetryInterval <= 0 {
		config.RetryInterval = time.Minute
	}
	if config.SnapshotInterval <= 0 {
		config.SnapshotInterval = 15 * time.Minute
	}
	return config
}

type Graph struct {
	loader Loader
	config Config

	current atomic.Pointer[graphData]
	fills   singleflight.Group
	pending sync.Map
	metrics graphMetrics

	// Owned by the single background rebuild loop.
	refresh refreshWindow

	snapshotMu          sync.Mutex
	completeSnapshot    atomic.Bool
	snapshotRevision    atomic.Uint64
	snapshotSaved       atomic.Uint64
	fillQueueMu         sync.Mutex
	fillQueue           []*pendingStopFill
	fillWorkerRunning   bool
	beforeApplyLazyFill func()
}

func New(loader Loader, config Config) *Graph {
	defaults := DefaultConfig()
	if config.BatchSize <= 0 {
		config.BatchSize = defaults.BatchSize
	}
	if config.RefreshInterval <= 0 {
		config.RefreshInterval = defaults.RefreshInterval
	}
	if config.RetryInterval <= 0 {
		config.RetryInterval = defaults.RetryInterval
	}
	if config.SnapshotInterval <= 0 {
		config.SnapshotInterval = defaults.SnapshotInterval
	}
	graph := &Graph{loader: loader, config: config}
	graph.current.Store(newGraphData())
	return graph
}

func newGraphData() *graphData {
	return &graphData{
		StringOffsets:  []uint32{0, 0},
		StringIDs:      map[string]stringID{"": 0},
		StopIDs:        map[string]stringID{"": 0},
		StopGrid:       map[spatialCell][]uint32{},
		JourneyIDs:     map[journeyKey]journeyID{},
		TemplateHashes: map[uint64][]uint32{},
		DayJourneyBits: map[dayKey][]uint64{},
		Departures:     map[bucketKey][]departureEntry{},
		CompleteStops:  map[bucketKey]bool{},
		CompleteDays:   map[dayKey]bool{},
	}
}

func (g *Graph) Start(ctx context.Context) {
	if g == nil || !g.config.Enabled {
		return
	}
	restored := false
	if g.config.SnapshotPath != "" {
		if err := g.restoreTracked(g.config.SnapshotPath); err != nil {
			log.Warn().Err(err).Str("path", g.config.SnapshotPath).Msg("Departure graph snapshot restore failed; continuing with lazy fills")
		} else {
			restored = g.Stats().Journeys > 0 && g.current.Load().topologyReady()
		}
	}
	go g.run(ctx, restored)
	if _, ok := g.loader.(MongoLoader); ok {
		go g.pollAmendments(ctx)
	}
	if g.config.SnapshotPath != "" {
		go g.runSnapshotter(ctx)
	}
}

func (g *Graph) runSnapshotter(ctx context.Context) {
	ticker := time.NewTicker(g.config.SnapshotInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := g.Save(); err != nil {
				log.Error().Err(err).Str("path", g.config.SnapshotPath).Msg("Departure graph checkpoint save failed")
			}
		}
	}
}

func (g *Graph) run(ctx context.Context, restored bool) {
	if !g.config.BackgroundEnabled || g.loader == nil {
		return
	}
	delay := g.config.InitialBuildDelay
	if g.Stats().Journeys > 0 && !g.current.Load().topologyReady() {
		delay = 0
	}
	if restored && g.current.Load().coversRolling(time.Now(), g.config.DaysBehind, g.config.DaysAhead) {
		delay = g.config.RefreshInterval
		if _, ok := g.loader.(versionedLoader); ok {
			delay = min(delay, datasetVersionCheckInterval)
		}
	}
	if delay > 0 {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}

	for {
		started := time.Now()
		err := g.rebuildRolling(ctx, time.Now())
		if err != nil && ctx.Err() == nil {
			log.Error().Err(err).Dur("retry_in", g.config.RetryInterval).Msg("Departure graph background rebuild failed")
			if g.config.SnapshotPath != "" {
				if snapshotErr := g.Save(); snapshotErr != nil {
					log.Error().Err(snapshotErr).Str("path", g.config.SnapshotPath).Msg("Departure graph failed-build checkpoint save failed")
				}
			}
		}
		wait := g.waitAfterBuild(err, time.Since(started))
		if wait < time.Minute {
			wait = time.Minute
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (g *Graph) waitAfterBuild(err error, duration time.Duration) time.Duration {
	if err != nil {
		return g.config.RetryInterval
	}
	wait := g.config.RefreshInterval - duration
	if _, ok := g.loader.(versionedLoader); ok {
		return min(wait, datasetVersionCheckInterval)
	}
	return wait
}

type pendingStopFill struct {
	data       *graphData
	generation uint64
	fillKey    string
	day        dayKey
	canonical  string
	journeys   []*ctdf.Journey
}

func (g *Graph) JourneysForStop(ctx context.Context, stop *ctdf.Stop, serviceDate time.Time) ([]*ctdf.Journey, error) {
	return g.JourneysForStopWindow(ctx, stop, serviceDate, time.Time{}, 0)
}

func (g *Graph) JourneysForStopWindow(ctx context.Context, stop *ctdf.Stop, serviceDate time.Time, notBefore time.Time, limit int) ([]*ctdf.Journey, error) {
	return g.journeysForStopWindow(ctx, stop, serviceDate, notBefore, limit)
}

func (g *Graph) journeysForStopWindow(ctx context.Context, stop *ctdf.Stop, serviceDate time.Time, notBefore time.Time, limit int) ([]*ctdf.Journey, error) {
	if g == nil || g.loader == nil || stop == nil {
		return nil, fmt.Errorf("departure graph is not configured")
	}
	if limit < 0 {
		limit = 0
	}

	day := makeDayKey(serviceDate)
	data := g.current.Load()
	stopRefs := stop.GetAllStopIDs()
	if len(stopRefs) == 0 {
		return nil, nil
	}
	if _, versioned := g.loader.(versionedLoader); versioned {
		if !data.mu.TryRLock() {
			journeys, err := g.loader.LoadStopJourneys(ctx, stopRefs, serviceDate)
			return filterJourneyWindow(journeys, stopRefs, serviceDate, notBefore, limit), err
		}
		ready := data.VersionsReady
		data.mu.RUnlock()
		if !ready {
			journeys, err := g.loader.LoadStopJourneys(ctx, stopRefs, serviceDate)
			return filterJourneyWindow(journeys, stopRefs, serviceDate, notBefore, limit), err
		}
	}
	canonical := stop.PrimaryIdentifier
	if canonical == "" {
		canonical = stopRefs[0]
	}
	complete := data.stopComplete(day, canonical)
	g.metrics.lookup(complete)
	if complete {
		return data.materializeStopWindow(day, stopRefs, notBefore, limit), nil
	}

	generation := data.fillGeneration.Load()
	fillKey := fmt.Sprintf("%p/%d/%d\x00%s", data, generation, day, canonical)
	if pending, exists := g.pending.Load(fillKey); exists {
		if data.fillGeneration.Load() != generation {
			return g.journeysForStopWindow(ctx, stop, serviceDate, notBefore, limit)
		}
		return filterJourneyWindow(pending.(*pendingStopFill).journeys, stopRefs, serviceDate, notBefore, limit), nil
	}

	// Performance Review [Set E] [PR071] [P2] (indexing): Coalesced callers synchronously wait on
	// Do even after their own context expires, while the first caller's context owns
	// the shared database load. Separate a bounded fill lifetime from each waiter's
	// cancellation (for example DoChan plus select), so one cancelled request neither
	// fails healthy followers nor leaves cancelled followers occupying handlers.
	value, err, _ := g.fills.Do(fillKey, func() (any, error) {
		active := g.current.Load()
		if active.stopComplete(day, canonical) {
			return nil, nil
		}
		if pending, exists := g.pending.Load(fillKey); exists {
			return pending, nil
		}
		started := g.metrics.beginLazyFill()
		var fillErr error
		defer func() { g.metrics.finishLazyFill(started, fillErr) }()
		journeys, fillErr := g.loader.LoadStopJourneys(ctx, stopRefs, serviceDate)
		if fillErr != nil {
			return nil, fillErr
		}
		pending := &pendingStopFill{
			data:       data,
			generation: generation,
			fillKey:    fillKey,
			day:        day,
			canonical:  canonical,
			journeys:   journeys,
		}
		g.pending.Store(fillKey, pending)
		g.enqueuePendingStopFill(pending)
		return pending, nil
	})
	if err != nil {
		return nil, err
	}
	if g.current.Load() != data || data.fillGeneration.Load() != generation {
		return g.journeysForStopWindow(ctx, stop, serviceDate, notBefore, limit)
	}
	if value != nil {
		return filterJourneyWindow(value.(*pendingStopFill).journeys, stopRefs, serviceDate, notBefore, limit), nil
	}

	return g.current.Load().materializeStopWindow(day, stopRefs, notBefore, limit), nil
}

func (g *Graph) enqueuePendingStopFill(pending *pendingStopFill) {
	g.fillQueueMu.Lock()
	if len(g.fillQueue) >= maximumPendingStopFills {
		g.fillQueueMu.Unlock()
		g.pending.Delete(pending.fillKey)
		log.Warn().
			Str("stop", pending.canonical).
			Str("service_date", dayKeyDate(pending.day, time.UTC).Format(ctdf.YearMonthDayFormat)).
			Msg("Departure graph asynchronous fill queue is full; skipping insertion")
		return
	}
	g.fillQueue = append(g.fillQueue, pending)
	if g.fillWorkerRunning {
		g.fillQueueMu.Unlock()
		return
	}
	g.fillWorkerRunning = true
	g.fillQueueMu.Unlock()
	go g.runPendingStopFills()
}

func (g *Graph) runPendingStopFills() {
	for {
		g.fillQueueMu.Lock()
		if len(g.fillQueue) == 0 {
			g.fillQueue = g.fillQueue[:0]
			g.fillWorkerRunning = false
			g.fillQueueMu.Unlock()
			g.current.Load().sealIfComplete()
			return
		}
		pending := g.fillQueue[0]
		g.fillQueue[0] = nil
		g.fillQueue = g.fillQueue[1:]
		if len(g.fillQueue) == 0 {
			g.fillQueue = g.fillQueue[:0]
		}
		g.fillQueueMu.Unlock()

		g.applyPendingStopFill(pending)
	}
}

func (g *Graph) applyPendingStopFill(pending *pendingStopFill) {
	defer g.pending.Delete(pending.fillKey)
	if g.beforeApplyLazyFill != nil {
		g.beforeApplyLazyFill()
	}
	active := g.current.Load()
	if pending.data != nil && pending.data != active {
		return
	}
	active.checkpointMu.RLock()
	defer active.checkpointMu.RUnlock()
	if pending.generation != active.fillGeneration.Load() {
		return
	}
	if active.stopComplete(pending.day, pending.canonical) {
		return
	}
	for start := 0; start < len(pending.journeys); start += asyncFillInsertionBatchSize {
		end := start + asyncFillInsertionBatchSize
		if end > len(pending.journeys) {
			end = len(pending.journeys)
		}
		active.addJourneys(pending.day, pending.journeys[start:end])
	}
	active.markStopComplete(pending.day, pending.canonical)
	if !g.completeSnapshot.Load() || active.tracksRollingDay(pending.day) {
		g.snapshotRevision.Add(1)
	}
	log.Debug().
		Str("stop", pending.canonical).
		Str("service_date", dayKeyDate(pending.day, time.UTC).Format(ctdf.YearMonthDayFormat)).
		Int("journeys", len(pending.journeys)).
		Msg("Departure graph filled requested stop")
}

func (g *Graph) rebuildRollingData(ctx context.Context, now time.Time) (err error) {
	g.snapshotRevision.Add(1)
	dates := rollingDates(now, g.config.DaysBehind, g.config.DaysAhead)
	next := g.current.Load()
	configured, matching, cursor, processed, active := next.scanState(dates)
	if configured && !matching {
		// A stale partial refresh must not replace the last complete generation.
		// Discard only its progress marker; appended journey records are compacted
		// after the next successful rolling scan.
		cursor, processed, active = "", 0, 0
	}
	if !configured || !matching {
		next.setScanProgress(dates, cursor, processed, active)
	}
	g.metrics.build.begin(processed, active)
	defer func() { g.metrics.build.finish(err) }()
	// Performance Review [Set I] [PR072] [P1] (indexing): Valid topology is reused after
	// a successful load/restore. Stop aliases, coordinates and transfer changes from
	// later imports therefore never refresh, even as journey days advance. Track
	// stop/transfer dataset generations separately and republish their dependent
	// routing indexes consistently when those inputs change.
	if !next.topologyReady() {
		if topologyLoader, ok := g.loader.(TopologyLoader); ok {
			if err := next.loadTopology(ctx, topologyLoader); err != nil {
				return err
			}
		}
	}
	// Performance Review [Set I] [PR073] [P1] (indexing): A successful refresh only scans dates not
	// already in CompleteDays. Updating/removing/adding timetables for an existing
	// complete date has no effect; a same-day rebuild can report success with no
	// refreshed journeys. Scope completeness and scan cursors to the published
	// timetable generation, and replace affected day indexes when that generation
	// changes instead of treating completion as permanent freshness.
	missingDates := next.missingRollingDates(dates)
	if counter, ok := g.loader.(JourneyCounter); ok {
		if total, countErr := counter.JourneyCount(ctx, missingDates); countErr == nil {
			g.metrics.build.setEstimatedJourneys(total)
		}
	}
	processedThisRun := int64(0)
	latestCursor := cursor
	started := time.Now()
	err = g.loader.ScanJourneys(ctx, missingDates, cursor, func(journey *ctdf.Journey, journeyCursor string) error {
		processed++
		processedThisRun++
		activeForJourney := int64(0)
		if journey != nil && journey.Availability != nil {
			for _, serviceDate := range missingDates {
				if journey.Availability.MatchDate(serviceDate) {
					if next.addJourney(makeDayKey(serviceDate), journey) {
						activeForJourney++
					}
				}
			}
		}
		active += activeForJourney
		g.metrics.build.scanned(activeForJourney)
		latestCursor = journeyCursor
		if processedThisRun%int64(g.config.BatchSize) == 0 {
			next.setScanProgress(dates, latestCursor, processed, active)
		}
		if processedThisRun%int64(g.config.BatchSize) == 0 && g.config.BatchPause > 0 {
			timer := time.NewTimer(g.config.BatchPause)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
		if processed%100000 == 0 {
			stats := next.stats()
			log.Info().
				Int64("scanned_journeys", processed).
				Int("stored_journeys", stats.Journeys).
				Int("stored_paths", stats.Paths).
				Msg("Departure graph background rebuild progress")
		}
		return nil
	})
	next.setScanProgress(dates, latestCursor, processed, active)
	if err != nil {
		return err
	}
	next.completeRollingScan(dates)

	stats := next.stats()
	if stats.RejectedJourneyDays > 0 {
		log.Warn().Uint64("rejected_journey_days", stats.RejectedJourneyDays).Msg("Departure graph has rejected journey-days with invalid path times")
	}
	log.Info().
		Int64("scanned_journeys", processed).
		Int64("scanned_this_run", processedThisRun).
		Int64("active_journey_days", active).
		Int("stored_journeys", stats.Journeys).
		Int("stored_paths", stats.Paths).
		Int("departure_buckets", stats.DepartureBuckets).
		Int("arrival_buckets", stats.ArrivalBuckets).
		Uint64("rejected_journey_days", stats.RejectedJourneyDays).
		Dur("duration", time.Since(started)).
		Msg("Departure graph rolling rebuild complete")
	return nil
}

func (d *graphData) coversRolling(now time.Time, behind int, ahead int) bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	for _, serviceDate := range rollingDates(now, behind, ahead) {
		if !d.CompleteDays[makeDayKey(serviceDate)] {
			return false
		}
	}
	return true
}

func (d *graphData) hasCompleteDays() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return len(d.CompleteDays) > 0
}

func (d *graphData) snapshotComplete() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.validTopologyLocked() && d.StaticRoutingReady && len(d.CompleteDays) > 0 && len(d.ScanDays) == 0 &&
		(d.DatasetVersions == nil || d.VersionsReady)
}

func (d *graphData) scanState(dates []time.Time) (configured bool, matching bool, cursor string, processed int64, active int64) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if len(d.ScanDays) == 0 {
		return false, false, "", 0, 0
	}
	if len(d.ScanDays) != len(dates) {
		return true, false, "", 0, 0
	}
	for index, serviceDate := range dates {
		if d.ScanDays[index] != makeDayKey(serviceDate) {
			return true, false, "", 0, 0
		}
	}
	return true, true, d.ScanCursor, d.ScanProcessed, d.ScanActive
}

func (d *graphData) setScanProgress(dates []time.Time, cursor string, processed int64, active int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.ScanDays = d.ScanDays[:0]
	for _, serviceDate := range dates {
		d.ScanDays = append(d.ScanDays, makeDayKey(serviceDate))
	}
	d.ScanCursor = cursor
	d.ScanProcessed = processed
	d.ScanActive = active
}

func (d *graphData) completeScan(dates []time.Time) {
	d.completeRollingScan(dates)
}

func (d *graphData) missingRollingDates(dates []time.Time) []time.Time {
	d.mu.RLock()
	defer d.mu.RUnlock()
	missing := make([]time.Time, 0, len(dates))
	for _, serviceDate := range dates {
		if !d.CompleteDays[makeDayKey(serviceDate)] {
			missing = append(missing, serviceDate)
		}
	}
	return missing
}

func (d *graphData) completeRollingScan(dates []time.Time) {
	d.checkpointMu.Lock()
	defer d.checkpointMu.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	keepDays := make(map[dayKey]bool, len(dates))
	newlyCompletedDays := make(map[dayKey]struct{}, len(dates))
	// Apply staged metadata only when checkpoint readers are excluded and
	// the routing partitions can be rebuilt before releasing the graph lock.
	for index, word := range d.pendingGTFSClocks {
		for word != 0 {
			journey := index*64 + bits.TrailingZeros64(word)
			d.Journeys[journey].Flags |= journeyUsesGTFSClock
			word &= word - 1
		}
	}
	d.pendingGTFSClocks = nil
	for _, serviceDate := range dates {
		day := makeDayKey(serviceDate)
		keepDays[day] = true
		if !d.CompleteDays[day] {
			newlyCompletedDays[day] = struct{}{}
		}
		d.CompleteDays[day] = true
	}
	for day := range d.CompleteDays {
		if !keepDays[day] {
			delete(d.CompleteDays, day)
		}
	}
	d.clearStaticRoutingIndexesLocked()
	mergedBuckets := d.compactRollingDaysLocked(keepDays)
	// Existing completed-day buckets are already ordered. Compaction remaps live
	// journey IDs monotonically, preserving their tie order; only newly scanned
	// or merged buckets need sorting.
	d.sortDepartureBucketsLocked(newlyCompletedDays, mergedBuckets)
	d.ScanDays = nil
	d.ScanCursor = ""
	d.ScanProcessed = 0
	d.ScanActive = 0
	d.sealBuildIndexesLocked()
	d.buildStaticRoutingIndexesLocked()
}

func (d *graphData) sortDepartureBucketsLocked(days map[dayKey]struct{}, extraBuckets map[bucketKey]struct{}) {

	for key, bucket := range d.DepartureBuckets {
		if days != nil {
			_, sortDay := days[key.Day]
			_, sortBucket := extraBuckets[key]
			if !sortDay && !sortBucket {
				continue
			}
		}
		sortEntries(d.FlatDepartures[bucket.DepartureStart : bucket.DepartureStart+bucket.DepartureCount])
	}
	for key, entries := range d.Departures {
		if days != nil {
			if _, sortDay := days[key.Day]; !sortDay {
				continue
			}
		}
		sortEntries(entries)
		d.Departures[key] = entries
	}
}

func sortEntries(entries []departureEntry) {
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].departureSeconds() != entries[j].departureSeconds() {
			return entries[i].departureSeconds() < entries[j].departureSeconds()
		}
		if entries[i].journey() != entries[j].journey() {
			return entries[i].journey() < entries[j].journey()
		}
		return entries[i].pathIndex() < entries[j].pathIndex()
	})
}

func clipExact[T any](values []T) []T {
	if len(values) == 0 {
		return nil
	}
	if cap(values)-len(values) > cap(values)/6 {
		clipped := make([]T, len(values))
		copy(clipped, values)
		return clipped
	}
	return values
}

func (d *graphData) compactRollingDaysLocked(keepDays map[dayKey]bool) map[bucketKey]struct{} {
	return d.compactRollingDaysExcludingLocked(keepDays, 0, nil)
}

func (d *graphData) compactRollingDaysExcludingLocked(keepDays map[dayKey]bool, discardBefore int, discardDatasets map[string]struct{}) map[bucketKey]struct{} {
	// No more inserts before sealing. Drop construction maps before
	// allocating replacement arrays, retaining day bits until remapping.
	d.StringIDs, d.JourneyIDs, d.TemplateHashes = nil, nil, nil
	if len(d.Journeys) == 0 {
		d.pruneEmptyDayMapsLocked(keepDays)
		return nil
	}

	// Size the new flat array during the liveness pass. Counting the entire
	// old dataset as well as its replacement can require a second full copy.
	const (
		live      = 1
		discarded = 2
	)
	state := make([]uint8, len(d.Journeys))
	if len(discardDatasets) > 0 {
		for index := 0; index < discardBefore; index++ {
			if _, discard := discardDatasets[d.stringView(d.Journeys[index].DatasetID)]; discard {
				state[index] = discarded
			}
		}
	}
	totalDepartures, bucketCount := 0, 0
	markEntries := func(entries []departureEntry) {
		for _, entry := range entries {
			if j := int(entry.journey()); j < len(state) && state[j] != discarded {
				state[j] = live
				totalDepartures++
			}
		}
	}
	for key, bucket := range d.DepartureBuckets {
		if keepDays[key.Day] {
			markEntries(d.FlatDepartures[bucket.DepartureStart : bucket.DepartureStart+bucket.DepartureCount])
			bucketCount++
		}
	}
	for key, entries := range d.Departures {
		if keepDays[key.Day] {
			markEntries(entries)
			if _, exists := d.DepartureBuckets[key]; !exists {
				bucketCount++
			}
		}
	}
	for day, words := range d.DayJourneyBits {
		if !keepDays[day] {
			delete(d.DayJourneyBits, day)
			continue
		}
		for wordIndex, word := range words {
			for word != 0 {
				bit := bits.TrailingZeros64(word)
				j := wordIndex*64 + bit
				if j < len(state) && state[j] != discarded {
					state[j] = live
				}
				word &= word - 1
			}
		}
	}
	remap := make([]journeyID, len(d.Journeys))
	templateRemap := make(map[uint64]uint32)
	newTemplates := make([]pathTemplateRecord, 0, len(d.PathTemplates))
	nextJourney, nextTime, nextReplacement := 0, uint32(0), uint32(0)
	for oldIndex, record := range d.Journeys {
		if state[oldIndex] != live {
			continue
		}
		oldTimeStart := record.PathStart
		copy(d.PathTimes[nextTime:nextTime+record.PathCount], d.PathTimes[oldTimeStart:oldTimeStart+record.PathCount])
		record.PathStart = nextTime

		templateKey := uint64(record.TemplateStart)<<32 | uint64(record.PathCount)
		newTemplateStart, exists := templateRemap[templateKey]
		if !exists {
			newTemplateStart = uint32(len(newTemplates))
			newTemplates = append(newTemplates, d.PathTemplates[record.TemplateStart:record.TemplateStart+record.PathCount]...)
			templateRemap[templateKey] = newTemplateStart
		}
		record.TemplateStart = newTemplateStart

		oldReplacementStart := record.ReplacementStart
		copy(d.Replacements[nextReplacement:nextReplacement+record.ReplacementCount], d.Replacements[oldReplacementStart:oldReplacementStart+record.ReplacementCount])
		record.ReplacementStart = nextReplacement

		d.Journeys[nextJourney] = record
		remap[oldIndex] = journeyID(nextJourney)
		nextJourney++
		nextTime += record.PathCount
		nextReplacement += record.ReplacementCount
	}
	d.Journeys = clipExact(d.Journeys[:nextJourney])
	d.PathTimes = clipExact(d.PathTimes[:nextTime])
	d.PathTemplates = clipExact(newTemplates)
	d.Replacements = clipExact(d.Replacements[:nextReplacement])

	// Rebuild DayJourneyBits with remapped journey IDs for kept incomplete days.
	for day, words := range d.DayJourneyBits {
		if d.CompleteDays[day] {
			delete(d.DayJourneyBits, day)
			continue
		}
		newWords := make([]uint64, (nextJourney+63)/64)
		for wordIndex, word := range words {
			for word != 0 {
				bit := bits.TrailingZeros64(word)
				oldID := wordIndex*64 + bit
				if oldID < len(state) && state[oldID] == live {
					newID := int(remap[oldID])
					newWords[newID>>6] |= 1 << uint(newID&63)
				}
				word &= word - 1
			}
		}
		d.DayJourneyBits[day] = newWords
	}

	// Compact unused strings across all live structures.
	strRemap := d.compactStringsLocked(keepDays)
	remapStr := func(id stringID) stringID {
		if strRemap == nil || int(id) >= len(strRemap) {
			return id
		}
		return strRemap[id]
	}

	// Rebuild CompleteStops so expired map buckets are reclaimed.
	newCompleteStops := make(map[bucketKey]bool, len(d.CompleteStops))
	for key, complete := range d.CompleteStops {
		if complete && keepDays[key.Day] {
			newCompleteStops[bucketKey{Day: key.Day, StopRef: remapStr(key.StopRef)}] = true
		}
	}
	d.CompleteStops = newCompleteStops

	// Flatten all kept departures (existing CSR + newly scanned/lazy-filled) into
	// a single exact-fit FlatDepartures array and unified DepartureBuckets map.
	newBuckets := make(map[bucketKey]departureBucket, bucketCount)
	newFlat := make([]departureEntry, 0, totalDepartures)
	mergedBuckets := make(map[bucketKey]struct{})
	appendRemapped := func(entries []departureEntry) {
		for _, entry := range entries {
			oldID := int(entry.journey())
			if oldID >= len(remap) || state[oldID] != live {
				continue
			}
			if packed, ok := packDepartureEntry(remap[oldID], entry.pathIndex(), entry.departureSeconds()); ok {
				newFlat = append(newFlat, packed)
			}
		}
	}

	for oldKey, bucket := range d.DepartureBuckets {
		if !keepDays[oldKey.Day] {
			continue
		}
		start := uint32(len(newFlat))
		appendRemapped(d.FlatDepartures[bucket.DepartureStart : bucket.DepartureStart+bucket.DepartureCount])
		newKey := bucketKey{Day: oldKey.Day, StopRef: remapStr(oldKey.StopRef)}
		if extra, hasExtra := d.Departures[oldKey]; hasExtra {
			appendRemapped(extra)
			delete(d.Departures, oldKey)
			mergedBuckets[newKey] = struct{}{}
		}
		if count := uint32(len(newFlat)) - start; count > 0 {
			newBuckets[newKey] = departureBucket{DepartureStart: start, DepartureCount: count}
		}
	}
	for oldKey, entries := range d.Departures {
		if !keepDays[oldKey.Day] {
			continue
		}

		start := uint32(len(newFlat))
		appendRemapped(entries)
		if count := uint32(len(newFlat)) - start; count > 0 {
			newKey := bucketKey{Day: oldKey.Day, StopRef: remapStr(oldKey.StopRef)}
			newBuckets[newKey] = departureBucket{DepartureStart: start, DepartureCount: count}
			mergedBuckets[newKey] = struct{}{}
		}
	}
	d.DepartureBuckets = newBuckets
	d.FlatDepartures = clipExact(newFlat)
	d.Departures = nil
	d.TemplateHashes = nil
	return mergedBuckets
}

func (d *graphData) pruneEmptyDayMapsLocked(keepDays map[dayKey]bool) {
	for key := range d.Departures {
		if !keepDays[key.Day] {
			delete(d.Departures, key)
		}
	}
	newBuckets := make(map[bucketKey]departureBucket, len(d.DepartureBuckets))
	newFlat := make([]departureEntry, 0)
	for key, bucket := range d.DepartureBuckets {
		if !keepDays[key.Day] {
			continue
		}
		start := uint32(len(newFlat))
		newFlat = append(newFlat, d.FlatDepartures[bucket.DepartureStart:bucket.DepartureStart+bucket.DepartureCount]...)
		newBuckets[key] = departureBucket{DepartureStart: start, DepartureCount: bucket.DepartureCount}
	}
	d.DepartureBuckets = newBuckets
	d.FlatDepartures = clipExact(newFlat)
	for day := range d.DayJourneyBits {
		if !keepDays[day] {
			delete(d.DayJourneyBits, day)
		}
	}
	newComplete := make(map[bucketKey]bool, len(d.CompleteStops))
	for key, v := range d.CompleteStops {
		if v && keepDays[key.Day] {
			newComplete[key] = true
		}
	}
	d.CompleteStops = newComplete
}

func (d *graphData) compactStringsLocked(keepDays map[dayKey]bool) []stringID {
	total := d.stringCount()
	if total <= 1 {
		return nil
	}
	used := make([]uint64, (total+63)/64)
	mark := func(id stringID) {
		idx := int(id)
		if idx < total {
			used[idx>>6] |= 1 << uint(idx&63)
		}
	}
	mark(0)
	for _, stop := range d.Stops {
		mark(stop.PrimaryRef)
	}
	for _, ident := range d.StopIdentifiers {
		mark(ident.Identifier)
	}
	for _, alias := range d.StopAliases {
		mark(alias)
	}
	for _, tr := range d.TransferRestrictions {
		mark(tr.FromRouteRef)
		mark(tr.ToRouteRef)
		mark(tr.FromTripRef)
		mark(tr.ToTripRef)
	}
	for _, j := range d.Journeys {
		mark(j.PrimaryID)
		mark(j.ServiceRef)
		mark(j.OperatorRef)
		mark(j.DepartureTimezone)
		mark(j.DestinationDisplay)
		mark(j.DatasetID)
		mark(j.BlockNumber)
	}
	for _, tmpl := range d.PathTemplates {
		mark(tmpl.OriginStopRef)
		mark(tmpl.DestinationStopRef)
		mark(tmpl.OriginPlatform)
		mark(tmpl.DestinationDisplay)
	}
	for _, r := range d.Replacements {
		mark(r)
	}
	for key := range d.DepartureBuckets {
		if keepDays[key.Day] {
			mark(key.StopRef)
		}
	}
	for key := range d.Departures {
		if keepDays[key.Day] {
			mark(key.StopRef)
		}
	}
	for key := range d.CompleteStops {
		if keepDays[key.Day] {
			mark(key.StopRef)
		}
	}

	liveCount := 0
	liveBytes := 0
	for i := 0; i < total; i++ {
		if used[i>>6]&(1<<uint(i&63)) != 0 {
			liveCount++
			liveBytes += int(d.StringOffsets[i+1] - d.StringOffsets[i])
		}
	}
	if liveCount == total {
		return nil
	}

	strRemap := make([]stringID, total)
	newData := make([]byte, 0, liveBytes)
	newOffsets := make([]uint32, 1, liveCount+1)
	newID := stringID(0)
	for i := 0; i < total; i++ {
		if used[i>>6]&(1<<uint(i&63)) == 0 {
			continue
		}
		start, end := d.StringOffsets[i], d.StringOffsets[i+1]
		newData = append(newData, d.StringData[start:end]...)
		newOffsets = append(newOffsets, uint32(len(newData)))
		strRemap[i] = newID
		newID++
	}
	d.StringData = newData
	d.StringOffsets = newOffsets
	remap := func(id stringID) stringID {
		if int(id) >= len(strRemap) {
			return 0
		}
		return strRemap[id]
	}

	for i := range d.Stops {
		d.Stops[i].PrimaryRef = remap(d.Stops[i].PrimaryRef)
	}
	for i := range d.StopIdentifiers {
		d.StopIdentifiers[i].Identifier = remap(d.StopIdentifiers[i].Identifier)
	}
	for i := range d.StopAliases {
		d.StopAliases[i] = remap(d.StopAliases[i])
	}
	for i := range d.TransferRestrictions {
		d.TransferRestrictions[i].FromRouteRef = remap(d.TransferRestrictions[i].FromRouteRef)
		d.TransferRestrictions[i].ToRouteRef = remap(d.TransferRestrictions[i].ToRouteRef)
		d.TransferRestrictions[i].FromTripRef = remap(d.TransferRestrictions[i].FromTripRef)
		d.TransferRestrictions[i].ToTripRef = remap(d.TransferRestrictions[i].ToTripRef)
	}
	for i := range d.Journeys {
		d.Journeys[i].PrimaryID = remap(d.Journeys[i].PrimaryID)
		d.Journeys[i].ServiceRef = remap(d.Journeys[i].ServiceRef)
		d.Journeys[i].OperatorRef = remap(d.Journeys[i].OperatorRef)
		d.Journeys[i].DepartureTimezone = remap(d.Journeys[i].DepartureTimezone)
		d.Journeys[i].DestinationDisplay = remap(d.Journeys[i].DestinationDisplay)
		d.Journeys[i].DatasetID = remap(d.Journeys[i].DatasetID)
		d.Journeys[i].BlockNumber = remap(d.Journeys[i].BlockNumber)
	}
	for i := range d.PathTemplates {
		d.PathTemplates[i].OriginStopRef = remap(d.PathTemplates[i].OriginStopRef)
		d.PathTemplates[i].DestinationStopRef = remap(d.PathTemplates[i].DestinationStopRef)
		d.PathTemplates[i].OriginPlatform = remap(d.PathTemplates[i].OriginPlatform)
		d.PathTemplates[i].DestinationDisplay = remap(d.PathTemplates[i].DestinationDisplay)
	}
	for i := range d.Replacements {
		d.Replacements[i] = remap(d.Replacements[i])
	}

	newStopIDs := make(map[string]stringID, len(d.StopIDs))
	newStopIDs[""] = 0
	for k, oldID := range d.StopIDs {
		if oldID == 0 || int(oldID) >= total || used[int(oldID)>>6]&(1<<uint(int(oldID)&63)) == 0 {
			continue
		}
		newStopIDs[k] = strRemap[oldID]
	}
	d.StopIDs = newStopIDs
	d.buildStopIndexByStringIDLocked()
	d.StringIDs = nil
	return strRemap
}

func rollingDates(now time.Time, behind int, ahead int) []time.Time {
	today := ctdf.DateOf(now)
	dates := make([]time.Time, 0, behind+ahead+1)
	for offset := -behind; offset <= ahead; offset++ {
		dates = append(dates, today.AddDays(offset).Midnight(now.Location()))
	}
	return dates
}

func makeDayKey(value time.Time) dayKey {
	return dayKey(value.Year()*10000 + int(value.Month())*100 + value.Day())
}

func dayKeyDate(value dayKey, location *time.Location) time.Time {
	n := int(value)
	year := n / 10000
	month := time.Month((n / 100) % 100)
	day := n % 100
	date := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	if location == time.UTC {
		return date
	}
	return ctdf.DateOf(date).Midnight(location)
}

func serviceSeconds(value ctdf.ServiceTime) int32 {
	if value.IsZero() {
		return -1 << 31
	}
	return int32(value.Offset() / time.Second)
}

const serviceDaySeconds = 24 * 60 * 60

// CIF and some other wall-clock feeds wrap from 23:xx to 00:xx instead of
// encoding 24:xx. Unwrap the complete path, not just the boarding leg; a
// boarding after midnight still belongs to the day the journey started.
func orderedPathTimes(departure, arrival, previous int32, havePrevious bool) pathTimeRecord {
	if havePrevious && departure < previous {
		departure += ((previous - departure + serviceDaySeconds - 1) / serviceDaySeconds) * serviceDaySeconds
	}
	if arrival < departure {
		arrival += ((departure - arrival + serviceDaySeconds - 1) / serviceDaySeconds) * serviceDaySeconds
	}
	return pathTimeRecord{OriginDeparture: departure, DestinationArrival: arrival}
}

func serviceTime(seconds int32) ctdf.ServiceTime {
	if seconds == -1<<31 {
		return ctdf.ServiceTime{}
	}
	return ctdf.NewServiceTime(time.Duration(seconds) * time.Second)
}

const (
	activityPickup uint8 = 1 << iota
	activitySetdown
	activityPass
)

func canBoardAt(activity uint8) bool {
	return activity == 0 || activity&activityPickup != 0
}

func canAlightAt(activity uint8) bool {
	return activity == 0 || activity&activitySetdown != 0
}

func packActivities(values []ctdf.JourneyPathItemActivity) uint8 {
	var result uint8
	for _, value := range values {
		switch value {
		case ctdf.JourneyPathItemActivityPickup:
			result |= activityPickup
		case ctdf.JourneyPathItemActivitySetdown:
			result |= activitySetdown
		case ctdf.JourneyPathItemActivityPass:
			result |= activityPass
		}
	}
	return result
}

func unpackActivities(value uint8) []ctdf.JourneyPathItemActivity {
	result := make([]ctdf.JourneyPathItemActivity, 0, 3)
	if value&activityPickup != 0 {
		result = append(result, ctdf.JourneyPathItemActivityPickup)
	}
	if value&activitySetdown != 0 {
		result = append(result, ctdf.JourneyPathItemActivitySetdown)
	}
	if value&activityPass != 0 {
		result = append(result, ctdf.JourneyPathItemActivityPass)
	}
	return result
}

func (d *graphData) stringCount() int {
	if len(d.StringOffsets) <= 1 {
		return 0
	}
	return len(d.StringOffsets) - 1
}

func (d *graphData) intern(value string) stringID {
	if value == "" {
		return 0
	}
	if id, exists := d.StringIDs[value]; exists {
		return id
	}
	if len(d.StringOffsets) == 0 {
		d.StringOffsets = []uint32{0, 0}
	}
	id := stringID(len(d.StringOffsets) - 1)
	start := len(d.StringData)
	d.StringData = append(d.StringData, value...)
	d.StringOffsets = append(d.StringOffsets, uint32(len(d.StringData)))
	d.StringIDs[string(d.StringData[start:])] = id
	return id
}

func (d *graphData) internStop(value string) stringID {
	if value == "" {
		return 0
	}
	if id, exists := d.StopIDs[value]; exists {
		return id
	}
	id := d.intern(value)
	d.StopIDs[d.stringValue(id)] = id
	return id
}

// ensureBuildIndexesLocked restores the large lookup maps only when a sealed
// generation must accept a lazy fill or continue a later rolling build.
func (d *graphData) ensureBuildIndexesLocked() {
	d.ensureStringIndexLocked()
	if d.JourneyIDs == nil {
		d.JourneyIDs = make(map[journeyKey]journeyID, len(d.Journeys))
		for index, journey := range d.Journeys {
			d.JourneyIDs[journeyKey{PrimaryID: journey.PrimaryID}] = journeyID(index)
		}
	}
	if d.TemplateHashes == nil {
		d.TemplateHashes = make(map[uint64][]uint32)
		seen := make(map[uint64]struct{})
		for _, journey := range d.Journeys {
			key := uint64(journey.TemplateStart)<<32 | uint64(journey.PathCount)
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			if int(journey.TemplateStart+journey.PathCount) <= len(d.PathTemplates) {
				hash := hashPathTemplates(d.PathTemplates[journey.TemplateStart : journey.TemplateStart+journey.PathCount])
				d.TemplateHashes[hash] = append(d.TemplateHashes[hash], journey.TemplateStart)
			}
		}
	}
	if d.DayJourneyBits == nil {
		d.DayJourneyBits = map[dayKey][]uint64{}
	}
	if d.Departures == nil {
		d.Departures = map[bucketKey][]departureEntry{}
	}
}

func (d *graphData) ensureStringIndexLocked() {
	if d.StringIDs == nil {
		count := d.stringCount()
		d.StringIDs = make(map[string]stringID, count)
		for index := 0; index < count; index++ {
			d.StringIDs[d.stringView(stringID(index))] = stringID(index)
		}
	}
}

func (d *graphData) sealIfComplete() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.CompleteDays) > 0 && len(d.ScanDays) == 0 {
		d.sealBuildIndexesLocked()
	}
}

func (d *graphData) tracksRollingDay(day dayKey) bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.CompleteDays[day] {
		return true
	}
	return slices.Contains(d.ScanDays, day)
}

// sealBuildIndexesLocked releases construction-only maps after a complete
// scan. StopIDs remains as the small request-facing lookup. DayJourneyBits only
// retains incomplete lazy-filled days, so completed rolling days do not keep a
// second membership structure alongside the departure index.
func (d *graphData) sealBuildIndexesLocked() {
	for day := range d.DayJourneyBits {
		if d.CompleteDays[day] {
			delete(d.DayJourneyBits, day)
		}
	}
	if len(d.DayJourneyBits) == 0 {
		d.DayJourneyBits = nil
	}
	d.StringIDs = nil
	d.JourneyIDs = nil
	d.TemplateHashes = nil
}

// stringView returns a zero-copy string backed by StringData. Callers must hold
// d.mu and must not let the returned string escape the lock.
func (d *graphData) stringView(id stringID) string {
	idx := int(id)
	if idx+1 >= len(d.StringOffsets) {
		return ""
	}
	start, end := d.StringOffsets[idx], d.StringOffsets[idx+1]
	if start == end || int(end) > len(d.StringData) {
		return ""
	}
	return unsafe.String(&d.StringData[start], end-start)
}

func (d *graphData) stringValue(id stringID) string {
	idx := int(id)
	if idx+1 >= len(d.StringOffsets) {
		return ""
	}
	start, end := d.StringOffsets[idx], d.StringOffsets[idx+1]
	if start == end || int(end) > len(d.StringData) {
		return ""
	}
	return string(d.StringData[start:end])
}

func (d *graphData) hasJourneyOnDayLocked(day dayKey, id journeyID) bool {
	words := d.DayJourneyBits[day]
	word := int(id) >> 6
	return word < len(words) && words[word]&(1<<uint(id&63)) != 0
}

func (d *graphData) setJourneyOnDayLocked(day dayKey, id journeyID) {
	words := d.DayJourneyBits[day]
	word := int(id) >> 6
	if word >= len(words) {
		words = append(words, make([]uint64, word+1-len(words))...)
	}
	words[word] |= 1 << uint(id&63)
	d.DayJourneyBits[day] = words
}

func hashPathTemplates(records []pathTemplateRecord) uint64 {
	hash := uint64(1469598103934665603)
	for _, r := range records {
		hash ^= uint64(r.OriginStopRef) + 1
		hash *= 1099511628211
		hash ^= uint64(r.DestinationStopRef) + 1
		hash *= 1099511628211
		hash ^= uint64(r.OriginPlatform) + 1
		hash *= 1099511628211
		hash ^= uint64(r.DestinationDisplay) + 1
		hash *= 1099511628211
		hash ^= uint64(r.OriginActivity)<<8 | uint64(r.DestinationActivity) + 1
		hash *= 1099511628211
	}
	return hash
}

func equalPathTemplates(left, right []pathTemplateRecord) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

func (d *graphData) internPathTemplatesLocked(records []pathTemplateRecord) uint32 {
	count := uint32(len(records))
	hash := hashPathTemplates(records)
	for _, start := range d.TemplateHashes[hash] {
		if int(start+count) <= len(d.PathTemplates) && equalPathTemplates(d.PathTemplates[start:start+count], records) {
			return start
		}
	}
	start := uint32(len(d.PathTemplates))
	d.PathTemplates = append(d.PathTemplates, records...)
	d.TemplateHashes[hash] = append(d.TemplateHashes[hash], start)
	return start
}

func (d *graphData) addJourneys(day dayKey, journeys []*ctdf.Journey) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.CompleteDays[day] {
		return
	}
	for _, journey := range journeys {
		d.addJourneyLocked(day, journey)
	}
}

func (d *graphData) addJourney(day dayKey, journey *ctdf.Journey) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.addJourneyLocked(day, journey)
}

func (d *graphData) addJourneyLocked(day dayKey, journey *ctdf.Journey) bool {
	if journey == nil || journey.PrimaryIdentifier == "" || journey.Calls == nil {
		return false
	}
	// Validate before interning or retaining any part of a corrupt journey.
	index := 0
	var previousClock int32
	for origin, destination := range journey.LegCalls() {
		if origin == nil || destination == nil || origin.Departure.IsZero() || destination.Arrival.IsZero() {
			d.rejectedJourneyDays++
			return false
		}
		times := orderedPathTimes(serviceSeconds(origin.Departure), serviceSeconds(destination.Arrival), previousClock, index > 0)
		previousClock = times.DestinationArrival
		if _, ok := packDepartureEntry(0, uint32(index), times.OriginDeparture); !ok {
			d.rejectedJourneyDays++
			return false
		}
		if _, ok := packDepartureEntry(0, 0, times.DestinationArrival); !ok {
			d.rejectedJourneyDays++
			return false
		}
		index++
	}
	if index == 0 {
		return false
	}
	legCount := index
	firstOrigin := &journey.Calls[0]
	d.ensureBuildIndexesLocked()
	primaryID := d.intern(journey.PrimaryIdentifier)
	key := journeyKey{PrimaryID: primaryID}
	id, exists := d.JourneyIDs[key]
	if !exists {
		record := journeyRecord{
			PrimaryID:          primaryID,
			ServiceRef:         d.intern(journey.ServiceRef),
			OperatorRef:        d.intern(journey.OperatorRef),
			DepartureTimezone:  d.intern(journey.DepartureTimezone),
			DestinationDisplay: d.intern(journey.DestinationDisplay),
			DepartureSeconds:   serviceSeconds(journey.DepartureTime),
			InitialArrival:     serviceSeconds(firstOrigin.Arrival),
			PathStart:          uint32(len(d.PathTimes)),
			PathCount:          uint32(legCount),
			ReplacementStart:   uint32(len(d.Replacements)),
			ReplacementCount:   uint32(len(journey.ReplacesJourneyRefs)),
		}
		if journey.DepartureTime.IsZero() {
			record.DepartureSeconds = serviceSeconds(firstOrigin.Departure)
		}
		if journey.DataSource != nil {
			record.DatasetID = d.intern(journey.DataSource.DatasetID)
			if journey.ClockConvention() == ctdf.GTFSClock {
				record.Flags |= journeyUsesGTFSClock
			}
		}
		if journey.OtherIdentifiers != nil {
			record.BlockNumber = d.intern(journey.OtherIdentifiers["BlockNumber"])
		}
		if journey.DetailedRailInformation != nil && journey.DetailedRailInformation.ReplacementBus {
			record.Flags |= 1
		}
		for _, replacement := range journey.ReplacesJourneyRefs {
			d.Replacements = append(d.Replacements, d.intern(replacement))
		}

		templates := make([]pathTemplateRecord, 0, legCount)
		for origin, destination := range journey.LegCalls() {
			templates = append(templates, pathTemplateRecord{
				OriginStopRef:       d.internStop(origin.StopRef),
				DestinationStopRef:  d.internStop(destination.StopRef),
				OriginPlatform:      d.intern(origin.Platform),
				DestinationDisplay:  d.intern(outgoingDisplay(origin)),
				OriginActivity:      packActivities(origin.Activity),
				DestinationActivity: packActivities(destination.Activity),
			})
			times := orderedPathTimes(serviceSeconds(origin.Departure), serviceSeconds(destination.Arrival), previousClock, len(templates) > 1)
			previousClock = times.DestinationArrival
			d.PathTimes = append(d.PathTimes, times)
		}
		record.TemplateStart = d.internPathTemplatesLocked(templates)

		id = journeyID(len(d.Journeys))
		d.Journeys = append(d.Journeys, record)
		if d.StaticRoutingReady {
			d.JourneyPatterns = append(d.JourneyPatterns, math.MaxUint32)
		}
		d.JourneyIDs[key] = id
	}

	// Existing journeys from a legacy checkpoint acquire their source clock
	// semantics when the rolling scan encounters them again.
	if exists && d.Journeys[id].Flags&journeyUsesGTFSClock == 0 &&
		journey.ClockConvention() == ctdf.GTFSClock {
		word := int(id) / 64
		if word >= len(d.pendingGTFSClocks) {
			d.pendingGTFSClocks = append(d.pendingGTFSClocks, make([]uint64, word+1-len(d.pendingGTFSClocks))...)
		}
		d.pendingGTFSClocks[word] |= 1 << (uint(id) % 64)
	}

	if d.hasJourneyOnDayLocked(day, id) {
		return true
	}
	d.setJourneyOnDayLocked(day, id)
	record := d.Journeys[id]
	for index := uint32(0); index < record.PathCount; index++ {
		tmpl := d.PathTemplates[record.TemplateStart+index]
		times := d.PathTimes[record.PathStart+index]
		if tmpl.OriginStopRef != 0 && canBoardAt(tmpl.OriginActivity) {
			bucket := bucketKey{Day: day, StopRef: tmpl.OriginStopRef}
			if entry, ok := packDepartureEntry(id, index, times.OriginDeparture); ok {
				d.Departures[bucket] = append(d.Departures[bucket], entry)
			}
		}
	}
	return true
}

func outgoingDisplay(call *ctdf.JourneyCall) string {
	if call == nil || call.Outgoing == nil {
		return ""
	}
	return call.Outgoing.DestinationDisplay
}

func (d *graphData) stopComplete(day dayKey, canonical string) bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.CompleteDays[day] {
		return true
	}
	id, exists := d.StopIDs[canonical]
	return exists && d.CompleteStops[bucketKey{Day: day, StopRef: id}]
}

func (d *graphData) markStopComplete(day dayKey, canonical string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.CompleteDays[day] {
		return
	}
	id, exists := d.StopIDs[canonical]
	if !exists {
		d.ensureBuildIndexesLocked()
		id = d.internStop(canonical)
	}
	d.CompleteStops[bucketKey{Day: day, StopRef: id}] = true
}

type journeyCandidate struct {
	id               journeyID
	departureSeconds int32
}

func (d *graphData) bucketEntriesLocked(key bucketKey) ([]departureEntry, bool) {
	if bucket, exists := d.DepartureBuckets[key]; exists {
		return d.FlatDepartures[bucket.DepartureStart : bucket.DepartureStart+bucket.DepartureCount], true
	}
	if d.Departures != nil {
		if entries, exists := d.Departures[key]; exists {
			return entries, false
		}
	}
	return nil, false
}

func (d *graphData) materializeStop(day dayKey, stopRefs []string) []*ctdf.Journey {
	return d.materializeStopWindow(day, stopRefs, time.Time{}, 0)
}

func (d *graphData) materializeStopWindow(day dayKey, stopRefs []string, notBefore time.Time, limit int) []*ctdf.Journey {
	d.mu.RLock()
	defer d.mu.RUnlock()

	stopIDs := make([]stringID, 0, len(stopRefs))
	for _, stopRef := range stopRefs {
		if stopID, exists := d.StopIDs[stopRef]; exists {
			if !slices.Contains(stopIDs, stopID) {
				stopIDs = append(stopIDs, stopID)
			}
		}
	}
	threshold, hasThreshold := serviceWindowThreshold(dayKeyDate(day, notBefore.Location()), notBefore)
	isCompleteDay := d.CompleteDays[day]

	if isCompleteDay && limit > 0 {
		type bucketCursor struct {
			entries []departureEntry
			pos     int
		}
		cursors := make([]bucketCursor, 0, len(stopIDs))
		for _, stopID := range stopIDs {
			entries, _ := d.bucketEntriesLocked(bucketKey{Day: day, StopRef: stopID})
			start := 0
			if hasThreshold {
				start = sort.Search(len(entries), func(index int) bool { return entries[index].departureSeconds() >= threshold })
			}
			if start < len(entries) {
				cursors = append(cursors, bucketCursor{entries: entries, pos: start})
			}
		}
		candidates := make([]journeyCandidate, 0, min(limit, 64))
		seen := make(map[journeyID]struct{}, min(limit, 64))
		for len(candidates) < limit && len(cursors) > 0 {
			bestIdx := 0
			bestEntry := cursors[0].entries[cursors[0].pos]
			bestSec := bestEntry.departureSeconds()
			bestID := bestEntry.journey()
			for i := 1; i < len(cursors); i++ {
				e := cursors[i].entries[cursors[i].pos]
				sec := e.departureSeconds()
				id := e.journey()
				if sec < bestSec || (sec == bestSec && id < bestID) {
					bestIdx = i
					bestEntry = e
					bestSec = sec
					bestID = id
				}
			}
			cursors[bestIdx].pos++
			if cursors[bestIdx].pos >= len(cursors[bestIdx].entries) {
				cursors[bestIdx] = cursors[len(cursors)-1]
				cursors = cursors[:len(cursors)-1]
			}
			if _, already := seen[bestID]; already {
				continue
			}
			seen[bestID] = struct{}{}
			candidates = append(candidates, journeyCandidate{id: bestID, departureSeconds: bestSec})
		}
		journeys := make([]*ctdf.Journey, 0, len(candidates))
		for _, candidate := range candidates {
			journeys = append(journeys, d.materializeJourney(candidate.id))
		}
		return journeys
	}

	candidates := make([]journeyCandidate, 0, 64)
	seen := map[journeyID]int{}
	for _, stopID := range stopIDs {
		entries, _ := d.bucketEntriesLocked(bucketKey{Day: day, StopRef: stopID})
		start := 0
		if hasThreshold && isCompleteDay {
			start = sort.Search(len(entries), func(index int) bool { return entries[index].departureSeconds() >= threshold })
		}
		for _, entry := range entries[start:] {
			id := entry.journey()
			departureSeconds := entry.departureSeconds()
			if hasThreshold && departureSeconds < threshold {
				continue
			}
			if existing, exists := seen[id]; exists {
				if departureSeconds < candidates[existing].departureSeconds {
					candidates[existing].departureSeconds = departureSeconds
				}
				continue
			}
			seen[id] = len(candidates)
			candidates = append(candidates, journeyCandidate{
				id:               id,
				departureSeconds: departureSeconds,
			})
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].departureSeconds == candidates[j].departureSeconds {
			return candidates[i].id < candidates[j].id
		}
		return candidates[i].departureSeconds < candidates[j].departureSeconds
	})
	if limit > 0 && len(candidates) > limit {
		candidates = candidates[:limit]
	}
	journeys := make([]*ctdf.Journey, 0, len(candidates))
	for _, candidate := range candidates {
		journeys = append(journeys, d.materializeJourney(candidate.id))
	}
	return journeys
}

type loadedJourneyCandidate struct {
	journey          *ctdf.Journey
	departureSeconds int32
}

func filterJourneyWindow(journeys []*ctdf.Journey, stopRefs []string, serviceDate time.Time, notBefore time.Time, limit int) []*ctdf.Journey {
	if len(journeys) == 0 {
		return journeys
	}
	requested := make(map[string]struct{}, len(stopRefs))
	for _, stopRef := range stopRefs {
		requested[stopRef] = struct{}{}
	}
	threshold, hasThreshold := serviceWindowThreshold(serviceDate, notBefore)
	candidates := make([]loadedJourneyCandidate, 0, len(journeys))
	for _, journey := range journeys {
		if journey == nil {
			continue
		}
		var earliest int32
		matched := false
		var previous ctdf.ServiceTime
		for origin, destination := range journey.LegCalls() {
			departure := origin.Departure.AfterRollover(previous)
			previous = destination.Arrival.AfterRollover(departure)
			if _, exists := requested[origin.StopRef]; !exists {
				continue
			}
			if !canBoardAt(packActivities(origin.Activity)) {
				continue
			}
			// Keep cold-fill eligibility aligned with the stored departure index
			// before applying the candidate limit.
			departureSeconds := serviceSeconds(departure)
			if hasThreshold && departureSeconds < threshold {
				continue
			}
			if !matched || departureSeconds < earliest {
				earliest = departureSeconds
				matched = true
			}
		}
		if matched {
			candidates = append(candidates, loadedJourneyCandidate{
				journey:          journey,
				departureSeconds: earliest,
			})
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].departureSeconds == candidates[j].departureSeconds {
			return candidates[i].journey.PrimaryIdentifier < candidates[j].journey.PrimaryIdentifier
		}
		return candidates[i].departureSeconds < candidates[j].departureSeconds
	})
	if limit > 0 && len(candidates) > limit {
		candidates = candidates[:limit]
	}
	filtered := make([]*ctdf.Journey, 0, len(candidates))
	for _, candidate := range candidates {
		filtered = append(filtered, candidate.journey)
	}
	return filtered
}

func civilServiceSeconds(day dayKey, local time.Time) int32 {
	// Compare calendar days without including a change in UTC offset.
	civil := time.Date(local.Year(), local.Month(), local.Day(), local.Hour(), local.Minute(), local.Second(), 0, time.UTC)
	return int32(civil.Sub(dayKeyDate(day, time.UTC)) / time.Second)
}

func serviceWindowThreshold(serviceDate time.Time, notBefore time.Time) (int32, bool) {
	if notBefore.IsZero() {
		return 0, false
	}
	// The board index mixes provider clocks. Use the earlier threshold so
	// neither convention loses calls before the board checks dated instants.
	start := ctdf.DateOf(serviceDate).Resolve(ctdf.NewServiceTime(0), notBefore.Location(), ctdf.GTFSClock)
	elapsed := int32(notBefore.Sub(start) / time.Second)
	wall := civilServiceSeconds(makeDayKey(serviceDate), notBefore)
	return max(0, min(elapsed, wall)), true
}

func (d *graphData) materializeJourney(id journeyID) *ctdf.Journey {
	if int(id) >= len(d.Journeys) {
		return nil
	}
	record := d.Journeys[id]
	journey := &ctdf.Journey{
		PrimaryIdentifier:  d.stringValue(record.PrimaryID),
		ServiceRef:         d.stringValue(record.ServiceRef),
		OperatorRef:        d.stringValue(record.OperatorRef),
		DepartureTimezone:  d.stringValue(record.DepartureTimezone),
		DestinationDisplay: d.stringValue(record.DestinationDisplay),
		DepartureTime:      serviceTime(record.DepartureSeconds),
		Availability: &ctdf.Availability{Match: []ctdf.AvailabilityRule{{
			Type:  ctdf.AvailabilityMatchAll,
			Value: "graph-materialized",
		}}},
		Calls: make([]ctdf.JourneyCall, 0, record.PathCount+1),
	}
	if blockNumber := d.stringValue(record.BlockNumber); blockNumber != "" {
		journey.OtherIdentifiers = map[string]string{"BlockNumber": blockNumber}
	}
	if datasetID := d.stringValue(record.DatasetID); datasetID != "" || record.Flags&journeyUsesGTFSClock != 0 {
		journey.DataSource = &ctdf.DataSourceReference{DatasetID: datasetID}
		if record.Flags&journeyUsesGTFSClock != 0 {
			journey.DataSource.OriginalFormat = "gtfs-schedule"
		}
	}
	if record.Flags&1 != 0 {
		journey.DetailedRailInformation = &ctdf.JourneyDetailedRail{ReplacementBus: true}
	}
	for index := uint32(0); index < record.ReplacementCount; index++ {
		journey.ReplacesJourneyRefs = append(journey.ReplacesJourneyRefs, d.stringValue(d.Replacements[record.ReplacementStart+index]))
	}
	for index := uint32(0); index < record.PathCount; index++ {
		tmpl := d.PathTemplates[record.TemplateStart+index]
		times := d.PathTimes[record.PathStart+index]
		originRef := d.stringValue(tmpl.OriginStopRef)
		destinationRef := d.stringValue(tmpl.DestinationStopRef)
		var origin *ctdf.JourneyCall
		if index > 0 && d.PathTemplates[record.TemplateStart+index-1].DestinationStopRef == tmpl.OriginStopRef {
			origin = &journey.Calls[len(journey.Calls)-1]
		} else {
			if len(journey.Calls) > 0 {
				journey.Calls[len(journey.Calls)-1].End = true
			}
			var originArrival ctdf.ServiceTime
			if index == 0 {
				originArrival = serviceTime(record.InitialArrival)
			}
			journey.Calls = append(journey.Calls, ctdf.JourneyCall{
				StopRef: originRef, Start: true, Arrival: originArrival,
			})
			origin = &journey.Calls[len(journey.Calls)-1]
		}
		origin.Departure = serviceTime(times.OriginDeparture)
		origin.Platform = d.stringValue(tmpl.OriginPlatform)
		origin.Activity = unpackActivities(tmpl.OriginActivity)
		display := d.stringValue(tmpl.DestinationDisplay)
		if display != "" {
			origin.Outgoing = &ctdf.JourneyLeg{DestinationDisplay: display}
		}
		journey.Calls = append(journey.Calls, ctdf.JourneyCall{
			StopRef: destinationRef, Arrival: serviceTime(times.DestinationArrival),
			Activity: unpackActivities(tmpl.DestinationActivity),
		})
		if index+1 == record.PathCount || d.PathTemplates[record.TemplateStart+index+1].OriginStopRef != tmpl.DestinationStopRef {
			journey.Calls[len(journey.Calls)-1].End = true
		}
	}
	return journey
}

type Stats struct {
	DatasetVersions     int
	VersionsReady       bool
	Strings             int
	Stops               int
	StopIdentifiers     int
	TransferEdges       int
	TopologyReady       bool
	StaticRideLinks     int
	StaticRoutingReady  bool
	Journeys            int
	Paths               int
	DepartureBuckets    int
	PatternIndexEntries int
	PatternIndexBytes   int
	ArrivalBuckets      int
	CompleteStops       int
	CompleteDays        int
	ServingToday        bool
	RejectedJourneyDays uint64
	Lookups             LookupStats
	BackgroundBuild     BuildStats
	Snapshot            SnapshotStats
}

func (g *Graph) Stats() Stats {
	if g == nil {
		return Stats{}
	}
	stats := g.current.Load().stats()
	if _, versioned := g.loader.(versionedLoader); versioned && !stats.VersionsReady {
		stats.StaticRoutingReady = false
		stats.ServingToday = false
	}
	stats.Lookups = g.metrics.lookupStats()
	stats.BackgroundBuild = g.metrics.build.stats()
	stats.Snapshot = g.metrics.snapshot.stats()
	return stats
}

func (d *graphData) stats() Stats {
	// Probes and diagnostics must never queue behind maintenance writers.
	if !d.mu.TryRLock() {
		if previous := d.lastStats.Load(); previous != nil {
			stats := *previous
			stats.StaticRoutingReady = false
			stats.ServingToday = false
			return stats
		}
		return Stats{}
	}
	defer d.mu.RUnlock()
	stats := Stats{
		DatasetVersions:     len(d.DatasetVersions),
		VersionsReady:       d.VersionsReady,
		Strings:             d.stringCount(),
		Stops:               len(d.Stops),
		StopIdentifiers:     len(d.StopIdentifiers),
		TransferEdges:       len(d.Transfers),
		TopologyReady:       d.validTopologyLocked(),
		StaticRideLinks:     len(d.ArrivalPatterns),
		StaticRoutingReady:  d.StaticRoutingReady,
		Journeys:            len(d.Journeys),
		Paths:               len(d.PathTimes),
		DepartureBuckets:    len(d.DepartureBuckets) + len(d.Departures),
		PatternIndexEntries: len(d.PatternIndexes8) + len(d.PatternIndexes16) + len(d.PatternDepartureIndexes),
		PatternIndexBytes:   cap(d.PatternIndexes8) + 2*cap(d.PatternIndexes16) + 4*cap(d.PatternDepartureIndexes),
		ArrivalBuckets:      0,
		CompleteStops:       len(d.CompleteStops),
		CompleteDays:        len(d.CompleteDays),
		ServingToday:        d.CompleteDays[makeDayKey(time.Now())],
		RejectedJourneyDays: d.rejectedJourneyDays,
	}
	d.lastStats.Store(&stats)
	return stats
}

func envBool(env map[string]string, key string, fallback bool) bool {
	value := strings.TrimSpace(strings.ToLower(env[key]))
	if value == "" {
		return fallback
	}
	return value == "1" || value == "true" || value == "yes" || value == "on"
}

func envInt(env map[string]string, key string, fallback int) int {
	value, err := strconv.Atoi(strings.TrimSpace(env[key]))
	if err != nil {
		return fallback
	}
	return value
}

func envDuration(env map[string]string, key string, fallback time.Duration) time.Duration {
	value := strings.TrimSpace(env[key])
	if value == "" {
		return fallback
	}
	duration, err := time.ParseDuration(value)
	if err != nil {
		return fallback
	}
	return duration
}
