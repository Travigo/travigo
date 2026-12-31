package departuregraph

import (
	"bufio"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
)

type snapshotFile struct {
	Version                 int
	WrittenAt               time.Time
	DatasetVersions         map[string]datasetStamp // v11+
	FullRevision            int64
	TopologyVersion         topologyStamp
	VersionsReady           bool
	Strings                 []string // v1-v9
	StringData              []byte   // v10+
	StringOffsets           []uint32 // v10+
	StopIdentifiers         []stopIdentifierRecord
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
	ArrivalJourneyOffsets   []uint32 // v1-v8
	ArrivalJourneys         []journeyID
	ArrivalPatternOffsets   []uint32
	ArrivalPatterns         []uint64
	StaticPatterns          []staticPatternRecord
	StaticPatternStops      []uint32
	JourneyPatterns         []uint32
	PatternDepartureGroups  []patternDepartureGroup
	PatternDepartureIndexes []uint32
	PatternIndexes8         []uint8
	PatternIndexes16        []uint16
	DatedServiceClocks      bool
	StaticRoutingReady      bool
	Journeys                []journeyRecord
	Paths                   []pathRecord         // v1-v9
	PathTemplates           []pathTemplateRecord // v10+
	PathTimes               []pathTimeRecord     // v10+
	Replacements            []stringID
	JourneyDays             map[journeyDayKey]bool    // v1-v9
	DayJourneys             map[dayKey][]journeyID    // v1-v9
	DayJourneyBits          map[dayKey][]uint64       // v10+
	Departures              map[bucketKey][]journeyID // v1-v7
	DepartureBuckets        map[bucketKey]departureBucket
	FlatDepartures          []departureEntry
	Boardings               map[bucketKey][]departureEntry // v8-v9 all, v10+ mutable incomplete days only
	CompleteStops           map[bucketKey]bool
	CompleteDays            map[dayKey]bool
	ScanDays                []dayKey
	ScanCursor              string
	ScanProcessed           int64
	ScanActive              int64
}

// Upgrade the cold checkpoint in place. Only buckets whose boarding clock
// changed need sorting; their existing entries and path storage are reused.
func (d *graphData) upgradeSnapshotServiceClocks() {
	changed := false
	for _, journey := range d.Journeys {
		var previous int32
		for i := uint32(0); i < journey.PathCount; i++ {
			pathIndex := journey.PathStart + i
			if int(pathIndex) >= len(d.PathTimes) {
				break
			}
			times := d.PathTimes[pathIndex]
			normalized := orderedPathTimes(times.OriginDeparture, times.DestinationArrival, previous, i > 0)
			if normalized != times {
				if _, ok := packDepartureEntry(0, i, normalized.OriginDeparture); !ok {
					break
				}
				if _, ok := packDepartureEntry(0, i, normalized.DestinationArrival); !ok {
					break
				}
				d.PathTimes[pathIndex] = normalized
				changed = true
			}
			previous = normalized.DestinationArrival
		}
	}
	if !changed {
		return
	}
	upgrade := func(entries []departureEntry) {
		reordered := false
		for i, entry := range entries {
			if int(entry.journey()) >= len(d.Journeys) {
				continue
			}
			journey := d.Journeys[entry.journey()]
			pathIndex := journey.PathStart + entry.pathIndex()
			if entry.pathIndex() >= journey.PathCount || int(pathIndex) >= len(d.PathTimes) {
				continue
			}
			departure := d.PathTimes[pathIndex].OriginDeparture
			if departure != entry.departureSeconds() {
				if replacement, ok := packDepartureEntry(entry.journey(), entry.pathIndex(), departure); ok {
					entries[i] = replacement
					reordered = true
				}
			}
		}
		if reordered {
			sortEntries(entries)
		}
	}
	for _, bucket := range d.DepartureBuckets {
		upgrade(d.FlatDepartures[bucket.DepartureStart : bucket.DepartureStart+bucket.DepartureCount])
	}
	for _, entries := range d.Departures {
		upgrade(entries)
	}
}

// Save writes the current graph generation to the configured snapshot path.
// Reads can continue while the checkpoint is encoded.
func (g *Graph) Save() error {
	if g == nil || g.config.SnapshotPath == "" {
		return nil
	}
	return g.saveTracked(g.config.SnapshotPath, g.current.Load())
}

