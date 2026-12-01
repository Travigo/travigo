package vehicletracker

import (
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
)

func hasRailCarriageData(update *VehicleLocationUpdate) bool {
	if update == nil {
		return false
	}
	if update.ClearRailCarriageOccupancy {
		return true
	}
	if update.DetailedRailInformation == nil {
		return false
	}
	for _, train := range update.DetailedRailInformation.Trains {
		if len(train.Carriages) > 0 {
			return true
		}
	}
	return false
}

func hasPositiveRailCarriageData(update *VehicleLocationUpdate) bool {
	if update == nil || update.DetailedRailInformation == nil {
		return false
	}
	for _, train := range update.DetailedRailInformation.Trains {
		for _, carriage := range train.Carriages {
			if carriage.Occupancy >= 0 {
				return true
			}
		}
	}
	return false
}

func applyRailCarriageOccupancy(
	journey *ctdf.RealtimeJourney,
	incoming *ctdf.JourneyDetailedRail,
	clear bool,
	sourceID string,
	vehicleID string,
	observedAt time.Time,
) bool {
	if journey == nil || sourceID == "" {
		return false
	}

	if incoming == nil || railCarriageCount(*incoming) == 0 {
		if !clear {
			return false
		}
		changed := clearRailCarriageOccupancyForSource(journey, sourceID, vehicleID, observedAt)
		return pruneEmptyAnonymousRailTrains(journey) || changed
	}

	incomingCarriages := make([]ctdf.RailCarriage, 0)
	for _, train := range incoming.Trains {
		incomingCarriages = append(incomingCarriages, train.Carriages...)
	}
	if len(incomingCarriages) == 0 {
		return false
	}

	totalExisting := railCarriageCount(journey.DetailedRailInformation)
	targetTrain := -1
	useWholeFormation := totalExisting == len(incomingCarriages) && totalExisting > 0
	if !useWholeFormation {
		for trainIndex, train := range journey.DetailedRailInformation.Trains {
			if anonymousRailTrainMatches(train, sourceID, len(incomingCarriages)) {
				targetTrain = trainIndex
				break
			}
		}
	}

	changed := clearRailCarriageOccupancyForSource(journey, sourceID, vehicleID, observedAt)
	if useWholeFormation {
		incomingIndex := 0
		for trainIndex := range journey.DetailedRailInformation.Trains {
			train := &journey.DetailedRailInformation.Trains[trainIndex]
			if train.Position == 0 {
				train.Position = trainIndex + 1
				changed = true
			}
			for carriageIndex := range train.Carriages {
				changed = applyRailCarriageValue(&train.Carriages[carriageIndex], incomingCarriages[incomingIndex], sourceID, vehicleID, observedAt) || changed
				incomingIndex++
			}
		}
		return pruneEmptyAnonymousRailTrains(journey) || changed
	}

	if targetTrain >= 0 {
		train := &journey.DetailedRailInformation.Trains[targetTrain]
		for carriageIndex := range train.Carriages {
			changed = applyRailCarriageValue(&train.Carriages[carriageIndex], incomingCarriages[carriageIndex], sourceID, vehicleID, observedAt) || changed
		}
		return pruneEmptyAnonymousRailTrains(journey) || changed
	}

	train := ctdf.RailTrain{Carriages: make([]ctdf.RailCarriage, 0, len(incomingCarriages))}
	for _, incomingCarriage := range incomingCarriages {
		carriage := ctdf.RailCarriage{Occupancy: -1}
		applyRailCarriageValue(&carriage, incomingCarriage, sourceID, vehicleID, observedAt)
		train.Carriages = append(train.Carriages, carriage)
	}
	journey.DetailedRailInformation.Trains = append(journey.DetailedRailInformation.Trains, train)
	pruneEmptyAnonymousRailTrains(journey)
	return true
}

