package realtimestore

import (
	"reflect"
	"sort"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
)

// NormalizeRailTrainAllocations enriches train metadata before consolidating
// repeated provider rows for the same physical formation.
func NormalizeRailTrainAllocations(trains []ctdf.RailTrain) []ctdf.RailTrain {
	allocation := enrichRailDetailedAllocation(ctdf.JourneyDetailedRail{Trains: trains})
	return mergeIdenticalRailAllocations(allocation.Trains)
}

// mergeIdenticalRailAllocations stores repeated provider rows for one physical
// unit as one train with all of its allocation windows. Rows with different
// carriage formations remain separate even when the provider reuses the unit
// identifier.
func mergeIdenticalRailAllocations(trains []ctdf.RailTrain) []ctdf.RailTrain {
	if trains == nil {
		return nil
	}
	merged := make([]ctdf.RailTrain, 0, len(trains))
	for _, train := range trains {
		windows := railTrainAllocationWindows(train)
		train.AllocationWindows = nil

		match := -1
		if train.ID != "" {
			for index := range merged {
				if sameRailTrainFormation(merged[index], train) {
					match = index
					break
				}
			}
		}

		if match == -1 {
			train.AllocationWindows = windows
			merged = append(merged, train)
			continue
		}

		stored := &merged[match]
		if len(stored.AllocationWindows) == 0 {
			stored.AllocationWindows = railTrainAllocationWindows(*stored)
		}
		for _, window := range windows {
			if !containsRailAllocationWindow(stored.AllocationWindows, window) {
				stored.AllocationWindows = append(stored.AllocationWindows, window)
			}
		}
	}

	for index := range merged {
		train := &merged[index]
		if len(train.AllocationWindows) == 0 {
			continue
		}
		sort.SliceStable(train.AllocationWindows, func(i, j int) bool {
			left, right := train.AllocationWindows[i], train.AllocationWindows[j]
			leftHasWindow := left.ValidFrom != "" || left.ValidUntil != "" || left.ValidFromStopRef != "" || left.ValidUntilStopRef != ""
			rightHasWindow := right.ValidFrom != "" || right.ValidUntil != "" || right.ValidFromStopRef != "" || right.ValidUntilStopRef != ""
			if leftHasWindow != rightHasWindow {
				return leftHasWindow
			}
			if left.ValidFrom != right.ValidFrom {
				return left.ValidFrom < right.ValidFrom
			}
			if left.ValidUntil != right.ValidUntil {
				return left.ValidUntil < right.ValidUntil
			}
			if left.Position != right.Position {
				return left.Position < right.Position
			}
			return left.AllocationSequence < right.AllocationSequence
		})
		setRailTrainRepresentativeWindow(train)
	}

	return merged
}

func railTrainAllocationWindows(train ctdf.RailTrain) []ctdf.RailTrainAllocationWindow {
	if len(train.AllocationWindows) > 0 {
		return append([]ctdf.RailTrainAllocationWindow(nil), train.AllocationWindows...)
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

func containsRailAllocationWindow(windows []ctdf.RailTrainAllocationWindow, candidate ctdf.RailTrainAllocationWindow) bool {
	for _, window := range windows {
		if window == candidate {
			return true
		}
	}
	return false
}

func sameRailTrainFormation(first, second ctdf.RailTrain) bool {
	first = railTrainFormationIdentity(first)
	second = railTrainFormationIdentity(second)
	return reflect.DeepEqual(first, second)
}

func railTrainFormationIdentity(train ctdf.RailTrain) ctdf.RailTrain {
	train.Position = 0
	train.AllocationSequence = 0
	train.ValidFrom = ""
	train.ValidUntil = ""
	train.ValidFromStopRef = ""
	train.ValidUntilStopRef = ""
	train.AllocationWindows = nil
	train.Carriages = append([]ctdf.RailCarriage(nil), train.Carriages...)
	for index := range train.Carriages {
		train.Carriages[index].Occupancy = -1
		train.Carriages[index].OccupancyStatus = ""
		train.Carriages[index].OccupancyObservedAt = time.Time{}
		train.Carriages[index].OccupancyDataSourceID = ""
		train.Carriages[index].OccupancyVehicleID = ""
	}
	return train
}

func setRailTrainRepresentativeWindow(train *ctdf.RailTrain) {
	if train == nil || len(train.AllocationWindows) == 0 {
		return
	}
	window := train.AllocationWindows[0]
	train.Position = window.Position
	train.AllocationSequence = window.AllocationSequence
	train.ValidFrom = window.ValidFrom
	train.ValidUntil = window.ValidUntil
	train.ValidFromStopRef = window.ValidFromStopRef
	train.ValidUntilStopRef = window.ValidUntilStopRef
	train.Reversed = window.Reversed
}