func (g *Graph) saveTracked(path string, data *graphData) error {
	g.snapshotMu.Lock()
	defer g.snapshotMu.Unlock()
	complete := data != nil && data.snapshotComplete()
	revision := g.snapshotRevision.Load()
	if complete && g.completeSnapshot.Load() && revision == g.snapshotSaved.Load() {
		log.Debug().Str("path", path).Msg("Departure graph checkpoint skipped because graph is unchanged")
		return nil
	}
	if !complete && g.completeSnapshot.Load() {
		log.Info().Str("path", path).Msg("Departure graph incomplete checkpoint skipped to preserve complete snapshot")
		return nil
	}
	started := g.metrics.snapshot.beginWrite()
	err := g.save(path, data)
	var size int64
	if info, statErr := os.Stat(path); statErr == nil {
		size = info.Size()
	}
	g.metrics.snapshot.finishWrite(started, size, err)
	if err == nil && complete {
		g.completeSnapshot.Store(true)
		g.snapshotSaved.Store(revision)
	}
	return err
}

func (g *Graph) restoreTracked(path string) error {
	info, statErr := os.Stat(path)
	if os.IsNotExist(statErr) {
		return nil
	}
	started := time.Now()
	if statErr != nil {
		g.metrics.snapshot.restored(started, 0, statErr)
		return statErr
	}
	err := g.restore(path)
	g.metrics.snapshot.restored(started, info.Size(), err)
	return err
}

func (g *Graph) save(path string, data *graphData) error {
	if path == "" || data == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}

	temporary, err := os.CreateTemp(filepath.Dir(path), ".departure-graph-*.tmp")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(temporaryPath)
		}
	}()

	checkpointWriter := newSnapshotCheckpointWriter(temporary)
	buffered := bufio.NewWriterSize(checkpointWriter, 1024*1024)
	compressor, err := zstd.NewWriter(buffered, zstd.WithEncoderLevel(zstd.SpeedFastest))
	if err != nil {
		_ = temporary.Close()
		return err
	}

	err = data.writeSnapshot(compressor)
	if err == nil {
		err = compressor.Close()
	} else {
		compressor.Close()
	}
	if err == nil {
		err = buffered.Flush()
	}
	if err == nil {
		err = checkpointWriter.Finalize()
	}
	if closeErr := temporary.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		return err
	}
	committed = true
	return nil
}

// writeSnapshot captures immutable array prefixes and sealed CSR maps directly,
// cloning only the small/mutable maps used during incomplete scans or lazy fills.
func (data *graphData) writeSnapshot(w io.Writer) error {
	data.checkpointMu.RLock()
	defer data.checkpointMu.RUnlock()
	data.mu.RLock()
	var clonedBits map[dayKey][]uint64
	if data.DayJourneyBits != nil {
		clonedBits = make(map[dayKey][]uint64, len(data.DayJourneyBits))
		for day, words := range data.DayJourneyBits {
			clonedBits[day] = slices.Clone(words)
		}
	}
	snapshot := snapshotFile{
		Version:                 snapshotVersion,
		DatasetVersions:         maps.Clone(data.DatasetVersions),
		FullRevision:            data.FullRevision,
		TopologyVersion:         data.TopologyVersion,
		VersionsReady:           data.VersionsReady,
		DatedServiceClocks:      true,
		WrittenAt:               time.Now(),
		StringData:              data.StringData,
		StringOffsets:           data.StringOffsets,
		StopIdentifiers:         data.StopIdentifiers,
		Stops:                   data.Stops,
		StopAliasOffsets:        data.StopAliasOffsets,
		StopAliases:             data.StopAliases,
		StopGrid:                data.StopGrid,
		TransferOffsets:         data.TransferOffsets,
		Transfers:               data.Transfers,
		TransferRestrictions:    data.TransferRestrictions,
		TopologyReady:           data.TopologyReady,
		ReverseTransferOffsets:  data.ReverseTransferOffsets,
		ReverseTransferOrigins:  data.ReverseTransferOrigins,
		ArrivalPatternOffsets:   data.ArrivalPatternOffsets,
		ArrivalPatterns:         data.ArrivalPatterns,
		StaticPatterns:          data.StaticPatterns,
		StaticPatternStops:      data.StaticPatternStops,
		JourneyPatterns:         data.JourneyPatterns,
		PatternDepartureGroups:  data.PatternDepartureGroups,
		PatternDepartureIndexes: data.PatternDepartureIndexes,
		PatternIndexes8:         data.PatternIndexes8,
		PatternIndexes16:        data.PatternIndexes16,
		StaticRoutingReady:      data.StaticRoutingReady,
		Journeys:                data.Journeys,
		PathTemplates:           data.PathTemplates,
		PathTimes:               data.PathTimes,
		Replacements:            data.Replacements,
		DayJourneyBits:          clonedBits,
		DepartureBuckets:        data.DepartureBuckets,
		FlatDepartures:          data.FlatDepartures,
		Boardings:               maps.Clone(data.Departures),
		CompleteStops:           maps.Clone(data.CompleteStops),
		CompleteDays:            maps.Clone(data.CompleteDays),
		ScanDays:                slices.Clone(data.ScanDays),
		ScanCursor:              data.ScanCursor,
		ScanProcessed:           data.ScanProcessed,
		ScanActive:              data.ScanActive,
	}
	data.mu.RUnlock()
	return encodeSnapshot(w, snapshot)
}