func applyRailCarriageValue(
	current *ctdf.RailCarriage,
	incoming ctdf.RailCarriage,
	sourceID string,
	vehicleID string,
	observedAt time.Time,
) bool {
	if current == nil {
		return false
	}
	if incoming.Occupancy < 0 && current.OccupancyDataSourceID != sourceID {
		if current.Occupancy >= 0 || current.OccupancyDataSourceID != "" {
			return false
		}
	}
	if current.OccupancyDataSourceID != sourceID && !shouldAcceptCrowding(current.OccupancyObservedAt, observedAt) {
		return false
	}
	changed := current.Occupancy != incoming.Occupancy || current.OccupancyStatus != incoming.OccupancyStatus ||
		current.OccupancyDataSourceID != sourceID || current.OccupancyVehicleID != vehicleID ||
		!current.OccupancyObservedAt.Equal(observedAt)
	current.Occupancy = incoming.Occupancy
	current.OccupancyStatus = incoming.OccupancyStatus
	if current.VehiclePosition == 0 {
		current.VehiclePosition = incoming.VehiclePosition
	}
	current.OccupancyObservedAt = observedAt
	current.OccupancyDataSourceID = sourceID
	current.OccupancyVehicleID = vehicleID
	return changed
}

func clearRailCarriageOccupancyForSource(journey *ctdf.RealtimeJourney, sourceID, vehicleID string, observedAt time.Time) bool {
	if journey == nil || sourceID == "" {
		return false
	}
	changed := false
	trains := journey.DetailedRailInformation.Trains[:0]
	for _, train := range journey.DetailedRailInformation.Trains {
		for carriageIndex := range train.Carriages {
			carriage := &train.Carriages[carriageIndex]
			if carriage.OccupancyDataSourceID != sourceID ||
				(carriage.OccupancyVehicleID != "" && vehicleID != "" && carriage.OccupancyVehicleID != vehicleID) ||
				(!carriage.OccupancyObservedAt.IsZero() && observedAt.Before(carriage.OccupancyObservedAt)) {
				continue
			}
			clearRailCarriageOccupancy(carriage)
			changed = true
		}
		trains = append(trains, train)
	}
	journey.DetailedRailInformation.Trains = trains
	return changed
}

func pruneEmptyAnonymousRailTrains(journey *ctdf.RealtimeJourney) bool {
	if journey == nil {
		return false
	}
	trains := journey.DetailedRailInformation.Trains[:0]
	changed := false
	for _, train := range journey.DetailedRailInformation.Trains {
		if isEmptyAnonymousRailTrain(train) {
			changed = true
			continue
		}
		trains = append(trains, train)
	}
	journey.DetailedRailInformation.Trains = trains
	return changed
}

func clearRailCarriageOccupancy(carriage *ctdf.RailCarriage) {
	if carriage == nil {
		return
	}
	carriage.Occupancy = -1
	carriage.OccupancyStatus = ""
	carriage.OccupancyObservedAt = time.Time{}
	carriage.OccupancyDataSourceID = ""
	carriage.OccupancyVehicleID = ""
}

func railCarriageCount(detailed ctdf.JourneyDetailedRail) int {
	count := 0
	for _, train := range detailed.Trains {
		count += len(train.Carriages)
	}
	return count
}

func railCarriageVehicleForSource(journey *ctdf.RealtimeJourney, sourceID string) string {
	if journey == nil || sourceID == "" {
		return ""
	}
	for _, train := range journey.DetailedRailInformation.Trains {
		for _, carriage := range train.Carriages {
			if carriage.OccupancyDataSourceID == sourceID && carriage.OccupancyVehicleID != "" {
				return carriage.OccupancyVehicleID
			}
		}
	}
	return ""
}

func anonymousRailTrainMatches(train ctdf.RailTrain, sourceID string, carriageCount int) bool {
	if train.ID != "" || train.Position != 0 || len(train.Carriages) != carriageCount || carriageCount == 0 {
		return false
	}
	for index, carriage := range train.Carriages {
		if carriage.ID != "" || carriage.VehicleID != "" || carriage.VehiclePosition != index+1 || carriage.OccupancyDataSourceID != sourceID {
			return false
		}
	}
	return true
}

func isEmptyAnonymousRailTrain(train ctdf.RailTrain) bool {
	if train.ID != "" || train.Position != 0 || len(train.Carriages) == 0 {
		return false
	}
	for _, carriage := range train.Carriages {
		if carriage.ID != "" || carriage.VehicleID != "" || carriage.Occupancy >= 0 || carriage.OccupancyDataSourceID != "" ||
			carriage.OccupancyStatus != "" || carriage.CarriageType != "" || carriage.CarriageID != "" || carriage.VehicleRole != "" {
			return false
		}
	}
	return true
}
