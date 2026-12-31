package departuregraph

import (
	"encoding/binary"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/rs/zerolog/log"
)

const (
	unreachableCorridorRides = uint8(math.MaxUint8)
	maximumCachedCorridors   = 8
)

type corridorKey struct {
	Destination uint32
	Multiple    string
}

type corridorCacheEntry struct {
	minimumRides   []uint8
	maxVehicleLegs uint8
	lastUsed       uint64
}

func (d *graphData) clearStaticRoutingIndexesLocked() {
	d.amendments.Store(nil)
	d.StaticRoutingReady = false
	d.ReverseTransferOffsets = nil
	d.ReverseTransferOrigins = nil
	d.ArrivalPatternOffsets = nil
	d.ArrivalPatterns = nil
	d.StaticPatterns = nil
	d.StaticPatternStops = nil
	d.JourneyPatterns = nil
	d.PatternDepartureGroups = nil
	d.PatternDepartureIndexes = nil
	d.PatternIndexes8 = nil
	d.PatternIndexes16 = nil
	d.corridorMu.Lock()
	d.corridors = nil
	d.corridorClock = 0
	d.corridorMu.Unlock()
}

func (d *graphData) buildStaticRoutingIndexesLocked() {
	started := time.Now()
	d.clearStaticRoutingIndexesLocked()
	if !d.TopologyReady || len(d.CompleteDays) == 0 || len(d.Stops) == 0 || len(d.TransferOffsets) != len(d.Stops)+1 || len(d.StopIndexByStringID) == 0 {
		return
	}

	transferCounts := make([]uint32, len(d.Stops))
	for origin := range d.Stops {
		for index := d.TransferOffsets[origin]; index < d.TransferOffsets[origin+1]; index++ {
			to := d.Transfers[index].ToStop
			if int(to) < len(d.Stops) {
				transferCounts[to]++
			}
		}
	}
	d.ReverseTransferOffsets = offsetsForCounts(transferCounts)
	d.ReverseTransferOrigins = make([]uint32, d.ReverseTransferOffsets[len(d.Stops)])
	transferCursors := append([]uint32(nil), d.ReverseTransferOffsets[:len(d.Stops)]...)
	for origin := range d.Stops {
		for index := d.TransferOffsets[origin]; index < d.TransferOffsets[origin+1]; index++ {
			to := d.Transfers[index].ToStop
			if int(to) >= len(d.Stops) {
				continue
			}
			d.ReverseTransferOrigins[transferCursors[to]] = uint32(origin)
			transferCursors[to]++
		}
	}

	d.buildStaticPatternsLocked()
	d.StaticRoutingReady = true
	log.Info().
		Int("reverse_transfer_links", len(d.ReverseTransferOrigins)).
		Int("static_patterns", len(d.StaticPatterns)).
		Int("static_ride_arrivals", len(d.ArrivalPatterns)).
		Dur("duration", time.Since(started)).
		Msg("Journey graph static routing indexes built")
}

