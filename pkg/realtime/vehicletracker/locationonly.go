package vehicletracker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/realtime/realtimestore"
	"github.com/travigo/travigo/pkg/realtime/telemetry"
)

func (consumer *BatchConsumer) updateRealtimeJourneyLocationOnly(journeyID string, vehicleUpdateEvent *VehicleUpdateEvent) error {
	update := vehicleUpdateEvent.VehicleLocationUpdate
	currentTime := vehicleUpdateEvent.RecordedAt
	if currentTime.IsZero() {
		currentTime = time.Now()
	}
	if realtimeEventSuperseded(vehicleUpdateEvent, currentTime) {
		recordDatasetProcessing(vehicleUpdateEvent, telemetry.DatasetEventSuperseded)
		return nil
	}

	var cached *cachedTrackedJourney
	if hasArrivalEvidence(update) || hasCrowdingData(update) {
		var err error
		cached, err = consumer.getCachedTrackedJourney(journeyID, currentTime)
		if err != nil && hasCrowdingData(update) {
			return err
		}
		consumer.recordVehicleArrival(journeyID, vehicleUpdateEvent, cached)
	}
	crowdingUpdated, crowdingErr := consumer.updateRealtimeJourneyCrowdingOnly(journeyID, vehicleUpdateEvent, currentTime, cached)
	if crowdingErr != nil {
		return crowdingErr
	}
	if realtimeEventSuperseded(vehicleUpdateEvent, currentTime) {
		recordDatasetProcessing(vehicleUpdateEvent, telemetry.DatasetEventSuperseded)
		return nil
	}
	persisted := crowdingUpdated
	if update.Location.Type != "" {
		start := time.Now()
		err := realtimestore.UpdateLocation(
			context.Background(),
			fmt.Sprintf(ctdf.RealtimeJourneyIDFormat, update.Timeframe, journeyID),
			update.Location,
			update.Bearing,
			positionTime(vehicleUpdateEvent),
		)
		telemetry.Observe(telemetry.Persistence, time.Since(start))
		if err != nil {
			return err
		}
		persisted = true
		if vehicleUpdateEvent.SourceType == "GTFS-RT" {
			storeGTFSJourneyOwnership(context.Background(), vehicleUpdateEvent, update.IdentifyingInformation, journeyID)
		}
	}
	if persisted {
		recordDatasetProcessing(vehicleUpdateEvent, telemetry.DatasetEventPersisted)
	}
	if vehicleUpdateEvent.MessageType == VehicleUpdateEventTypeLocationOnly && (update.Location.Type != "" || crowdingUpdated) {
		telemetry.CommittedEvent(currentTime)
	}
	return nil
}

func (consumer *BatchConsumer) updateRealtimeJourneyCrowdingOnly(journeyID string, event *VehicleUpdateEvent, currentTime time.Time, cachedJourney *cachedTrackedJourney) (bool, error) {
	for attempt := 0; attempt < 2; attempt++ {
		updated, err := consumer.tryUpdateRealtimeJourneyCrowdingOnly(journeyID, event, currentTime, cachedJourney)
		if !errors.Is(err, realtimestore.ErrRealtimeJourneyConflict) {
			return updated, err
		}
	}
	return false, realtimestore.ErrRealtimeJourneyConflict
}

