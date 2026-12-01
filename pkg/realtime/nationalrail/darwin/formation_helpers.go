package darwin

import (
	"strconv"
	"strings"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
)

func buildDarwinRailTrains(scheduleFormation ScheduleFormations) []ctdf.RailTrain {
	trains := make([]ctdf.RailTrain, 0, len(scheduleFormation.Formations))
	for formationIndex, formation := range scheduleFormation.Formations {
		train := ctdf.RailTrain{
			ID:          formation.FID,
			Position:    formationIndex + 1,
			TrainLength: len(formation.Coaches),
			Carriages:   make([]ctdf.RailCarriage, 0, len(formation.Coaches)),
		}

		for _, carriage := range formation.Coaches {
			toilets := []ctdf.RailCarriageToilet{}

			for _, toilet := range carriage.Toilets {
				toilets = append(toilets, ctdf.RailCarriageToilet{
					Type:   toilet.Type,
					Status: toilet.Status,
				})
			}
			train.Carriages = append(train.Carriages, ctdf.RailCarriage{
				ID:             carriage.Number,
				VehicleRole:    ctdf.RailCarriageVehicleRolePassenger,
				SeatingClasses: darwinSeatingClasses(carriage.SeatingClass),
				Toilets:        toilets,
				Occupancy:      -1,
			})
		}

		trains = append(trains, train)
	}

	return trains
}

func darwinSeatingClasses(value string) []ctdf.JourneyDetailedRailSeating {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "first", "f", "1":
		return []ctdf.JourneyDetailedRailSeating{ctdf.JourneyDetailedRailSeatingFirst}
	case "standard", "s", "2":
		return []ctdf.JourneyDetailedRailSeating{ctdf.JourneyDetailedRailSeatingStandard}
	case "":
		return nil
	default:
		return []ctdf.JourneyDetailedRailSeating{ctdf.JourneyDetailedRailSeatingUnknown}
	}
}

func applyDarwinFormationLoading(realtimeJourney *ctdf.RealtimeJourney, formationLoading FormationLoading) bool {
	if len(formationLoading.Loading) == 0 {
		return false
	}
	type coachLoading struct {
		coachNumber string
		occupancy   int
	}
	validLoadings := make([]coachLoading, 0, len(formationLoading.Loading))
	for _, loading := range formationLoading.Loading {
		occupancy, err := strconv.Atoi(strings.TrimSpace(loading.LoadingPercentage))
		if err != nil || occupancy < 0 || occupancy > 100 || strings.TrimSpace(loading.CoachNumber) == "" {
			continue
		}
		validLoadings = append(validLoadings, coachLoading{coachNumber: loading.CoachNumber, occupancy: occupancy})
	}
	if len(validLoadings) == 0 {
		return false
	}
	trainIndex := findDarwinRailTrain(
		realtimeJourney.DetailedRailInformation.Trains,
		formationLoading.FID,
		formationLoading.Loading,
	)
	if trainIndex < 0 {
		realtimeJourney.DetailedRailInformation.Trains = append(realtimeJourney.DetailedRailInformation.Trains, ctdf.RailTrain{
			ID:       formationLoading.FID,
			Position: len(realtimeJourney.DetailedRailInformation.Trains) + 1,
		})
		trainIndex = len(realtimeJourney.DetailedRailInformation.Trains) - 1
	}

	train := &realtimeJourney.DetailedRailInformation.Trains[trainIndex]
	for carriageIndex := range train.Carriages {
		carriage := &train.Carriages[carriageIndex]
		if carriage.OccupancyDataSourceID == "" || carriage.OccupancyDataSourceID == darwinCrowdingSourceID {
			clearDarwinCarriageOccupancy(carriage)
		}
	}
	observedAt := formationLoading.ObservedAt
	if observedAt.IsZero() {
		observedAt = time.Now().UTC()
	}
	for _, loading := range validLoadings {
		carriageFound := false

		for carriageIndex := range train.Carriages {
			if train.Carriages[carriageIndex].ID == loading.coachNumber {
				carriage := &train.Carriages[carriageIndex]
				if carriage.OccupancyDataSourceID == "" || carriage.OccupancyDataSourceID == darwinCrowdingSourceID ||
					!observedAt.Before(carriage.OccupancyObservedAt) {
					setDarwinCarriageOccupancy(carriage, loading.occupancy, formationLoading.RID, observedAt)
				}
				carriageFound = true
				break
			}
		}

		if !carriageFound {
			carriage := ctdf.RailCarriage{
				ID:          loading.coachNumber,
				VehicleRole: ctdf.RailCarriageVehicleRolePassenger,
				Occupancy:   -1,
			}
			setDarwinCarriageOccupancy(&carriage, loading.occupancy, formationLoading.RID, observedAt)
			train.Carriages = append(train.Carriages, carriage)
		}
	}
	return true
}

func clearDarwinFormationLoading(realtimeJourney *ctdf.RealtimeJourney, formationID string) bool {
	trainIndex := findDarwinRailTrain(realtimeJourney.DetailedRailInformation.Trains, formationID, nil)
	if trainIndex < 0 {
		return false
	}
	for carriageIndex := range realtimeJourney.DetailedRailInformation.Trains[trainIndex].Carriages {
		carriage := &realtimeJourney.DetailedRailInformation.Trains[trainIndex].Carriages[carriageIndex]
		if carriage.OccupancyDataSourceID == "" || carriage.OccupancyDataSourceID == darwinCrowdingSourceID {
			clearDarwinCarriageOccupancy(carriage)
		}
	}
	return true
}

func setDarwinCarriageOccupancy(carriage *ctdf.RailCarriage, occupancy int, vehicleID string, observedAt time.Time) {
	carriage.Occupancy = occupancy
	carriage.OccupancyStatus = ""
	carriage.OccupancyObservedAt = observedAt
	carriage.OccupancyDataSourceID = darwinCrowdingSourceID
	carriage.OccupancyVehicleID = vehicleID
}

func clearDarwinCarriageOccupancy(carriage *ctdf.RailCarriage) {
	carriage.Occupancy = -1
	carriage.OccupancyStatus = ""
	carriage.OccupancyObservedAt = time.Time{}
	carriage.OccupancyDataSourceID = ""
	carriage.OccupancyVehicleID = ""
}

func findDarwinRailTrain(trains []ctdf.RailTrain, formationID string, loadings []FormationLoadingLoading) int {
	if formationID != "" {
		for trainIndex := range trains {
			if strings.TrimSpace(trains[trainIndex].ID) == strings.TrimSpace(formationID) {
				return trainIndex
			}
		}
		return -1
	}

	if len(loadings) == 0 {
		return -1
	}

	matchingTrain := -1
	for trainIndex, train := range trains {
		if !railTrainContainsAllCoaches(train, loadings) {
			continue
		}
		if matchingTrain >= 0 {
			return -1
		}
		matchingTrain = trainIndex
	}

	return matchingTrain
}

func railTrainContainsAllCoaches(train ctdf.RailTrain, loadings []FormationLoadingLoading) bool {
	if len(loadings) == 0 {
		return false
	}

	coachIDs := make(map[string]struct{}, len(train.Carriages))
	for _, carriage := range train.Carriages {
		coachIDs[carriage.ID] = struct{}{}
	}
	for _, loading := range loadings {
		if _, found := coachIDs[loading.CoachNumber]; !found {
			return false
		}
	}

	return true
}