func (d *graphData) buildStaticPatternsLocked() {
	hashHead := make(map[uint64]uint32)
	hashNext := make([]uint32, 0, 1024)
	calls := make([]uint32, 0, 64)
	d.JourneyPatterns = make([]uint32, len(d.Journeys))
	for index := range d.JourneyPatterns {
		d.JourneyPatterns[index] = math.MaxUint32
	}
	for journeyIndex, journey := range d.Journeys {
		calls = calls[:0]
		if uint32(cap(calls)) < journey.PathCount+1 {
			calls = make([]uint32, 0, journey.PathCount+1)
		}
		for pathIndex := uint32(0); pathIndex < journey.PathCount; pathIndex++ {
			tmplOffset := journey.TemplateStart + pathIndex
			if int(tmplOffset) >= len(d.PathTemplates) {
				break
			}
			tmpl := d.PathTemplates[tmplOffset]
			if origin, exists := d.stopIndexForStringID(tmpl.OriginStopRef); exists && (len(calls) == 0 || calls[len(calls)-1] != origin) {
				calls = append(calls, origin)
			}
			if destination, exists := d.stopIndexForStringID(tmpl.DestinationStopRef); exists && (len(calls) == 0 || calls[len(calls)-1] != destination) {
				calls = append(calls, destination)
			}
		}
		if len(calls) < 2 {
			continue
		}
		hash := uint64(1469598103934665603)
		hash ^= uint64(journey.ServiceRef) + 1
		hash *= 1099511628211
		for _, stop := range calls {
			hash ^= uint64(stop) + 1
			hash *= 1099511628211
		}
		for candidate, ok := hashHead[hash]; ok; candidate, ok = nextHashCandidate(hashNext, candidate) {
			pattern := d.StaticPatterns[candidate]
			stored := d.StaticPatternStops[pattern.StopStart : pattern.StopStart+pattern.StopCount]
			if pattern.ServiceRef == journey.ServiceRef && equalStopPattern(stored, calls) {
				d.JourneyPatterns[journeyIndex] = candidate
				break
			}
		}
		if d.JourneyPatterns[journeyIndex] != math.MaxUint32 {
			continue
		}
		patternID := uint32(len(d.StaticPatterns))
		d.StaticPatterns = append(d.StaticPatterns, staticPatternRecord{StopStart: uint32(len(d.StaticPatternStops)), StopCount: uint32(len(calls)), ServiceRef: journey.ServiceRef})
		d.StaticPatternStops = append(d.StaticPatternStops, calls...)
		prevHead, hasPrev := hashHead[hash]
		if hasPrev {
			hashNext = append(hashNext, prevHead)
		} else {
			hashNext = append(hashNext, math.MaxUint32)
		}
		hashHead[hash] = patternID
		d.JourneyPatterns[journeyIndex] = patternID
	}
	d.StaticPatterns = clipExact(d.StaticPatterns)
	d.StaticPatternStops = clipExact(d.StaticPatternStops)

	arrivalCounts := make([]uint32, len(d.Stops))
	for _, pattern := range d.StaticPatterns {
		for position := uint32(1); position < pattern.StopCount; position++ {
			arrivalCounts[d.StaticPatternStops[pattern.StopStart+position]]++
		}
	}
	d.ArrivalPatternOffsets = offsetsForCounts(arrivalCounts)
	d.ArrivalPatterns = make([]uint64, d.ArrivalPatternOffsets[len(d.Stops)])
	arrivalCursors := append([]uint32(nil), d.ArrivalPatternOffsets[:len(d.Stops)]...)
	for patternID, pattern := range d.StaticPatterns {
		for position := uint32(1); position < pattern.StopCount; position++ {
			stop := d.StaticPatternStops[pattern.StopStart+position]
			d.ArrivalPatterns[arrivalCursors[stop]] = uint64(uint32(patternID))<<32 | uint64(position)
			arrivalCursors[stop]++
		}
	}
	d.buildPatternDepartureIndexesLocked()
}

func nextHashCandidate(hashNext []uint32, current uint32) (uint32, bool) {
	if int(current) >= len(hashNext) {
		return 0, false
	}
	next := hashNext[current]
	return next, next != math.MaxUint32
}

// Positions are relative to the stop/day bucket. IndexStart counts elements
// in the array selected by the bucket size, even for a small pattern group.
func (d *graphData) patternPosition(count, index uint32) uint32 {
	switch {
	case count <= 1<<8:
		return uint32(d.PatternIndexes8[index])
	case count <= 1<<16:
		return uint32(d.PatternIndexes16[index])
	default:
		return d.PatternDepartureIndexes[index]
	}
}

func (d *graphData) buildPatternDepartureIndexesLocked() {
	d.fillPatternDepartureIndexesLocked(make([]patternDepartureGroup, 0, len(d.DepartureBuckets)*2))
}

