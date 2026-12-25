package railformation

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
)

type railAllocationCallTimes struct {
	arrival   time.Time
	departure time.Time
}

type indexedRailAllocationWindow struct {
	window            ctdf.RailTrainAllocationWindow
	start             time.Time
	end               time.Time
	startTimeValid    bool
	endTimeValid      bool
	startStopIndex    int
	endStopIndex      int
	hasStartStopIndex bool
	hasEndStopIndex   bool
	valid             bool
}

// BuildRailTrainFormations materializes whole train formations for journey
// legs. This keeps short timing gaps during a station dwell from appearing as
// spurious extra formations in consumers.
func BuildRailTrainFormations(trains []ctdf.RailTrain, journey *ctdf.Journey, runDate time.Time) []ctdf.RailTrainFormation {
	if len(trains) == 0 || journey == nil {
		return nil
	}

	location, err := time.LoadLocation(journey.DepartureTimezone)
	if err != nil {
		location, err = time.LoadLocation("Europe/London")
	}
	if err != nil {
		location = time.UTC
	}
	if runDate.IsZero() {
		for _, train := range trains {
			for _, window := range railTrainAllocationWindowsForFormation(train) {
				if candidateDate, ok := parseAllocationTime(window.ValidFrom, location); ok {
					runDate = candidateDate
					break
				}
			}
			if !runDate.IsZero() {
				break
			}
		}
	}
	if runDate.IsZero() {
		return nil
	}
	serviceDate := time.Date(runDate.Year(), runDate.Month(), runDate.Day(), 0, 0, 0, 0, location)

	indexedWindows, stopIndexByCall := indexAllocationWindows(trains, journey, location)
	scheduledLegTimes := make([]railAllocationCallTimes, 0, journey.LegCount())
	for departure, arrival := range ctdf.ScheduledLegTimesOnServiceDate(journey, serviceDate) {
		scheduledLegTimes = append(scheduledLegTimes, railAllocationCallTimes{departure: departure, arrival: arrival})
	}

	formations := make([]ctdf.RailTrainFormation, 0)
	formationIndexes := make(map[string]int)
	lastDestinationCalls := make(map[string]*ctdf.JourneyCall)
	legIndex := 0
	for origin, destination := range journey.LegCalls() {
		var departure, arrival time.Time
		if legIndex < len(scheduledLegTimes) {
			departure = scheduledLegTimes[legIndex].departure
			arrival = scheduledLegTimes[legIndex].arrival
		}
		originIndex, hasOriginIndex := stopIndexByCall[origin]
		destinationIndex, hasDestinationIndex := stopIndexByCall[destination]

		type activeTrain struct {
			index int
			train ctdf.RailTrain
		}
		active := make([]activeTrain, 0, len(trains))
		for trainIndex, train := range trains {
			for _, window := range indexedWindows[trainIndex] {
				if !railAllocationWindowCoversLeg(window, departure, arrival, originIndex, destinationIndex, hasOriginIndex, hasDestinationIndex) {
					continue
				}
				unit := train
				unit.Position = window.window.Position
				unit.AllocationSequence = window.window.AllocationSequence
				unit.Reversed = window.window.Reversed
				unit.ValidFrom = ""
				unit.ValidUntil = ""
				unit.ValidFromStopRef = ""
				unit.ValidUntilStopRef = ""
				unit.AllocationWindows = nil
				active = append(active, activeTrain{index: trainIndex, train: unit})
				break
			}
		}
		if len(active) == 0 {
			legIndex++
			continue
		}
		sort.SliceStable(active, func(i, j int) bool {
			if active[i].train.Position != active[j].train.Position {
				return active[i].train.Position < active[j].train.Position
			}
			if active[i].train.AllocationSequence != active[j].train.AllocationSequence {
				return active[i].train.AllocationSequence < active[j].train.AllocationSequence
			}
			return active[i].index < active[j].index
		})

		parts := make([]string, 0, len(active))
		units := make([]ctdf.RailTrain, 0, len(active))
		for _, entry := range active {
			parts = append(parts, fmt.Sprintf("%d:%d:%t", entry.index, entry.train.Position, entry.train.Reversed))
			units = append(units, entry.train)
		}
		signature := strings.Join(parts, "|")
		window := ctdf.RailTrainFormationWindow{
			ValidFromStopRef:  origin.StopRef,
			ValidUntilStopRef: destination.StopRef,
		}
		if !departure.IsZero() {
			window.ValidFrom = departure.In(location).Format("2006-01-02T15:04:05")
		}
		if !arrival.IsZero() {
			window.ValidUntil = arrival.In(location).Format("2006-01-02T15:04:05")
		}

		formationIndex, found := formationIndexes[signature]
		if !found {
			formationIndex = len(formations)
			formationIndexes[signature] = formationIndex
			formations = append(formations, ctdf.RailTrainFormation{Trains: units})
		}
		formation := &formations[formationIndex]
		if len(formation.AllocationWindows) > 0 && lastDestinationCalls[signature] == origin {
			last := &formation.AllocationWindows[len(formation.AllocationWindows)-1]
			last.ValidUntil = window.ValidUntil
			last.ValidUntilStopRef = window.ValidUntilStopRef
		} else {
			formation.AllocationWindows = append(formation.AllocationWindows, window)
		}
		lastDestinationCalls[signature] = destination
		legIndex++
	}

	return formations
}