func (g *Graph) restore(path string) error {
	file, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer file.Close()

	decoder, err := zstd.NewReader(bufio.NewReaderSize(file, 1024*1024))
	if err != nil {
		return err
	}
	defer decoder.Close()

	var snapshot snapshotFile
	if err := decodeSnapshot(decoder, &snapshot); err != nil {
		return err
	}
	if snapshot.Version < 1 || snapshot.Version > snapshotVersion {
		return fmt.Errorf("unsupported departure graph snapshot version %d", snapshot.Version)
	}
	if snapshot.Version < 4 {
		for index := range snapshot.Journeys {
			record := &snapshot.Journeys[index]
			if record.PathCount > 0 && int(record.PathStart) < len(snapshot.Paths) {
				record.InitialArrival = snapshot.Paths[record.PathStart].OriginDeparture
			}
		}
	}

	restored := &graphData{
		DatasetVersions:         snapshot.DatasetVersions,
		FullRevision:            snapshot.FullRevision,
		TopologyVersion:         snapshot.TopologyVersion,
		VersionsReady:           snapshot.VersionsReady,
		StopIDs:                 map[string]stringID{"": 0},
		StopIdentifiers:         snapshot.StopIdentifiers,
		Stops:                   snapshot.Stops,
		StopAliasOffsets:        snapshot.StopAliasOffsets,
		StopAliases:             snapshot.StopAliases,
		StopGrid:                snapshot.StopGrid,
		TransferOffsets:         snapshot.TransferOffsets,
		Transfers:               snapshot.Transfers,
		TransferRestrictions:    snapshot.TransferRestrictions,
		TopologyReady:           snapshot.TopologyReady,
		ReverseTransferOffsets:  snapshot.ReverseTransferOffsets,
		ReverseTransferOrigins:  snapshot.ReverseTransferOrigins,
		ArrivalPatternOffsets:   snapshot.ArrivalPatternOffsets,
		ArrivalPatterns:         snapshot.ArrivalPatterns,
		StaticPatterns:          snapshot.StaticPatterns,
		StaticPatternStops:      snapshot.StaticPatternStops,
		JourneyPatterns:         snapshot.JourneyPatterns,
		PatternDepartureGroups:  snapshot.PatternDepartureGroups,
		PatternDepartureIndexes: snapshot.PatternDepartureIndexes,
		PatternIndexes8:         snapshot.PatternIndexes8,
		PatternIndexes16:        snapshot.PatternIndexes16,
		StaticRoutingReady:      snapshot.StaticRoutingReady,
		Journeys:                snapshot.Journeys,
		Replacements:            snapshot.Replacements,
		CompleteStops:           snapshot.CompleteStops,
		CompleteDays:            snapshot.CompleteDays,
		ScanDays:                snapshot.ScanDays,
		ScanCursor:              snapshot.ScanCursor,
		ScanProcessed:           snapshot.ScanProcessed,
		ScanActive:              snapshot.ScanActive,
	}
	if restored.CompleteStops == nil {
		restored.CompleteStops = map[bucketKey]bool{}
	}
	if restored.CompleteDays == nil {
		restored.CompleteDays = map[dayKey]bool{}
	}
	if !restored.validTopologyLocked() {
		if restored.TopologyReady {
			log.Warn().Msg("Snapshot topology is empty or inconsistent; reloading stops and transfers")
		}
		restored.TopologyReady = false
		restored.StaticRoutingReady = false
	}

	if snapshot.Version < 10 {
		if len(snapshot.Strings) == 0 {
			snapshot.Strings = []string{""}
		}
		totalBytes := 0
		for _, s := range snapshot.Strings {
			totalBytes += len(s)
		}
		restored.StringData = make([]byte, 0, totalBytes)
		restored.StringOffsets = make([]uint32, 1, len(snapshot.Strings)+1)
		for _, s := range snapshot.Strings {
			restored.StringData = append(restored.StringData, s...)
			restored.StringOffsets = append(restored.StringOffsets, uint32(len(restored.StringData)))
		}
		snapshot.Strings = nil

		if err := migrateLegacySnapshotTimetable(&snapshot, restored); err != nil {
			return err
		}
	} else {
		restored.StringData = snapshot.StringData
		restored.StringOffsets = snapshot.StringOffsets
		if len(restored.StringOffsets) < 2 {
			restored.StringOffsets = []uint32{0, 0}
		}
		restored.PathTemplates = snapshot.PathTemplates
		restored.PathTimes = snapshot.PathTimes
		restored.DepartureBuckets = snapshot.DepartureBuckets
		restored.FlatDepartures = snapshot.FlatDepartures
		restored.Departures = snapshot.Boardings
		restored.DayJourneyBits = snapshot.DayJourneyBits
	}
	snapshot.ArrivalJourneyOffsets = nil
	snapshot.ArrivalJourneys = nil

	// Paths repeat stop IDs many times. Deduplicate by compact numeric ID before
	// hashing the corresponding stop string into StopIDs.
	strCount := restored.stringCount()
	seenStopIDs := make([]uint64, (strCount+63)/64)
	addStopID := func(id stringID) {
		index := int(id)
		if index >= strCount {
			return
		}
		word := index / 64
		mask := uint64(1) << uint(index%64)
		if seenStopIDs[word]&mask != 0 {
			return
		}
		seenStopIDs[word] |= mask
		value := restored.stringValue(id)
		if value != "" {
			restored.StopIDs[value] = id
		}
	}
	for _, tmpl := range restored.PathTemplates {
		addStopID(tmpl.OriginStopRef)
		addStopID(tmpl.DestinationStopRef)
	}
	for _, identifier := range restored.StopIdentifiers {
		addStopID(identifier.Identifier)
	}
	for key := range restored.CompleteStops {
		addStopID(key.StopRef)
	}
	seenStopIDs = nil

	restored.buildStopIndexByStringIDLocked()
	restored.rebuildIncomingJourneyStateStopsLocked()
	if !snapshot.DatedServiceClocks {
		restored.upgradeSnapshotServiceClocks()
		g.snapshotRevision.Add(1)
	}
	if len(restored.CompleteDays) > 0 {
		if !restored.StaticRoutingReady || len(restored.ReverseTransferOffsets) != len(restored.Stops)+1 || len(restored.ArrivalPatternOffsets) != len(restored.Stops)+1 || len(restored.JourneyPatterns) != len(restored.Journeys) || restored.PatternDepartureGroups == nil && len(restored.DepartureBuckets) > 0 {
			restored.buildStaticRoutingIndexesLocked()
		} else if snapshot.Version < 12 || !snapshot.DatedServiceClocks {
			// Older snapshots used 32-bit positions for every bucket.
			snapshot.PatternDepartureIndexes = nil
			restored.PatternDepartureIndexes = nil
			restored.fillPatternDepartureIndexesLocked(restored.PatternDepartureGroups)
		}
	}
	if len(restored.ScanDays) > 0 || len(restored.CompleteDays) == 0 {
		restored.ensureBuildIndexesLocked()
	} else {
		restored.sealBuildIndexesLocked()
	}

	g.current.Store(restored)
	if snapshot.Version < snapshotVersion {
		// Upgrade legacy checkpoints even when no timetable changes.
		g.snapshotRevision.Add(1)
	}
	if restored.snapshotComplete() {
		g.completeSnapshot.Store(true)
	}

	stats := restored.stats()
	log.Info().
		Str("path", path).
		Time("written_at", snapshot.WrittenAt).
		Int("journeys", stats.Journeys).
		Int("paths", stats.Paths).
		Int("departure_buckets", stats.DepartureBuckets).
		Int("arrival_buckets", stats.ArrivalBuckets).
		Msg("Departure graph snapshot restored")
	return nil
}

