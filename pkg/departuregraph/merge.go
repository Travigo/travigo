package departuregraph

import (
	"math"
	"math/bits"
)

// mergeStagedLocked transfers the packed staging data directly. Reconstructing
// journeys and the full set of construction indexes here would hold the
// serving lock for the duration of a second timetable build.
func (d *graphData) mergeStagedLocked(staged *graphData, oldCount int, discard map[string]struct{}) {
	if len(staged.Journeys) == 0 {
		return
	}
	d.ensureStringIndexLocked()
	stringIDs := make([]stringID, staged.stringCount())
	remapString := func(id stringID) stringID {
		if mapped := stringIDs[id]; mapped != 0 || id == 0 {
			return mapped
		}
		mapped := d.intern(staged.stringView(id))
		stringIDs[id] = mapped
		return mapped
	}
	remapStop := func(id stringID) stringID {
		mapped := d.internStop(staged.stringView(id))
		stringIDs[id] = mapped
		return mapped
	}

	// Match existing journeys by primary ID, excluding the old versions of
	// changed datasets. A rollover can reuse their packed records and paths.
	ids := make([]journeyID, len(staged.Journeys))
	existing := make([]bool, len(ids))
	for i := range ids {
		ids[i] = journeyID(math.MaxUint32)
	}
	for i := 0; i < oldCount; i++ {
		record := d.Journeys[i]
		if _, removed := discard[d.stringView(record.DatasetID)]; removed {
			continue
		}
		primary, ok := staged.StringIDs[d.stringView(record.PrimaryID)]
		if !ok {
			continue
		}
		if id, ok := staged.JourneyIDs[journeyKey{PrimaryID: primary}]; ok {
			ids[id] = journeyID(i)
			existing[id] = true
		}
	}
	// The staging graph is private to this refresh and consumed here.
	staged.StringIDs, staged.JourneyIDs, staged.TemplateHashes, staged.StopIDs = nil, nil, nil, nil
	templates := make(map[uint64]uint32)
	for i, source := range staged.Journeys {
		if existing[i] {
			continue
		}
		record := source
		record.PrimaryID = remapString(source.PrimaryID)
		record.ServiceRef = remapString(source.ServiceRef)
		record.OperatorRef = remapString(source.OperatorRef)
		record.DepartureTimezone = remapString(source.DepartureTimezone)
		record.DestinationDisplay = remapString(source.DestinationDisplay)
		record.DatasetID = remapString(source.DatasetID)
		record.BlockNumber = remapString(source.BlockNumber)
		record.PathStart = uint32(len(d.PathTimes))
		d.PathTimes = append(d.PathTimes, staged.PathTimes[source.PathStart:source.PathStart+source.PathCount]...)
		record.ReplacementStart = uint32(len(d.Replacements))
		for _, replacement := range staged.Replacements[source.ReplacementStart : source.ReplacementStart+source.ReplacementCount] {
			d.Replacements = append(d.Replacements, remapString(replacement))
		}
		key := uint64(source.TemplateStart)<<32 | uint64(source.PathCount)
		if start, ok := templates[key]; ok {
			record.TemplateStart = start
		} else {
			record.TemplateStart = uint32(len(d.PathTemplates))
			templates[key] = record.TemplateStart
			for _, template := range staged.PathTemplates[source.TemplateStart : source.TemplateStart+source.PathCount] {
				template.OriginStopRef = remapStop(template.OriginStopRef)
				template.DestinationStopRef = remapStop(template.DestinationStopRef)
				template.OriginPlatform = remapString(template.OriginPlatform)
				template.DestinationDisplay = remapString(template.DestinationDisplay)
				d.PathTemplates = append(d.PathTemplates, template)
			}
		}
		ids[i] = journeyID(len(d.Journeys))
		d.Journeys = append(d.Journeys, record)
	}
	staged.Journeys, staged.PathTimes, staged.PathTemplates, staged.Replacements = nil, nil, nil, nil
	if d.Departures == nil {
		d.Departures = make(map[bucketKey][]departureEntry)
	}
	if d.DayJourneyBits == nil {
		d.DayJourneyBits = make(map[dayKey][]uint64)
	}
	for key, entries := range staged.Departures {
		target := bucketKey{Day: key.Day, StopRef: remapStop(key.StopRef)}
		// Filter and remap in place. Only overlapping lazy fills need appending.
		mapped := entries[:0]
		for _, entry := range entries {
			sourceID := entry.journey()
			id := ids[sourceID]
			if existing[sourceID] && (d.CompleteDays[key.Day] || d.hasJourneyOnDayLocked(key.Day, id)) {
				continue
			}
			if packed, ok := packDepartureEntry(id, entry.pathIndex(), entry.departureSeconds()); ok {
				mapped = append(mapped, packed)
			}
		}
		if len(mapped) > 0 {
			if prior := d.Departures[target]; len(prior) > 0 {
				mapped = append(mapped, prior...)
			}
			d.Departures[target] = mapped
		}
	}
	staged.Departures = nil
	for day, words := range staged.DayJourneyBits {
		for index, word := range words {
			for word != 0 {
				sourceID := index*64 + bits.TrailingZeros64(word)
				id := ids[sourceID]
				if !existing[sourceID] || (!d.CompleteDays[day] && !d.hasJourneyOnDayLocked(day, id)) {
					d.setJourneyOnDayLocked(day, id)
				}
				word &= word - 1
			}
		}
	}
	for index, word := range staged.pendingGTFSClocks {
		for word != 0 {
			id := ids[index*64+bits.TrailingZeros64(word)]
			d.Journeys[id].Flags |= journeyUsesGTFSClock
			word &= word - 1
		}
	}
	d.JourneyIDs = nil
	d.TemplateHashes = nil
}