func railTrainAllocationWindowsForFormation(train ctdf.RailTrain) []ctdf.RailTrainAllocationWindow {
	if len(train.AllocationWindows) > 0 {
		return train.AllocationWindows
	}
	return []ctdf.RailTrainAllocationWindow{{
		AllocationSequence: train.AllocationSequence,
		Position:           train.Position,
		ValidFrom:          train.ValidFrom,
		ValidUntil:         train.ValidUntil,
		ValidFromStopRef:   train.ValidFromStopRef,
		ValidUntilStopRef:  train.ValidUntilStopRef,
		Reversed:           train.Reversed,
	}}
}

func railAllocationWindowCoversLeg(window indexedRailAllocationWindow, departure, arrival time.Time, originIndex, destinationIndex int, hasOriginIndex, hasDestinationIndex bool) bool {
	if !window.valid {
		return false
	}
	if departure.IsZero() && arrival.IsZero() && (window.startTimeValid || window.endTimeValid) && !window.hasStartStopIndex && !window.hasEndStopIndex {
		return false
	}
	if window.hasStartStopIndex && hasOriginIndex {
		if originIndex < window.startStopIndex {
			return false
		}
	} else if window.startTimeValid && !departure.IsZero() && departure.Before(window.start) {
		return false
	}
	if window.hasEndStopIndex && hasDestinationIndex {
		if destinationIndex > window.endStopIndex {
			return false
		}
	} else if window.endTimeValid && !arrival.IsZero() && arrival.After(window.end) {
		return false
	}
	return true
}
func parseAllocationTime(value string, location *time.Location) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02 15:04:05"} {
		var parsed time.Time
		var err error
		if strings.Contains(layout, "-07:00") || layout == time.RFC3339Nano {
			parsed, err = time.Parse(layout, strings.TrimSpace(value))
			if err == nil {
				return parsed.In(location), true
			}
		} else {
			parsed, err = time.ParseInLocation(layout, strings.TrimSpace(value), location)
			if err == nil {
				return parsed, true
			}
		}
	}
	return time.Time{}, false
}

// TrainsForSegment returns each unit once if it covers any leg the passenger rides.
func TrainsForSegment(trains []ctdf.RailTrain, journey *ctdf.Journey, day time.Time, board, alight int) []ctdf.RailTrain {
	if len(trains) == 0 {
		return trains
	}
	windows, _ := indexAllocationWindows(trains, journey, day.Location())
	selected := make([]ctdf.RailTrain, 0, len(trains))
	i := 0
	for departure, arrival := range ctdf.ScheduledLegTimesOnServiceDate(journey, day) {
		i++
		if i <= board {
			continue
		}
		if i > alight {
			break
		}
		for n, allocations := range windows {
			for _, window := range allocations {
				if railAllocationWindowCoversLeg(window, departure, arrival, i-1, i, true, true) {
					selected = append(selected, trains[n])
					windows[n] = nil
					break
				}
			}
		}
	}
	return selected
}

func indexAllocationWindows(trains []ctdf.RailTrain, journey *ctdf.Journey, location *time.Location) ([][]indexedRailAllocationWindow, map[*ctdf.JourneyCall]int) {
	stopIndexes := make(map[string]int, len(journey.Calls))
	duplicateStopRefs := make(map[string]bool)
	stopIndexByCall := make(map[*ctdf.JourneyCall]int, len(journey.Calls))
	for stopIndex, call := range journey.StopCalls() {
		stopIndexByCall[call] = stopIndex
		if previous, found := stopIndexes[call.StopRef]; found && call.StopRef != "" && previous != stopIndex {
			duplicateStopRefs[call.StopRef] = true
		} else if call.StopRef != "" {
			stopIndexes[call.StopRef] = stopIndex
		}
	}
	for stopRef := range duplicateStopRefs {
		delete(stopIndexes, stopRef)
	}
	indexedWindows := make([][]indexedRailAllocationWindow, len(trains))
	for trainIndex, train := range trains {
		windows := train.AllocationWindows
		if len(windows) == 0 {
			windows = railTrainAllocationWindowsForFormation(train)
		}
		for _, window := range windows {
			indexed := indexedRailAllocationWindow{window: window, valid: true}
			if window.ValidFrom != "" {
				indexed.start, indexed.startTimeValid = parseAllocationTime(window.ValidFrom, location)
				if !indexed.startTimeValid && window.ValidFromStopRef == "" {
					indexed.valid = false
				}
			}
			if window.ValidUntil != "" {
				indexed.end, indexed.endTimeValid = parseAllocationTime(window.ValidUntil, location)
				if !indexed.endTimeValid && window.ValidUntilStopRef == "" {
					indexed.valid = false
				}
			}
			if window.ValidFromStopRef != "" {
				if stopIndex, found := stopIndexes[window.ValidFromStopRef]; found {
					indexed.startStopIndex = stopIndex
					indexed.hasStartStopIndex = true
				} else if !indexed.startTimeValid {
					indexed.valid = false
				}
			}
			if window.ValidUntilStopRef != "" {
				if stopIndex, found := stopIndexes[window.ValidUntilStopRef]; found {
					indexed.endStopIndex = stopIndex
					indexed.hasEndStopIndex = true
				} else if !indexed.endTimeValid {
					indexed.valid = false
				}
			}
			indexedWindows[trainIndex] = append(indexedWindows[trainIndex], indexed)
		}
	}

	return indexedWindows, stopIndexByCall
}