func (d *graphData) fillPatternDepartureIndexesLocked(groups []patternDepartureGroup) {
	d.PatternDepartureGroups = groups[:0]
	var small, medium, large int
	for _, bucket := range d.DepartureBuckets {
		switch n := int(bucket.DepartureCount); {
		case n <= 1<<8:
			small += n
		case n <= 1<<16:
			medium += n
		default:
			large += n
		}
	}
	d.PatternIndexes8 = make([]uint8, 0, small)
	d.PatternIndexes16 = make([]uint16, 0, medium)
	d.PatternDepartureIndexes = make([]uint32, 0, large)
	type patternClock struct {
		pattern  uint32
		timezone stringID
		gtfs     bool
	}
	groupByPattern := make(map[patternClock]int, 16)
	patterns := make([]patternClock, 0, 16)
	clockKey := func(journey journeyID, pattern uint32) patternClock {
		record := d.Journeys[journey]
		return patternClock{pattern, record.DepartureTimezone, record.Flags&journeyUsesGTFSClock != 0}
	}
	counts := make([]uint32, 0, 16)
	cursors := make([]uint32, 0, 16)

	for bucketKey, bucket := range d.DepartureBuckets {
		departures := d.FlatDepartures[bucket.DepartureStart : bucket.DepartureStart+bucket.DepartureCount]
		clear(groupByPattern)
		patterns = patterns[:0]
		counts = counts[:0]
		validDepartures := 0
		for _, departure := range departures {
			journey := departure.journey()
			if int(journey) >= len(d.JourneyPatterns) {
				continue
			}
			pattern := d.JourneyPatterns[journey]
			if pattern == math.MaxUint32 {
				continue
			}
			key := clockKey(journey, pattern)
			group, exists := groupByPattern[key]
			if !exists {
				group = len(patterns)
				groupByPattern[key] = group
				patterns = append(patterns, key)
				counts = append(counts, 0)
			}
			counts[group]++
			validDepartures++
		}
		if len(patterns) == 0 {
			bucket.GroupStart = 0
			bucket.GroupCount = 0
			d.DepartureBuckets[bucketKey] = bucket
			continue
		}
		bucket.GroupStart = uint32(len(d.PatternDepartureGroups))
		bucket.GroupCount = uint32(len(patterns))
		var indexStart uint32
		switch {
		case bucket.DepartureCount <= 1<<8:
			indexStart = uint32(len(d.PatternIndexes8))
			d.PatternIndexes8 = d.PatternIndexes8[:len(d.PatternIndexes8)+validDepartures]
		case bucket.DepartureCount <= 1<<16:
			indexStart = uint32(len(d.PatternIndexes16))
			d.PatternIndexes16 = d.PatternIndexes16[:len(d.PatternIndexes16)+validDepartures]
		default:
			indexStart = uint32(len(d.PatternDepartureIndexes))
			d.PatternDepartureIndexes = d.PatternDepartureIndexes[:len(d.PatternDepartureIndexes)+validDepartures]
		}
		for index, pattern := range patterns {
			d.PatternDepartureGroups = append(d.PatternDepartureGroups, patternDepartureGroup{
				Pattern: pattern.pattern, IndexStart: indexStart, IndexCount: counts[index],
			})
			indexStart += counts[index]
		}
		cursors = cursors[:0]
		for range patterns {
			cursors = append(cursors, 0)
		}
		for departureIndex, departure := range departures {
			journey := departure.journey()
			if int(journey) >= len(d.JourneyPatterns) {
				continue
			}
			pattern := d.JourneyPatterns[journey]
			group, exists := groupByPattern[clockKey(journey, pattern)]
			if !exists || pattern == math.MaxUint32 {
				continue
			}
			record := d.PatternDepartureGroups[int(bucket.GroupStart)+group]
			position := record.IndexStart + cursors[group]
			switch {
			case bucket.DepartureCount <= 1<<8:
				d.PatternIndexes8[position] = uint8(departureIndex)
			case bucket.DepartureCount <= 1<<16:
				d.PatternIndexes16[position] = uint16(departureIndex)
			default:
				d.PatternDepartureIndexes[position] = uint32(departureIndex)
			}
			cursors[group]++
		}
		d.DepartureBuckets[bucketKey] = bucket
	}
	d.PatternDepartureGroups = clipExact(d.PatternDepartureGroups)
	d.PatternIndexes8 = clipExact(d.PatternIndexes8)
	d.PatternIndexes16 = clipExact(d.PatternIndexes16)
	d.PatternDepartureIndexes = clipExact(d.PatternDepartureIndexes)
}

func equalStopPattern(left, right []uint32) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func offsetsForCounts(counts []uint32) []uint32 {
	offsets := make([]uint32, len(counts)+1)
	for index, count := range counts {
		offsets[index+1] = offsets[index] + count
	}
	return offsets
}

func (d *graphData) planCorridor(destinations map[uint32]bool, maxVehicleLegs int) []uint8 {
	return d.amendedCorridor(destinations, maxVehicleLegs, d.amendments.Load())
}