func migrateLegacySnapshotTimetable(snapshot *snapshotFile, restored *graphData) error {
	legacyDepartures := snapshot.Boardings == nil
	if snapshot.Boardings == nil {
		snapshot.Boardings = map[bucketKey][]departureEntry{}
	}
	dayJourneys := snapshot.DayJourneys
	if dayJourneys == nil {
		dayJourneys = map[dayKey][]journeyID{}
		for day := range restored.CompleteDays {
			seen := make([]bool, len(restored.Journeys))
			if legacyDepartures {
				for key, journeys := range snapshot.Departures {
					if key.Day != day {
						continue
					}
					for _, journey := range journeys {
						if int(journey) < len(seen) {
							seen[journey] = true
						}
					}
				}
			} else {
				for key, entries := range snapshot.Boardings {
					if key.Day != day {
						continue
					}
					for _, entry := range entries {
						if j := int(entry.journey()); j < len(seen) {
							seen[j] = true
						}
					}
				}
			}
			for journey, active := range seen {
				if active {
					dayJourneys[day] = append(dayJourneys[day], journeyID(journey))
				}
			}
		}
	}
	if legacyDepartures {
		for day, journeys := range dayJourneys {
			for _, journey := range journeys {
				if int(journey) >= len(restored.Journeys) {
					continue
				}
				record := restored.Journeys[journey]
				for pathIndex := uint32(0); pathIndex < record.PathCount; pathIndex++ {
					path := snapshot.Paths[record.PathStart+pathIndex]
					if path.OriginStopRef == 0 || !canBoardAt(path.OriginActivity) {
						continue
					}
					if entry, ok := packDepartureEntry(journey, pathIndex, path.OriginDeparture); ok {
						key := bucketKey{Day: day, StopRef: path.OriginStopRef}
						snapshot.Boardings[key] = append(snapshot.Boardings[key], entry)
					}
				}
			}
		}
		snapshot.Departures = nil
	}

	if snapshot.Version < 9 {
		if err := repairLegacySnapshotTimes(snapshot, restored, dayJourneys); err != nil {
			return err
		}
	}

	// Convert legacy []pathRecord into deduplicated PathTemplates + PathTimes.
	restored.PathTimes = make([]pathTimeRecord, len(snapshot.Paths))
	templateHashes := make(map[uint64][]uint32)
	for jIdx := range restored.Journeys {
		record := &restored.Journeys[jIdx]
		if uint64(record.PathStart)+uint64(record.PathCount) > uint64(len(snapshot.Paths)) {
			return fmt.Errorf("invalid snapshot journey path bounds")
		}
		templates := make([]pathTemplateRecord, record.PathCount)
		for pIdx := uint32(0); pIdx < record.PathCount; pIdx++ {
			p := snapshot.Paths[record.PathStart+pIdx]
			restored.PathTimes[record.PathStart+pIdx] = pathTimeRecord{
				OriginDeparture:    p.OriginDeparture,
				DestinationArrival: p.DestinationArrival,
			}
			templates[pIdx] = pathTemplateRecord{
				OriginStopRef:       p.OriginStopRef,
				DestinationStopRef:  p.DestinationStopRef,
				OriginPlatform:      p.OriginPlatform,
				DestinationDisplay:  p.DestinationDisplay,
				OriginActivity:      p.OriginActivity,
				DestinationActivity: p.DestinationActivity,
			}
		}
		hash := hashPathTemplates(templates)
		matched := false
		for _, cand := range templateHashes[hash] {
			if int(cand+record.PathCount) <= len(restored.PathTemplates) && equalPathTemplates(restored.PathTemplates[cand:cand+record.PathCount], templates) {
				record.TemplateStart = cand
				matched = true
				break
			}
		}
		if !matched {
			start := uint32(len(restored.PathTemplates))
			restored.PathTemplates = append(restored.PathTemplates, templates...)
			templateHashes[hash] = append(templateHashes[hash], start)
			record.TemplateStart = start
		}
	}
	snapshot.Paths = nil
	restored.PathTemplates = clipExact(restored.PathTemplates)

	// Move completed-day buckets into CSR DepartureBuckets + FlatDepartures;
	// retain incomplete days in mutable Departures.
	restored.DepartureBuckets = make(map[bucketKey]departureBucket)
	restored.Departures = make(map[bucketKey][]departureEntry)
	completeCount := 0
	for key, entries := range snapshot.Boardings {
		if restored.CompleteDays[key.Day] {
			completeCount += len(entries)
		}
	}
	restored.FlatDepartures = make([]departureEntry, 0, completeCount)
	for key, entries := range snapshot.Boardings {
		if restored.CompleteDays[key.Day] {
			start := uint32(len(restored.FlatDepartures))
			restored.FlatDepartures = append(restored.FlatDepartures, entries...)
			restored.DepartureBuckets[key] = departureBucket{
				DepartureStart: start,
				DepartureCount: uint32(len(entries)),
			}
		} else {
			restored.Departures[key] = entries
		}
	}
	if legacyDepartures {
		restored.sortDepartureBucketsLocked(nil, nil)
	}
	snapshot.Boardings = nil

	// Migrate JourneyDays / DayJourneys for incomplete days into DayJourneyBits.
	restored.DayJourneyBits = map[dayKey][]uint64{}
	for key, active := range snapshot.JourneyDays {
		if active && !restored.CompleteDays[key.Day] {
			restored.setJourneyOnDayLocked(key.Day, key.Journey)
		}
	}
	for day, journeys := range dayJourneys {
		if restored.CompleteDays[day] {
			continue
		}
		for _, id := range journeys {
			restored.setJourneyOnDayLocked(day, id)
		}
	}
	snapshot.JourneyDays = nil
	snapshot.DayJourneys = nil
	return nil
}

