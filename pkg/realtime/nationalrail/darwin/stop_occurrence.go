package darwin

import (
	"strconv"
	"strings"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/util"
)

// darwinFormationLoadingBatchKey groups coach records reported for the same
// formation, TPL and source clocks within one Pport frame.
func darwinFormationLoadingBatchKey(formationLoading FormationLoading) string {
	clockKey := func(value string) string {
		if minute, ok := darwinClockMinute(value); ok {
			return strconv.Itoa(minute)
		}
		return strings.TrimSpace(value)
	}
	return strings.Join([]string{
		strings.TrimSpace(formationLoading.RID),
		strings.TrimSpace(formationLoading.FID),
		strings.TrimSpace(formationLoading.TPL),
		clockKey(formationLoading.WTA),
		clockKey(formationLoading.WTD),
		clockKey(formationLoading.PTA),
		clockKey(formationLoading.PTD),
	}, "\x00")
}

func darwinJourneyStopOccurrenceIndex(journey *ctdf.Journey, stop *ctdf.Stop, occurrence int) int {
	// Performance Review [Set J] [PR106] [P2] (realtime): Every reported location scans the route
	// and its aliases again, making a full status update quadratic in route length.
	// Build canonical-stop -> ordered occurrence indices once per route version
	// (or at least per status), including the terminal call and alias resolution.
	// Preserve occurrence selection on loops rather than indexing one call per stop.
	seen := 0
	for index, call := range journey.StopCalls() {
		if call.StopRef == stop.PrimaryIdentifier || util.ContainsString(stop.OtherIdentifiers, call.StopRef) {
			if seen == occurrence {
				return index
			}
			seen++
		}
	}
	return -1
}

func darwinFormationJourneyStopIndex(journey *ctdf.Journey, stop *ctdf.Stop, formationLoading FormationLoading) int {
	if journey == nil || stop == nil {
		return -1
	}

	var matches []int
	for index, call := range journey.StopCalls() {
		if call.StopRef != stop.PrimaryIdentifier && !util.ContainsString(stop.OtherIdentifiers, call.StopRef) {
			continue
		}
		matches = append(matches, index)
	}
	if len(matches) == 1 {
		return matches[0]
	}
	if len(matches) == 0 {
		return -1
	}

	bestIndex := -1
	bestScore := int(^uint(0) >> 1)
	bestIndices := make([]int, 0, len(matches))
	comparedAnyClock := false
	for _, index := range matches {
		call := journey.StopCall(index)
		if call == nil {
			continue
		}
		score, comparisons := 0, 0
		for _, candidate := range []struct {
			scheduled ctdf.ServiceTime
			reported  string
		}{
			{call.Arrival, formationLoading.WTA},
			{call.Arrival, formationLoading.PTA},
			{call.Departure, formationLoading.WTD},
			{call.Departure, formationLoading.PTD},
		} {
			if candidate.scheduled.IsZero() || candidate.reported == "" {
				continue
			}
			reported, ok := darwinClockMinute(candidate.reported)
			if !ok {
				continue
			}
			scheduled := candidate.scheduled.Hour()*60 + candidate.scheduled.Minute()
			difference := scheduled - reported
			if difference < 0 {
				difference = -difference
			}
			if difference > 720 {
				difference = 1440 - difference
			}
			score += difference
			comparisons++
		}
		if comparisons == 0 {
			continue
		}
		comparedAnyClock = true
		if score < bestScore {
			bestIndex, bestScore = index, score
			bestIndices = append(bestIndices[:0], index)
		} else if score == bestScore {
			bestIndices = append(bestIndices, index)
		}
	}

	formationID := strings.TrimSpace(formationLoading.FID)
	if !comparedAnyClock {
		return darwinUniqueFormationStopIndex(journey, matches, formationID)
	}
	if len(bestIndices) == 1 {
		return bestIndex
	}
	// A formation ID can break a tie between equally plausible clock matches,
	// but it must not redirect a uniquely clock-matched report to another visit.
	return darwinUniqueFormationStopIndex(journey, bestIndices, formationID)
}

func darwinUniqueFormationStopIndex(journey *ctdf.Journey, indices []int, formationID string) int {
	if len(indices) == 1 {
		return indices[0]
	}
	if formationID == "" {
		return -1
	}
	match := -1
	for _, index := range indices {
		call := journey.StopCall(index)
		if call == nil || call.FormationID != formationID {
			continue
		}
		if match >= 0 {
			return -1
		}
		match = index
	}
	return match
}

func darwinFormationLoadingLocationKey(call *ctdf.JourneyCall, rid string) string {
	if call == nil {
		return ""
	}

	// Keep the identity shape independent of how many times this stop appears.
	// An amendment can add or remove another visit without changing this call's
	// stable stop and schedule-clock identity. Darwin fills a missing endpoint
	// clock from the other endpoint when it builds amended paths, so normalize
	// one-sided clocks here as well.
	arrival, departure := call.Arrival, call.Departure
	if arrival.IsZero() {
		arrival = departure
	}
	if departure.IsZero() {
		departure = arrival
	}
	parts := []string{
		strings.TrimSpace(rid), call.StopRef,
		darwinCallClockKey(arrival), darwinCallClockKey(departure),
	}
	return strings.Join(parts, "\x00")
}

func darwinFormationLoadingLocationRID(locationKey string) string {
	parts := strings.SplitN(locationKey, "\x00", 2)
	if len(parts) != 2 {
		return ""
	}
	return parts[0]
}

func darwinCallClockKey(value ctdf.ServiceTime) string {
	if value.IsZero() {
		return ""
	}
	return ctdf.NewServiceTime(value.Offset() % (24 * time.Hour)).String()
}

func darwinClockMinute(value string) (int, bool) {
	value = strings.TrimSuffix(strings.TrimSpace(value), "H")
	for _, layout := range []string{"15:04:05", "15:04", "1504"} {
		if parsed, err := ctdf.ParseClock(layout, value); err == nil {
			return parsed.Hour()*60 + parsed.Minute(), true
		}
	}
	return 0, false
}