func (d *graphData) amendedCorridor(destinations map[uint32]bool, maxVehicleLegs int, a *planAmendments) []uint8 {
	if !d.StaticRoutingReady || len(destinations) == 0 || maxVehicleLegs < 0 || maxVehicleLegs >= int(unreachableCorridorRides) {
		return nil
	}
	var key corridorKey
	if len(destinations) == 1 {
		for destination := range destinations {
			key.Destination = destination
		}
	} else {
		// Coordinates and station groups resolve to sets. Cache by the exact
		// sorted set in the same bounded LRU as individual stops.
		encoded := make([]byte, 0, 4*len(destinations))
		for _, stop := range slices.Sorted(maps.Keys(destinations)) {
			encoded = binary.LittleEndian.AppendUint32(encoded, stop)
		}
		key.Multiple = string(encoded)
	}
	d.corridorMu.Lock()
	if entry := d.corridors[key]; entry != nil && d.amendments.Load() == a && entry.maxVehicleLegs >= uint8(maxVehicleLegs) {
		d.corridorClock++
		entry.lastUsed = d.corridorClock
		result := entry.minimumRides
		d.corridorMu.Unlock()
		return result
	}
	d.corridorMu.Unlock()

	started := time.Now()
	minimumRides := d.buildPlanCorridor(destinations, maxVehicleLegs, a)
	reachableStops := 0
	for _, rides := range minimumRides {
		if rides != unreachableCorridorRides {
			reachableStops++
		}
	}
	log.Info().
		Int("destinations", len(destinations)).
		Int("max_vehicle_legs", maxVehicleLegs).
		Int("reachable_stops", reachableStops).
		Dur("duration", time.Since(started)).
		Msg("Journey graph static corridor built")
	d.corridorMu.Lock()
	defer d.corridorMu.Unlock()
	if d.amendments.Load() != a {
		return minimumRides
	}
	if d.corridors == nil {
		d.corridors = make(map[corridorKey]*corridorCacheEntry, maximumCachedCorridors)
	}
	d.corridorClock++
	d.corridors[key] = &corridorCacheEntry{minimumRides: minimumRides, maxVehicleLegs: uint8(maxVehicleLegs), lastUsed: d.corridorClock}
	if len(d.corridors) > maximumCachedCorridors {
		var oldestKey corridorKey
		oldestUse := uint64(math.MaxUint64)
		for candidateKey, entry := range d.corridors {
			if entry.lastUsed < oldestUse {
				oldestKey = candidateKey
				oldestUse = entry.lastUsed
			}
		}
		delete(d.corridors, oldestKey)
	}
	return minimumRides
}

func (d *graphData) buildPlanCorridor(destinations map[uint32]bool, maxVehicleLegs int, a *planAmendments) []uint8 {
	minimumRides := make([]uint8, len(d.Stops))
	patternRides := make([]uint8, len(d.StaticPatterns))
	for index := range minimumRides {
		minimumRides[index] = unreachableCorridorRides
	}
	for index := range patternRides {
		patternRides[index] = unreachableCorridorRides
	}
	buckets := make([][]uint32, maxVehicleLegs+1)
	for destination := range destinations {
		if int(destination) < len(minimumRides) && minimumRides[destination] != 0 {
			minimumRides[destination] = 0
			buckets[0] = append(buckets[0], destination)
		}
	}

	for rides := 0; rides <= maxVehicleLegs; rides++ {
		for cursor := 0; cursor < len(buckets[rides]); cursor++ {
			stop := buckets[rides][cursor]
			if minimumRides[stop] != uint8(rides) {
				continue
			}
			for index := d.ReverseTransferOffsets[stop]; index < d.ReverseTransferOffsets[stop+1]; index++ {
				origin := d.ReverseTransferOrigins[index]
				if minimumRides[origin] > uint8(rides) {
					minimumRides[origin] = uint8(rides)
					buckets[rides] = append(buckets[rides], origin)
				}
			}
			if rides == maxVehicleLegs {
				continue
			}
			if a != nil {
				for _, origins := range a.origins[stop] {
					for _, origin := range origins {
						if minimumRides[origin] > uint8(rides+1) {
							minimumRides[origin] = uint8(rides + 1)
							buckets[rides+1] = append(buckets[rides+1], origin)
						}
					}
				}
			}
			for index := d.ArrivalPatternOffsets[stop]; index < d.ArrivalPatternOffsets[stop+1]; index++ {
				arrival := d.ArrivalPatterns[index]
				patternID, position := uint32(arrival>>32), uint32(arrival)
				if int(patternID) >= len(d.StaticPatterns) || patternRides[patternID] <= uint8(rides+1) {
					continue
				}
				patternRides[patternID] = uint8(rides + 1)
				pattern := d.StaticPatterns[patternID]
				if position > pattern.StopCount {
					continue
				}
				for callPosition := uint32(0); callPosition < position; callPosition++ {
					origin := d.StaticPatternStops[pattern.StopStart+callPosition]
					if minimumRides[origin] > uint8(rides+1) {
						minimumRides[origin] = uint8(rides + 1)
						buckets[rides+1] = append(buckets[rides+1], origin)
					}
				}
			}
		}
	}
	return minimumRides
}