func (consumer *BatchConsumer) tryUpdateRealtimeJourneyCrowdingOnly(journeyID string, event *VehicleUpdateEvent, currentTime time.Time, cachedJourney *cachedTrackedJourney) (bool, error) {
	if realtimeEventSuperseded(event, currentTime) {
		return false, nil
	}
	update := event.VehicleLocationUpdate
	hasCrowding := hasCrowdingData(update)
	if !hasCrowding && update.VehicleIdentifier == "" {
		return false, nil
	}

	realtimeJourneyID := fmt.Sprintf(ctdf.RealtimeJourneyIDFormat, update.Timeframe, journeyID)
	var schedule *realtimestore.TrackerSchedule
	if cachedJourney != nil {
		schedule = cachedJourney.schedule
	}
	snapshot, err := realtimestore.FindForVehicleTrackerUpdate(context.Background(), realtimeJourneyID, schedule)
	if err != nil {
		return false, err
	}
	realtimeJourney := snapshot.Journey
	if realtimeJourney != nil {
		realtimestore.ApplyRailDetailed(context.Background(), realtimeJourney)
	}
	if realtimeJourney == nil && !hasPositiveCrowdingData(cachedJourney, update) {
		return false, nil
	}
	if realtimeJourney == nil {
		if cachedJourney == nil {
			cachedJourney, err = consumer.getCachedTrackedJourney(journeyID, currentTime)
			if err != nil {
				return false, err
			}
			schedule = cachedJourney.schedule
		}
		journey := cachedJourney.Journey
		serviceDate, _ := time.Parse(ctdf.YearMonthDayFormat, update.Timeframe)
		realtimeJourney = &ctdf.RealtimeJourney{
			PrimaryIdentifier:      realtimeJourneyID,
			ActivelyTracked:        true,
			TimeoutDurationMinutes: 10,
			Journey:                journey,
			Service:                journey.Service,
			JourneyRunDate:         ctdf.DateOf(serviceDate),
			CreationDateTime:       currentTime,
			Stops:                  map[string]*ctdf.RealtimeJourneyStops{},
		}
		snapshot.Journey = realtimeJourney
		realtimestore.ApplyRailDetailed(context.Background(), realtimeJourney)
	}

	sourceDatasetID, sourceID := crowdingSourceIDs(event.DataSource)
	previousVehicleID := realtimeJourney.VehicleRefs[sourceDatasetID]
	previousVehicleObservedAt := realtimeJourney.VehicleRefObservedAt[sourceDatasetID]
	if previousVehicleID == "" && realtimeJourney.DataSource != nil && realtimeJourney.DataSource.DatasetID == sourceDatasetID {
		previousVehicleID = realtimeJourney.VehicleRef
	}
	if previousVehicleID == "" {
		if realtimeJourney.Occupancy.DataSourceID == sourceID {
			previousVehicleID = realtimeJourney.Occupancy.VehicleID
		}
		if previousVehicleID == "" {
			previousVehicleID = railCarriageVehicleForSource(realtimeJourney, sourceID)
		}
		if previousVehicleID == "" {
			for _, stop := range realtimeJourney.Stops {
				if stop != nil && stop.Occupancy != nil && stop.Occupancy.DataSourceID == sourceID {
					previousVehicleID = stop.Occupancy.VehicleID
					break
				}
			}
		}
	}
	if previousVehicleObservedAt.IsZero() {
		previousVehicleObservedAt = latestCrowdingObservedAtForSource(realtimeJourney, sourceID)
	}
	if !previousVehicleObservedAt.IsZero() && currentTime.Before(previousVehicleObservedAt) {
		return false, nil
	}
	vehicleChanged := sourceDatasetID != "" && update.VehicleIdentifier != "" && previousVehicleID != "" && update.VehicleIdentifier != previousVehicleID &&
		(previousVehicleObservedAt.IsZero() || !currentTime.Before(previousVehicleObservedAt))
	railOccupancyChanged := false
	if vehicleChanged {
		railOccupancyChanged = clearRealtimeCrowdingForSource(realtimeJourney, sourceID, currentTime)
		if cachedJourney == nil {
			cachedJourney, err = consumer.getCachedTrackedJourney(journeyID, currentTime)
			if err != nil {
				return false, err
			}
			schedule = cachedJourney.schedule
		}
	}
	if !hasCrowding && !vehicleChanged {
		return false, nil
	}

	if hasCrowding && len(update.StopUpdates) > 0 {
		resolved := make([]resolvedStopUpdate, 0, len(update.StopUpdates))
		for _, stopUpdate := range update.StopUpdates {
			resolved = append(resolved, resolvedStopUpdate{
				update:           stopUpdate,
				journeyStopIndex: resolveStopUpdateIndex(cachedJourney, stopUpdate),
			})
		}
		for _, stopUpdate := range resolved {
			if stopUpdate.journeyStopIndex < 0 || (stopUpdate.update.Occupancy == nil && !stopUpdate.update.ClearOccupancy && !stopUpdate.update.ClearBoardingRestriction) {
				continue
			}
			call := cachedJourney.stopCall(cachedJourney.Journey, stopUpdate.journeyStopIndex)
			if call == nil {
				continue
			}
			realtimeStop := realtimeJourney.RealtimeStop(call.StopRef, stopUpdate.journeyStopIndex)
			if realtimeStop != nil {
				copy := *realtimeStop
				realtimeStop = &copy
			}
			if realtimeStop == nil && stopUpdate.update.Occupancy == nil &&
				(stopUpdate.update.ClearOccupancy || stopUpdate.update.ClearBoardingRestriction) {
				continue
			}
			if realtimeStop == nil {
				realtimeStop = &ctdf.RealtimeJourneyStops{
					StopRef: call.StopRef, JourneyStopIndex: stopUpdate.journeyStopIndex,
					TimeType: ctdf.RealtimeJourneyStopTimeEstimatedFuture,
				}
			}
			if stopUpdate.update.ClearOccupancy {
				if realtimeStop.Occupancy != nil && realtimeStop.Occupancy.DataSourceID == sourceID &&
					(stopUpdate.update.ClearOccupancyTiming == "" || realtimeStop.Occupancy.Timing == stopUpdate.update.ClearOccupancyTiming) &&
					(realtimeStop.Occupancy.VehicleID == "" || update.VehicleIdentifier == "" || realtimeStop.Occupancy.VehicleID == update.VehicleIdentifier) &&
					(realtimeStop.Occupancy.ObservedAt.IsZero() || !currentTime.Before(realtimeStop.Occupancy.ObservedAt)) {
					realtimeStop.Occupancy = nil
				}
			}
			if stopUpdate.update.ClearBoardingRestriction {
				clearRealtimeStopBoardingRestriction(realtimeStop, sourceID, update.VehicleIdentifier, currentTime)
			}
			if stopUpdate.update.Occupancy != nil {
				incoming := *stopUpdate.update.Occupancy
				incoming.ObservedAt = currentTime
				incoming.DataSourceID = sourceID
				incoming.VehicleID = update.VehicleIdentifier
				realtimeStop.Occupancy = mergeStopOccupancy(realtimeStop.Occupancy, &incoming)
			}
			realtimeJourney.SetRealtimeStop(realtimeStop)
		}
	}
	applyRealtimeJourneyOccupancy(realtimeJourney, update.Occupancy, update.ClearVehicleOccupancy, sourceID, update.VehicleIdentifier, currentTime)
	railOccupancyChanged = applyRailCarriageOccupancy(
		realtimeJourney,
		update.DetailedRailInformation,
		update.ClearRailCarriageOccupancy,
		sourceID,
		update.VehicleIdentifier,
		currentTime,
	) || railOccupancyChanged
	if realtimeJourney.ModificationDateTime.IsZero() || currentTime.After(realtimeJourney.ModificationDateTime) {
		realtimeJourney.ModificationDateTime = currentTime
	}
	realtimeJourney.RecordVehicleRefAt(update.VehicleIdentifier, event.DataSource, currentTime)
	realtimeJourney.DataSource = event.DataSource
	snapshot.Journey = realtimeJourney
	if err := realtimestore.SaveVehicleTrackerSnapshot(context.Background(), snapshot, schedule); err != nil {
		return false, err
	}
	if railOccupancyChanged {
		if update.ClearRailCarriageOccupancy || vehicleChanged {
			if err := realtimestore.ClearRailDetailedLoadingSourceAt(context.Background(), realtimeJourneyID, sourceID, currentTime); err != nil {
				return false, err
			}
		}
		if update.DetailedRailInformation != nil {
			if err := realtimestore.UpdateRailDetailedLoading(context.Background(), realtimeJourneyID, realtimeJourney.DetailedRailInformation); err != nil {
				return false, err
			}
		}
	}
	return true, nil
}

func hasCrowdingData(update *VehicleLocationUpdate) bool {
	if update == nil {
		return false
	}
	if hasRealtimeOccupancyData(update.Occupancy) || hasRailCarriageData(update) || update.ClearVehicleOccupancy {
		return true
	}
	for _, stopUpdate := range update.StopUpdates {
		if stopUpdate.Occupancy != nil || stopUpdate.ClearOccupancy || stopUpdate.ClearBoardingRestriction {
			return true
		}
	}
	return false
}

func hasPositiveCrowdingData(cachedJourney *cachedTrackedJourney, update *VehicleLocationUpdate) bool {
	if update == nil {
		return false
	}
	if hasRealtimeOccupancyData(update.Occupancy) || hasPositiveRailCarriageData(update) {
		return true
	}
	for _, stopUpdate := range update.StopUpdates {
		if stopUpdate.Occupancy != nil && resolveStopUpdateIndex(cachedJourney, stopUpdate) >= 0 {
			return true
		}
	}
	return false
}