// Legacy snapshots can contain the 366-day offset produced from time.Time{}.
// Repair only affected journeys, then replace their boarding entries.
func repairLegacySnapshotTimes(snapshot *snapshotFile, restored *graphData, dayJourneys map[dayKey][]journeyID) error {
	repaired := map[journeyID]bool{}
	for index, record := range restored.Journeys {
		_, initialOK := packDepartureEntry(0, 0, record.InitialArrival)
		_, departureOK := packDepartureEntry(0, 0, record.DepartureSeconds)
		invalid := !initialOK || !departureOK
		if uint64(record.PathStart)+uint64(record.PathCount) > uint64(len(snapshot.Paths)) {
			return fmt.Errorf("invalid snapshot journey path bounds")
		}
		for _, path := range snapshot.Paths[record.PathStart : record.PathStart+record.PathCount] {
			_, departureOK := packDepartureEntry(0, 0, path.OriginDeparture)
			_, arrivalOK := packDepartureEntry(0, 0, path.DestinationArrival)
			invalid = invalid || !departureOK || !arrivalOK
		}
		if !invalid {
			continue
		}
		journey := materializeLegacyPathJourney(restored, snapshot.Paths, journeyID(index))
		if err := ctdf.InterpolateMissingJourneyTimes(journey); err != nil {
			return fmt.Errorf("repair snapshot journey %s: %w", journey.PrimaryIdentifier, err)
		}
		offset := 0
		for origin, destination := range journey.LegCalls() {
			stored := &snapshot.Paths[int(record.PathStart)+offset]
			stored.OriginDeparture = serviceSeconds(origin.Departure)
			stored.DestinationArrival = serviceSeconds(destination.Arrival)
			if _, ok := packDepartureEntry(0, 0, stored.OriginDeparture); !ok {
				return fmt.Errorf("snapshot journey time remains out of bounds")
			}
			if _, ok := packDepartureEntry(0, 0, stored.DestinationArrival); !ok {
				return fmt.Errorf("snapshot journey time remains out of bounds")
			}
			offset++
		}
		restored.Journeys[index].InitialArrival = serviceSeconds(journey.Calls[0].Arrival)
		restored.Journeys[index].DepartureSeconds = serviceSeconds(journey.DepartureTime)
		repaired[journeyID(index)] = true
	}
	if len(repaired) == 0 {
		return nil
	}
	for key, entries := range snapshot.Boardings {
		kept := entries[:0]
		for _, entry := range entries {
			if !repaired[entry.journey()] {
				kept = append(kept, entry)
			}
		}
		snapshot.Boardings[key] = kept
	}
	for day, journeys := range dayJourneys {
		for _, id := range journeys {
			if !repaired[id] {
				continue
			}
			record := restored.Journeys[id]
			for index := uint32(0); index < record.PathCount; index++ {
				path := snapshot.Paths[record.PathStart+index]
				if path.OriginStopRef == 0 || !canBoardAt(path.OriginActivity) {
					continue
				}
				entry, _ := packDepartureEntry(id, index, path.OriginDeparture)
				key := bucketKey{Day: day, StopRef: path.OriginStopRef}
				snapshot.Boardings[key] = append(snapshot.Boardings[key], entry)
			}
		}
	}
	for key, entries := range snapshot.Boardings {
		sort.Slice(entries, func(i, j int) bool {
			if entries[i].departureSeconds() != entries[j].departureSeconds() {
				return entries[i].departureSeconds() < entries[j].departureSeconds()
			}
			if entries[i].journey() != entries[j].journey() {
				return entries[i].journey() < entries[j].journey()
			}
			return entries[i].pathIndex() < entries[j].pathIndex()
		})
		snapshot.Boardings[key] = entries
	}
	restored.StaticRoutingReady = false
	log.Info().Int("journeys", len(repaired)).Msg("Repaired missing times in legacy departure graph snapshot")
	return nil
}

// Pre-v9 graphs encoded a missing call as the offset to Go's zero time
// from 1 January of year zero, a leap year.
func legacyServiceTime(seconds int32) ctdf.ServiceTime {
	if seconds == 366*serviceDaySeconds {
		return ctdf.ServiceTime{}
	}
	return serviceTime(seconds)
}

func materializeLegacyPathJourney(d *graphData, paths []pathRecord, id journeyID) *ctdf.Journey {
	record := d.Journeys[id]
	journey := &ctdf.Journey{
		PrimaryIdentifier: d.stringValue(record.PrimaryID),
		DepartureTime:     legacyServiceTime(record.DepartureSeconds),
		Calls:             make([]ctdf.JourneyCall, 0, record.PathCount+1),
	}
	for index := uint32(0); index < record.PathCount; index++ {
		path := paths[record.PathStart+index]
		originRef := d.stringValue(path.OriginStopRef)
		destinationRef := d.stringValue(path.DestinationStopRef)
		var origin *ctdf.JourneyCall
		if index > 0 && paths[record.PathStart+index-1].DestinationStopRef == path.OriginStopRef {
			origin = &journey.Calls[len(journey.Calls)-1]
		} else {
			if len(journey.Calls) > 0 {
				journey.Calls[len(journey.Calls)-1].End = true
			}
			originArrival := path.OriginDeparture
			if index == 0 {
				originArrival = record.InitialArrival
			}
			journey.Calls = append(journey.Calls, ctdf.JourneyCall{
				StopRef: originRef, Start: true, Arrival: legacyServiceTime(originArrival),
			})
			origin = &journey.Calls[len(journey.Calls)-1]
		}
		origin.Departure = legacyServiceTime(path.OriginDeparture)
		journey.Calls = append(journey.Calls, ctdf.JourneyCall{
			StopRef: destinationRef, Arrival: legacyServiceTime(path.DestinationArrival),
		})
		if index+1 == record.PathCount || paths[record.PathStart+index+1].OriginStopRef != path.DestinationStopRef {
			journey.Calls[len(journey.Calls)-1].End = true
		}
	}
	return journey
}
