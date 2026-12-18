package vehicletracker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/realtime/journeyperformance"
	"github.com/travigo/travigo/pkg/realtime/realtimestore"
	"github.com/travigo/travigo/pkg/realtime/telemetry"
	"github.com/travigo/travigo/pkg/realtime/vehicledataprovider/dvlaves"
	"github.com/travigo/travigo/pkg/realtime/vehicletracker/identifiers"
	"github.com/travigo/travigo/pkg/redis_client"
)

func (consumer *BatchConsumer) updateRealtimeJourney(journeyID string, vehicleUpdateEvent *VehicleUpdateEvent) error {
	currentTime := vehicleUpdateEvent.RecordedAt
	if currentTime.IsZero() {
		currentTime = time.Now()
	}
	update := vehicleUpdateEvent.VehicleLocationUpdate
	if !hasRealtimeUpdateData(update) {
		return errors.New("realtime update has no stop predictions, actuals, or location")
	}
	serviceDate, err := time.Parse("2006-01-02", update.Timeframe)
	if err != nil {
		return fmt.Errorf("invalid realtime timeframe %q: %w", update.Timeframe, err)
	}

	cachedJourney, err := consumer.getCachedTrackedJourney(journeyID, currentTime)
	if err != nil {
		return err
	}
	if cachedJourney.Journey == nil || len(cachedJourney.Journey.Calls) == 0 {
		return errors.New("tracked journey could not be loaded")
	}
	// Count a cache hit once per observation. Reusing a journey for the
	// performance record or a write retry is not a second feed observation.
	consumer.recordVehicleArrival(journeyID, vehicleUpdateEvent, cachedJourney)
	err = consumer.tryUpdateRealtimeJourney(journeyID, vehicleUpdateEvent, cachedJourney, currentTime, serviceDate)
	if errors.Is(err, realtimestore.ErrRealtimeJourneyConflict) {
		// Only compare against the watermark of this feed's admitted stream.
		if realtimeEventSuperseded(vehicleUpdateEvent, vehicleUpdateEvent.RecordedAt) {
			recordDatasetProcessing(vehicleUpdateEvent, telemetry.DatasetEventSuperseded)
			return nil
		}
		// Recompute against the winning write while this delivery is still held.
		return consumer.tryUpdateRealtimeJourney(journeyID, vehicleUpdateEvent, cachedJourney, currentTime, serviceDate)
	}
	return err
}

func realtimeEventSuperseded(event *VehicleUpdateEvent, observedAt time.Time) bool {
	localID := event.LocalID
	if localID == "" {
		return false
	}
	if observedAt.IsZero() {
		observedAt = time.Now()
	}
	m := admissionFor(event, event.VehicleLocationUpdate.IdentifyingInformation)
	latest, err := redis_client.Client.HGet(context.Background(), identifiers.MappingKey(m.id), m.stream).Int64()
	return err == nil && latest > observedAt.UnixNano()
}

func (consumer *BatchConsumer) tryUpdateRealtimeJourney(journeyID string, vehicleUpdateEvent *VehicleUpdateEvent, cachedJourney *cachedTrackedJourney, currentTime, serviceDate time.Time) error {
	ctx := context.Background()
	update := vehicleUpdateEvent.VehicleLocationUpdate
	realtimeJourneyIdentifier := fmt.Sprintf(ctdf.RealtimeJourneyIDFormat, update.Timeframe, journeyID)
	var lookup func([]string) (map[string]*ctdf.Stop, error)
	if vehicleUpdateEvent.SourceType == "GTFS-RT" && update.IdentifyingInformation["MatchPlatformChanges"] == "true" {
		lookup = lookupTrackedStops
	}
	hasLifecycle := siriLifecycle(vehicleUpdateEvent)
	resolvedStopUpdates := resolveStopUpdates(cachedJourney, update.StopUpdates, lookup)
	discardSkippedTimes(update.IdentifyingInformation, resolvedStopUpdates)
	if hasLifecycle && update.IdentifyingInformation[SIRICancellationOnly] == "true" {
		zone := consumer.loadLocation(cachedJourney.Journey.DepartureTimezone)
		update, resolvedStopUpdates = constrainSIRICancellationSnapshot(cachedJourney, update, resolvedStopUpdates, serviceDate, zone, time.Now(), vehicleUpdateEvent.RecordedAt)
		if update == nil {
			return nil
		}
	}
	hasTimingPredictions, hasPlatformObservation := false, false
	for _, resolved := range resolvedStopUpdates {
		if resolved.journeyStopIndex >= 0 {
			hasTimingPredictions = hasTimingPredictions || stopUpdateHasTimePrediction(resolved.update)
			if lookup != nil && resolved.update.HasStopSequence {
				// A report of the scheduled platform is also an observation,
				// including before any other realtime updates have arrived.
				call := cachedJourney.stopCall(cachedJourney.Journey, resolved.journeyStopIndex)
				hasPlatformObservation = hasPlatformObservation || resolved.platform != "" ||
					(call != nil && resolved.update.StopID == call.StopRef)
			}
		}
	}
	performanceDateValid := cachedJourney.Journey.Availability == nil || cachedJourney.Journey.Availability.MatchDate(serviceDate)
	if len(update.ActualStopUpdates) > 0 && len(update.StopUpdates) == 0 && update.IdentifyingInformation[SIRIJourneyCancellation] == "" && update.Location.Type == "" &&
		!hasRealtimeOccupancyData(update.Occupancy) && !hasRailCarriageData(update) && !update.ClearVehicleOccupancy {
		// Retrospective actual-only messages contribute performance evidence but
		// must not create or refresh a live realtime journey snapshot.
		if !performanceDateValid {
			return nil
		}
		actualJourney := &ctdf.RealtimeJourney{
			PrimaryIdentifier: journeyID,
			Journey:           cachedJourney.Journey,
			Service:           cachedJourney.Journey.Service,
			JourneyRunDate:    serviceDate,
		}
		return queueActualStopObservations(ctx, actualJourney, cachedJourney.StopOccurrences, update.ActualStopUpdates, vehicleUpdateEvent, currentTime)
	}
	if performanceDateValid && len(update.ActualStopUpdates) > 0 {
		// Capture actual evidence before live snapshot work so a conflict or
		// failed snapshot write cannot discard an otherwise valid outcome.
		actualJourney := &ctdf.RealtimeJourney{
			PrimaryIdentifier: journeyID,
			Journey:           cachedJourney.Journey,
			Service:           cachedJourney.Journey.Service,
			JourneyRunDate:    serviceDate,
		}
		if err := queueActualStopObservations(ctx, actualJourney, cachedJourney.StopOccurrences, update.ActualStopUpdates, vehicleUpdateEvent, currentTime); err != nil {
			log.Warn().Err(err).Str("journey", journeyID).Msg("Failed to queue journey performance observations")
		}
	}
	snapshot, err := realtimestore.FindForVehicleTrackerUpdate(ctx, realtimeJourneyIdentifier, cachedJourney.schedule)
	if err != nil {
		return err
	}
	realtimeJourney := snapshot.Journey
	sourceDatasetID, sourceID := crowdingSourceIDs(vehicleUpdateEvent.DataSource)
	var cancellationTimes map[string]time.Time
	var prefix string
	hasDatedState := !realtimeJourney.DatedCancellationDeadline().IsZero()
	gtfsChange := vehicleUpdateEvent.SourceType == "GTFS-RT" && performanceDateValid &&
		(update.IdentifyingInformation[GTFSChange] != "" || hasDatedState)
	if hasLifecycle || gtfsChange {
		prefix = cancellationPrefix + vehicleUpdateEvent.SourceType + ":" + sourceID + "\x00"
	}
	if gtfsChange {
		update, hasLifecycle = gtfsLifecycle(cachedJourney, update, resolvedStopUpdates, realtimeJourney, prefix)
	}
	if lookup != nil && realtimeJourney != nil && currentTime.Before(realtimeJourney.VehicleRefObservedAt[sourceDatasetID]) {
		// The persisted source watermark also covers platform-only assignments
		// and reinstatements, unlike the timing freshness timestamp.
		return nil
	}
	if hasLifecycle && realtimeJourney != nil && !currentTime.After(realtimeJourney.VehicleRefObservedAt[sourceDatasetID]) {
		return nil
	}
	if hasLifecycle {
		update, cancellationTimes = mergeCancellationClaims(cachedJourney, realtimeJourney, update, resolvedStopUpdates, prefix, currentTime)
	}
	// Predictions from other feeds must respect existing cancellations
	// before they can refresh the journey timestamp or reset the offset.
	checkCancellations := hasLifecycle || hasDatedState
	if checkCancellations {
		wholeCancelled := update.IdentifyingInformation[SIRIJourneyCancellation] == SIRICancelled ||
			(realtimeJourney != nil && realtimeJourney.Cancelled && update.IdentifyingInformation[SIRIJourneyCancellation] != SIRIReinstated)
		hasTimingPredictions = false
		for _, r := range resolvedStopUpdates {
			hasTimingPredictions = hasTimingPredictions || lifecycleForecastUpdate(cachedJourney, realtimeJourney, update, r, wholeCancelled)
		}
	}

	if realtimeJourney != nil {
		realtimestore.ApplyRailDetailed(ctx, realtimeJourney)
	}
	// A new feed message may include an older position alongside fresh
	// predictions. Ignore only the stale fix, including for progress and history.
	positionAt := positionTime(vehicleUpdateEvent)
	if positionAt.IsZero() {
		positionAt = currentTime
	}
	if update.Location.Type != "" && realtimeJourney != nil && realtimeJourney.VehicleLocationObservedAt != nil && positionAt.Before(*realtimeJourney.VehicleLocationObservedAt) {
		withoutPosition := *update
		withoutPosition.Location = ctdf.Location{}
		update = &withoutPosition
		if !hasRealtimeUpdateData(update) {
			recordDatasetProcessing(vehicleUpdateEvent, telemetry.DatasetEventSuperseded)
			return nil
		}
	}
	tripForecast := update.TripDelaySeconds != nil && !hasTimingPredictions && update.Location.Type == "" && performanceDateValid
	if tripForecast && realtimeJourney != nil {
		stronger := realtimeJourney.Reliability != ctdf.RealtimeJourneyReliabilityTripDelay && len(realtimeJourney.Stops) > 0
		if currentTime.Before(realtimeJourney.ModificationDateTime) || (stronger && currentTime.Sub(realtimeJourney.ModificationDateTime) < 5*time.Minute) {
			// A trip-wide delay must never refresh or overwrite fresh stop predictions.
			return nil
		}
	}
	if realtimeJourney == nil && update.Location.Type == "" && !hasTimingPredictions && !hasPlatformObservation && !hasLifecycle && !tripForecast && !hasPositiveCrowdingData(cachedJourney, update) {
		recordDatasetProcessing(vehicleUpdateEvent, telemetry.DatasetEventNoResolvedPrediction)
		return nil
	}
	realtimeJourneyReliability := ctdf.RealtimeJourneyReliabilityLocationWithoutTrack
	if hasTimingPredictions {
		realtimeJourneyReliability = ctdf.RealtimeJourneyReliabilityExternalProvided
	}

	newRealtimeJourney := false
	if realtimeJourney != nil && realtimeJourney.Journey == nil {
		log.Error().Msg("RealtimeJourney without a Journey found, deleting")
		// realtimeJourneysCollection.DeleteOne(context.Background(), searchQuery) TODO
		return errors.New("RealtimeJourney without a Journey found, deleting")
	}

	var historyKey string
	if update.Location.Type == "Point" {
		historyKey = vehicleHistoryKey(vehicleUpdateEvent)
	}
	journey := cachedJourney.Journey
	if journey == nil || len(journey.Calls) == 0 {
		return errors.New("tracked journey has no path")
	}
	journeyTimezone := consumer.loadLocation(journey.DepartureTimezone)
	if update.Location.Type == "Point" {
		journey = cachedJourney.journeyForMatching()
	}

	if realtimeJourney == nil {
		realtimeJourney = &ctdf.RealtimeJourney{
			PrimaryIdentifier:      realtimeJourneyIdentifier,
			ActivelyTracked:        (!hasPlatformObservation && !hasLifecycle) || hasTimingPredictions || update.Location.Type != "" || tripForecast,
			TimeoutDurationMinutes: 10,
			Journey:                journey,
			Service:                journey.Service,

			CreationDateTime: currentTime,

			Stops: map[string]*ctdf.RealtimeJourneyStops{},
		}
		if consumer.vehicleEnrichmentEnabled && update.VehicleDataProvider == dvlaves.ProviderID {
			realtimeJourney.VehicleRegistration = update.VehicleRegistration
		}
		newRealtimeJourney = true
	} else {
		if !hasTimingPredictions {
			realtimeJourneyReliability = realtimeJourney.Reliability
		}
		if (lookup != nil || hasLifecycle) && (hasTimingPredictions || tripForecast || update.Location.Type != "") {
			realtimeJourney.ActivelyTracked = true
		}
		realtimeJourney.Journey = journey
		realtimeJourney.Service = journey.Service
		if realtimeJourney.VehicleRegistration != "" && update.VehicleRegistration != "" &&
			update.VehicleRegistration != realtimeJourney.VehicleRegistration {
			realtimeJourney.VehicleRegistration = ""
			realtimeJourney.DetailedMotorvehicleInformation = ctdf.JourneyDetailedBus{}
		}
	}
	if newRealtimeJourney {
		realtimestore.ApplyRailDetailed(ctx, realtimeJourney)
	}
	realtimeJourney.JourneyRunDate = serviceDate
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
	crowdingFresh := previousVehicleObservedAt.IsZero() || !currentTime.Before(previousVehicleObservedAt)
	vehicleChanged := sourceDatasetID != "" && update.VehicleIdentifier != "" && previousVehicleID != "" && update.VehicleIdentifier != previousVehicleID
	railOccupancyChanged := false
	if vehicleChanged && crowdingFresh {
		railOccupancyChanged = clearRealtimeCrowdingForSource(realtimeJourney, sourceID, currentTime)
	}

	offset := realtimeJourney.Offset
	if hasTimingPredictions {
		offset = 0
	}
	var historyPosition journeyPositionMatch
	positionMatched := false
	if update.Location.Type == "Point" {
		historyPosition, positionMatched = matchJourneyPositionWithStopFallback(journey, update.Location)
	}

	journeyStopUpdates := map[string]*ctdf.RealtimeJourneyStops{}
	nextStopIndex := -1
	// GPS can generate estimates when the feed supplies no stop predictions.
	preservePredictions := !hasTimingPredictions && realtimeJourney.Reliability == ctdf.RealtimeJourneyReliabilityExternalProvided && currentTime.Sub(realtimeJourney.ModificationDateTime) < 5*time.Minute && len(realtimeJourney.Stops) > 0
	if preservePredictions && positionMatched {
		nextStopIndex = historyPosition.PathIndex + 1
	} else if !hasTimingPredictions && positionMatched {
		pathIndex := historyPosition.PathIndex
		origin, destination := cachedJourney.legEndpoints(journey, pathIndex)
		nextStopIndex = pathIndex + 1
		if historyPosition.UsedGlobalTrack {
			realtimeJourneyReliability = ctdf.RealtimeJourneyReliabilityLocationWithoutTrack
		} else {
			realtimeJourneyReliability = ctdf.RealtimeJourneyReliabilityLocationWithTrack
		}
		destinationArrivalTimeWithDate := stopPredictionTime(destination.Arrival, time.Time{}, 0, serviceDate, journeyTimezone)
		originDepartureTimeWithDate := stopPredictionTime(origin.Departure, time.Time{}, 0, serviceDate, journeyTimezone)

		// How long it take to travel between origin & destination
		currentPathTraversalTime := destinationArrivalTimeWithDate.Sub(originDepartureTimeWithDate)

		// How far we are between origin & departure (% of journey path, NOT time or metres)
		// TODO: this is a hack, replace with actual distance
		currentPathPercentageComplete := historyPosition.LegProgress

		// Calculate what the expected time of the current position of the vehicle should be
		currentPathPositionExpectedTime := originDepartureTimeWithDate.Add(
			time.Duration(int(currentPathPercentageComplete * float64(currentPathTraversalTime.Nanoseconds()))))

		// Offset is how far behind or ahead the vehicle is from its positions expected time
		offset = positionAt.Sub(currentPathPositionExpectedTime).Round(10 * time.Second)

		// If the offset is too small then just turn it to zero so we can mark buses as on time
		if absDuration(offset) <= 45*time.Second {
			offset = time.Duration(0)
		}

		// Calculate all the estimated stop arrival & departure times. A vehicle
		// cannot leave a timed stop before its scheduled departure, so its delay
		// can be absorbed by scheduled dwell time before calculating later calls.
		if newRealtimeJourney || realtimeJourney.NextStopIndex != nextStopIndex || realtimeJourney.Offset != offset || futureStopsNeedRebuild(realtimeJourney, cachedJourney.StopKeys, pathIndex, offset, journeyTimezone) {
			for _, stopUpdate := range estimateFutureStops(realtimeJourney.Journey, pathIndex, offset) {
				stopUpdate.ArrivalTime = stopPredictionTime(stopUpdate.ArrivalTime, time.Time{}, 0, serviceDate, journeyTimezone)
				stopUpdate.DepartureTime = stopPredictionTime(stopUpdate.DepartureTime, time.Time{}, 0, serviceDate, journeyTimezone)
				journeyStopUpdates[ctdf.RealtimeJourneyStopKey(stopUpdate.StopRef, stopUpdate.JourneyStopIndex)] = stopUpdate
			}
		}
	} else if tripForecast {
		realtimeJourneyReliability = ctdf.RealtimeJourneyReliabilityTripDelay
		offset = time.Duration(*update.TripDelaySeconds) * time.Second
		journeyStopUpdates = tripDelayForecast(journey, serviceDate, currentTime, offset)
		if len(journeyStopUpdates) == 0 {
			return nil
		}
	} else if hasTimingPredictions {
		for _, resolved := range resolvedStopUpdates {
			stopUpdate := resolved.update
			if !stopUpdateHasTimePrediction(stopUpdate) || (checkCancellations && !lifecycleForecastUpdate(cachedJourney, realtimeJourney, update, resolved, false)) {
				continue
			}
			journeyStopIndex := resolved.journeyStopIndex
			if journeyStopIndex < 0 {
				continue
			}
			arrivalTime := stopUpdate.ArrivalTime
			departureTime := stopUpdate.DepartureTime
			call := cachedJourney.stopCall(journey, journeyStopIndex)
			if call == nil {
				continue
			}
			scheduledArrivalTime, scheduledDepartureTime := call.Arrival, call.Departure
			if call.End {
				scheduledDepartureTime = scheduledArrivalTime
			}

			arrivalTime = stopPredictionTime(arrivalTime, scheduledArrivalTime, stopUpdate.ArrivalOffset, serviceDate, journeyTimezone)
			departureTime = stopPredictionTime(departureTime, scheduledDepartureTime, stopUpdate.DepartureOffset, serviceDate, journeyTimezone)
			if (stopUpdate.DepartureTime.IsZero() || stopUpdate.DepartureTime.Year() == 1970) && arrivalTime.After(departureTime) && !departureTime.IsZero() {
				departureTime = arrivalTime
			}

			realtimeStop := &ctdf.RealtimeJourneyStops{
				StopRef:          call.StopRef,
				JourneyStopIndex: journeyStopIndex,
				TimeType:         ctdf.RealtimeJourneyStopTimeEstimatedFuture,

				ArrivalTime:   arrivalTime,
				DepartureTime: departureTime,
			}
			key := ctdf.RealtimeJourneyStopKey(realtimeStop.StopRef, realtimeStop.JourneyStopIndex)
			if existing := journeyStopUpdates[key]; existing != nil {
				if realtimeStop.ArrivalTime.IsZero() || realtimeStop.ArrivalTime.Year() == 1970 {
					realtimeStop.ArrivalTime = existing.ArrivalTime
				}
				if realtimeStop.DepartureTime.IsZero() || realtimeStop.DepartureTime.Year() == 1970 {
					realtimeStop.DepartureTime = existing.DepartureTime
				}
			}
			journeyStopUpdates[key] = realtimeStop
		}

		if positionMatched {
			nextStopIndex = historyPosition.PathIndex + 1
		}
	}
	// Forecast origin and freshness live on the journey. Do not let a
	// partial replacement promote older estimates from a different source.
	if len(journeyStopUpdates) > 0 && (realtimeJourneyReliability != realtimeJourney.Reliability || currentTime.Sub(realtimeJourney.ModificationDateTime) >= 5*time.Minute) {
		for key, previous := range realtimeJourney.Stops {
			if previous == nil || previous.TimeType != ctdf.RealtimeJourneyStopTimeEstimatedFuture {
				continue
			}
			if previous.Occupancy == nil && previous.Platform == "" && !previous.IsArrivalCancelled() && !previous.IsDepartureCancelled() {
				delete(realtimeJourney.Stops, key)
			} else {
				retained := *previous
				retained.ArrivalTime, retained.DepartureTime = time.Time{}, time.Time{}
				realtimeJourney.Stops[key] = &retained
			}
		}
	}
	var platformAuthoritative map[string]bool
	if lookup != nil {
		platformAuthoritative = applyGTFSPlatformUpdates(cachedJourney, realtimeJourney, journeyStopUpdates, resolvedStopUpdates, currentTime, sourceDatasetID)
	}

	clearedStopOccupancy := make(map[string]struct{})
	for _, resolved := range resolvedStopUpdates {
		if !crowdingFresh {
			continue
		}
		if resolved.journeyStopIndex < 0 || (resolved.update.Occupancy == nil && !resolved.update.ClearOccupancy && !resolved.update.ClearBoardingRestriction) {
			continue
		}
		call := cachedJourney.stopCall(journey, resolved.journeyStopIndex)
		if call == nil {
			continue
		}
		key := ctdf.RealtimeJourneyStopKey(call.StopRef, resolved.journeyStopIndex)
		stop := journeyStopUpdates[key]
		if stop == nil {
			if existing := realtimeJourney.RealtimeStop(call.StopRef, resolved.journeyStopIndex); existing != nil {
				copy := *existing
				stop = &copy
			}
		}
		if stop == nil && resolved.update.Occupancy == nil &&
			(resolved.update.ClearOccupancy || resolved.update.ClearBoardingRestriction) {
			continue
		}
		if stop == nil {
			stop = &ctdf.RealtimeJourneyStops{
				StopRef: call.StopRef, JourneyStopIndex: resolved.journeyStopIndex,
				TimeType: ctdf.RealtimeJourneyStopTimeEstimatedFuture,
			}
		}
		if stop.Occupancy == nil {
			if existing := realtimeJourney.RealtimeStop(call.StopRef, resolved.journeyStopIndex); existing != nil {
				stop.Occupancy = existing.Occupancy
			}
		}
		if resolved.update.ClearOccupancy {
			if stop.Occupancy != nil && stop.Occupancy.DataSourceID == sourceID &&
				(resolved.update.ClearOccupancyTiming == "" || stop.Occupancy.Timing == resolved.update.ClearOccupancyTiming) &&
				(stop.Occupancy.VehicleID == "" || update.VehicleIdentifier == "" || stop.Occupancy.VehicleID == update.VehicleIdentifier) &&
				(stop.Occupancy.ObservedAt.IsZero() || !currentTime.Before(stop.Occupancy.ObservedAt)) {
				stop.Occupancy = nil
				clearedStopOccupancy[key] = struct{}{}
			}
		}
		if resolved.update.ClearBoardingRestriction {
			if clearRealtimeStopBoardingRestriction(stop, sourceID, update.VehicleIdentifier, currentTime) && stop.Occupancy == nil {
				clearedStopOccupancy[key] = struct{}{}
			}
		}
		if resolved.update.Occupancy != nil {
			incoming := *resolved.update.Occupancy
			incoming.ObservedAt = currentTime
			incoming.DataSourceID = sourceID
			incoming.VehicleID = update.VehicleIdentifier
			stop.Occupancy = mergeStopOccupancy(stop.Occupancy, &incoming)
			delete(clearedStopOccupancy, key)
		}
		journeyStopUpdates[key] = stop
	}

	if realtimeJourney.Stops == nil {
		realtimeJourney.Stops = map[string]*ctdf.RealtimeJourneyStops{}
	}
	if cancellationTimes != nil {
		realtimeJourney.VehicleRefObservedAt = cancellationTimes
	}
	if checkCancellations {
		applyDatedLifecycle(cachedJourney, realtimeJourney, update, journeyStopUpdates, resolvedStopUpdates, serviceDate, journeyTimezone)
	}

	for key, stop := range journeyStopUpdates {
		_, explicitlyCleared := clearedStopOccupancy[key]
		if existing := realtimeJourney.RealtimeStop(stop.StopRef, stop.JourneyStopIndex); existing != nil {
			if stop.Occupancy == nil && !explicitlyCleared {
				stop.Occupancy = existing.Occupancy
			}
			if stop.Platform == "" && !platformAuthoritative[key] {
				stop.Platform = existing.Platform
			}
		}
		realtimeJourney.Stops[key] = stop
	}
	if nextStopIndex < 0 && (hasTimingPredictions || positionMatched || tripForecast) && len(journeyStopUpdates) > 0 {
		inferred := nextStopAt(realtimeJourney, cachedJourney.StopOccurrences, serviceDate, journeyTimezone, currentTime)
		// Time estimates alone must not move a tracked run backwards.
		if realtimeJourney.NextStopRef == "" || inferred >= realtimeJourney.NextStopIndex {
			nextStopIndex = inferred
		}
	}
	if nextStopIndex >= 0 && !realtimeJourney.Cancelled {
		realtimeJourney.NextStopIndex = nextStopIndex
		realtimeJourney.DepartedStopRef = ""
		if nextStopIndex == 0 {
			realtimeJourney.NextStopRef = journey.Calls[0].StopRef
		} else {
			origin, destination := cachedJourney.legEndpoints(journey, nextStopIndex-1)
			realtimeJourney.DepartedStopRef = origin.StopRef
			realtimeJourney.NextStopRef = destination.StopRef
		}
	}

	// An unmatched GPS fix or occupancy change cannot refresh old forecasts.
	refreshTiming := newRealtimeJourney || hasTimingPredictions || tripForecast || (positionMatched && !preservePredictions)
	if refreshTiming && (realtimeJourney.ModificationDateTime.IsZero() || currentTime.After(realtimeJourney.ModificationDateTime)) {
		realtimeJourney.ModificationDateTime = currentTime
	}
	if crowdingFresh {
		applyRealtimeJourneyOccupancy(realtimeJourney, update.Occupancy, update.ClearVehicleOccupancy, sourceID, update.VehicleIdentifier, currentTime)
		railOccupancyChanged = applyRailCarriageOccupancy(
			realtimeJourney,
			update.DetailedRailInformation,
			update.ClearRailCarriageOccupancy,
			sourceID,
			update.VehicleIdentifier,
			currentTime,
		) || railOccupancyChanged
	}
	realtimeJourney.Reliability = realtimeJourneyReliability
	if crowdingFresh {
		realtimeJourney.RecordVehicleRefAt(update.VehicleIdentifier, vehicleUpdateEvent.DataSource, currentTime)
		realtimeJourney.DataSource = vehicleUpdateEvent.DataSource
	}

	realtimeJourney.Offset = offset

	snapshot.Journey = realtimeJourney
	if update.Location.Type != "" {
		if err := snapshot.SetLocation(update.Location, update.Bearing, positionAt); err != nil {
			return err
		}
	}
	persistenceStarted := time.Now()
	saveErr := realtimestore.SaveVehicleTrackerSnapshot(ctx, snapshot, cachedJourney.schedule)
	telemetry.Observe(telemetry.Persistence, time.Since(persistenceStarted))
	if saveErr != nil {
		// Consume still acknowledges failed deliveries after identification has
		// advanced its timestamp. Retrying dependency errors requires coordinating
		// the admission watermark with the commit.
		return saveErr
	}
	recordDatasetProcessing(vehicleUpdateEvent, telemetry.DatasetEventPersisted)
	if vehicleUpdateEvent.SourceType == "GTFS-RT" && update.Location.Type == "Point" {
		storeGTFSJourneyOwnership(ctx, vehicleUpdateEvent, update.IdentifyingInformation, journeyID)
	}
	if railOccupancyChanged {
		if update.ClearRailCarriageOccupancy || vehicleChanged {
			if err := realtimestore.ClearRailDetailedLoadingSourceAt(ctx, realtimeJourneyIdentifier, sourceID, currentTime); err != nil {
				return err
			}
		}
		if update.DetailedRailInformation != nil {
			if err := realtimestore.UpdateRailDetailedLoading(ctx, realtimeJourneyIdentifier, realtimeJourney.DetailedRailInformation); err != nil {
				return err
			}
		}
	}
	telemetry.CommittedEvent(currentTime)

	if historyKey != "" && historyPosition.HasTrackMatch {
		storeVehicleJourneyHistory(ctx, historyKey, positionAt, journeyID, historyPosition.JourneyProgress, journey.OtherIdentifiers["BlockNumber"])
	}
	return nil
}

func tripDelayForecast(j *ctdf.Journey, date, now time.Time, delay time.Duration) map[string]*ctdf.RealtimeJourneyStops {
	result := make(map[string]*ctdf.RealtimeJourneyStops)
	loc, err := identifiers.ScheduleLocation(j.DepartureTimezone)
	if err != nil {
		loc = time.UTC
	}
	for index, call := range j.StopCalls() {
		arrival := stopPredictionTime(time.Time{}, call.Arrival, int(delay/time.Second), date, loc)
		departure := stopPredictionTime(time.Time{}, call.Departure, int(delay/time.Second), date, loc)
		if call.End {
			departure = arrival
		}
		if arrival.Before(now) && departure.Before(now) {
			continue
		}
		key := ctdf.RealtimeJourneyStopKey(call.StopRef, index)
		result[key] = &ctdf.RealtimeJourneyStops{StopRef: call.StopRef, JourneyStopIndex: index, TimeType: ctdf.RealtimeJourneyStopTimeEstimatedFuture, ArrivalTime: arrival, DepartureTime: departure}
	}
	return result
}

func hasRealtimeUpdateData(update *VehicleLocationUpdate) bool {
	return update != nil && (update.IdentifyingInformation[GTFSChange] != "" || update.TripDelaySeconds != nil || len(update.StopUpdates) > 0 || len(update.ActualStopUpdates) > 0 || update.IdentifyingInformation[SIRIJourneyCancellation] != "" || update.Location.Type != "" ||
		hasRealtimeOccupancyData(update.Occupancy) || hasRailCarriageData(update) || update.ClearVehicleOccupancy)
}

func hasRealtimeOccupancyData(occupancy ctdf.RealtimeJourneyOccupancy) bool {
	return occupancy.OccupancyAvailable || occupancy.SeatedInformation || occupancy.WheelchairInformation
}

func applyRealtimeJourneyOccupancy(realtimeJourney *ctdf.RealtimeJourney, incoming ctdf.RealtimeJourneyOccupancy, clear bool, sourceID, vehicleID string, observedAt time.Time) {
	if realtimeJourney == nil {
		return
	}
	if hasRealtimeOccupancyData(incoming) {
		incoming.ObservedAt = observedAt
		incoming.DataSourceID = sourceID
		incoming.VehicleID = vehicleID
		if shouldAcceptCrowding(realtimeJourney.Occupancy.ObservedAt, incoming.ObservedAt) {
			if incoming.OccupancyAvailable || !realtimeJourney.Occupancy.OccupancyAvailable {
				realtimeJourney.Occupancy = incoming
				realtimeJourney.DarwinFormationLoadingSummaryFID = ""
			} else {
				current := realtimeJourney.Occupancy
				if incoming.SeatedInformation {
					current.SeatedInformation = true
					current.SeatedOccupancy = incoming.SeatedOccupancy
					current.SeatedCapacity = incoming.SeatedCapacity
				}
				if incoming.WheelchairInformation {
					current.WheelchairInformation = true
					current.WheelchairOccupancy = incoming.WheelchairOccupancy
					current.WheelchairCapacity = incoming.WheelchairCapacity
				}
				realtimeJourney.Occupancy = current
			}
		}
	}
	if !clear || incoming.OccupancyAvailable || realtimeJourney.Occupancy.DataSourceID != sourceID ||
		(realtimeJourney.Occupancy.VehicleID != "" && vehicleID != "" && realtimeJourney.Occupancy.VehicleID != vehicleID) ||
		(!realtimeJourney.Occupancy.ObservedAt.IsZero() && observedAt.Before(realtimeJourney.Occupancy.ObservedAt)) {
		return
	}

	if incoming.SeatedInformation || incoming.WheelchairInformation {
		incoming.OccupancyAvailable = false
		incoming.ActualValues = false
		incoming.TotalPercentageOccupancy = 0
		incoming.Capacity = 0
		incoming.Occupancy = 0
		incoming.ObservedAt = observedAt
		incoming.DataSourceID = sourceID
		incoming.VehicleID = vehicleID
		realtimeJourney.Occupancy = incoming
	} else {
		realtimeJourney.Occupancy = ctdf.RealtimeJourneyOccupancy{}
	}
	realtimeJourney.DarwinFormationLoadingSummaryFID = ""
}

type resolvedStopUpdate struct {
	update           VehicleLocationEventStopUpdate
	journeyStopIndex int
	platform         string
}

func resolveStopUpdates(cached *cachedTrackedJourney, updates []VehicleLocationEventStopUpdate, lookup func([]string) (map[string]*ctdf.Stop, error)) []resolvedStopUpdate {
	resolved := make([]resolvedStopUpdate, 0, len(updates))
	type candidate struct {
		updateIndex, callIndex int
		scheduled, reported    string
	}
	var candidates []candidate
	var refs []string
	for _, update := range updates {
		index := resolveStopUpdateIndex(cached, update)
		if lookup != nil && update.HasStopSequence && update.StopID != "" {
			// Trust the exact occurrence, not a different visit to the reported
			// platform elsewhere in a circular journey.
			if seqIndex, ok := cached.GTFSStopSequences[update.StopSequence]; ok && seqIndex >= 0 {
				if call := cached.stopCall(cached.Journey, seqIndex); call != nil && call.StopRef != update.StopID {
					candidates = append(candidates, candidate{len(resolved), seqIndex, call.StopRef, update.StopID})
					refs = append(refs, call.StopRef, update.StopID)
					index = -1
				}
			} else {
				// A supplied occurrence that conflicts with the timetable must
				// not be accepted just because the ID appears somewhere else.
				index = -1
			}
		}
		resolved = append(resolved, resolvedStopUpdate{update: update, journeyStopIndex: index})
	}
	if len(candidates) == 0 {
		return resolved
	}
	stops, err := lookup(refs)
	if err != nil {
		log.Debug().Err(err).Msg("Could not resolve realtime platform changes")
		return resolved
	}
	for _, c := range candidates {
		alternate := stops[c.reported]
		scheduled := stops[c.scheduled]
		if sameGTFSStopGroup(scheduled, alternate) {
			resolved[c.updateIndex].journeyStopIndex = c.callIndex
			resolved[c.updateIndex].platform = alternate.PlatformCode
		}
	}
	return resolved
}

// A verified reassignment changes only the platform on the scheduled occurrence.
// A subsequent explicit report of the scheduled stop clears that override even
// if neither arrival nor departure time was supplied.
func applyGTFSPlatformUpdates(cached *cachedTrackedJourney, realtime *ctdf.RealtimeJourney, updates map[string]*ctdf.RealtimeJourneyStops, resolved []resolvedStopUpdate, observedAt time.Time, sourceDatasetID string) map[string]bool {
	previous := realtime.VehicleRefObservedAt[sourceDatasetID]
	if previous.IsZero() {
		previous = realtime.ModificationDateTime
	}
	if !previous.IsZero() && !observedAt.After(previous) {
		return nil
	}
	var authoritative map[string]bool
	for _, r := range resolved {
		call := cached.stopCall(cached.Journey, r.journeyStopIndex)
		if call == nil || (r.platform == "" && r.update.StopID != call.StopRef) {
			continue
		}
		key := ctdf.RealtimeJourneyStopKey(call.StopRef, r.journeyStopIndex)
		stop := updates[key]
		if stop == nil {
			if saved := realtime.RealtimeStop(call.StopRef, r.journeyStopIndex); saved != nil {
				if saved.Platform == r.platform {
					continue
				}
				copy := *saved
				stop = &copy
			} else if r.platform != "" {
				stop = &ctdf.RealtimeJourneyStops{StopRef: call.StopRef, JourneyStopIndex: r.journeyStopIndex, TimeType: ctdf.RealtimeJourneyStopTimeEstimatedFuture}
			} else {
				continue
			}
		}
		stop.Platform = r.platform
		updates[key] = stop
		if authoritative == nil {
			authoritative = make(map[string]bool)
		}
		authoritative[key] = true
	}
	return authoritative
}

func sameGTFSStopGroup(scheduled, reported *ctdf.Stop) bool {
	if scheduled == nil || reported == nil ||
		(scheduled.LocationType != "" && scheduled.LocationType != "0") ||
		(reported.LocationType != "" && reported.LocationType != "0") {
		return false
	}
	for _, a := range scheduled.Associations {
		if a == nil || a.Type != "stop_group" || a.AssociatedIdentifier == "" {
			continue
		}
		for _, b := range reported.Associations {
			if b != nil && b.Type == a.Type && b.AssociatedIdentifier == a.AssociatedIdentifier {
				return true
			}
		}
	}
	return false
}

func stopUpdateHasTimePrediction(update VehicleLocationEventStopUpdate) bool {
	// ExcludeForecast concerns arrival statistics. SIRI can still report
	// a valid departure without an expected arrival.
	return isRealtimePredictionTime(update.ArrivalTime) || isRealtimePredictionTime(update.DepartureTime) ||
		update.ArrivalOffset != 0 || update.DepartureOffset != 0 || update.HasArrivalOffset || update.HasDepartureOffset
}

func isRealtimePredictionTime(value time.Time) bool {
	return !value.IsZero() && value.Year() != 1970
}

func resolveStopUpdateIndex(cachedJourney *cachedTrackedJourney, update VehicleLocationEventStopUpdate) int {
	if cachedJourney == nil || cachedJourney.Journey == nil {
		return -1
	}
	index := -1
	if update.HasJourneyStopIndex {
		if call := cachedJourney.stopCall(cachedJourney.Journey, update.JourneyStopIndex); call != nil && (update.StopID == "" || call.StopRef == update.StopID) {
			index = update.JourneyStopIndex
		}
	}
	if index < 0 && update.HasStopSequence {
		if sequenceIndex, exists := cachedJourney.GTFSStopSequences[update.StopSequence]; exists && sequenceIndex >= 0 {
			if call := cachedJourney.stopCall(cachedJourney.Journey, sequenceIndex); call != nil && (update.StopID == "" || call.StopRef == update.StopID) {
				index = sequenceIndex
			}
		}
	}
	if index >= 0 {
		return index
	}
	if update.StopID == "" {
		return -1
	}
	occurrences := cachedJourney.StopOccurrences[update.StopID]
	if len(occurrences) == 1 {
		return occurrences[0]
	}
	if update.HasJourneyStopIndex || update.HasStopSequence {
		// An explicit but unmatched locator must not silently select the first
		// call when a journey visits the same stop more than once.
		return -1
	}
	// A stop ID without an occurrence locator is ambiguous on a loop.
	return -1
}

func crowdingSourceIDs(source *ctdf.DataSourceReference) (datasetID, sourceID string) {
	if source == nil {
		return "", ""
	}
	datasetID = source.DatasetID
	if datasetID != "" {
		sourceID = source.ProviderID + ":" + datasetID
	}
	return datasetID, sourceID
}

func clearRealtimeCrowdingForSource(journey *ctdf.RealtimeJourney, sourceID string, observedAt time.Time) bool {
	if journey == nil || sourceID == "" {
		return false
	}
	changed := false
	if journey.Occupancy.DataSourceID == sourceID {
		journey.Occupancy = ctdf.RealtimeJourneyOccupancy{}
		journey.DarwinFormationLoadingSummaryFID = ""
		changed = true
	}
	changed = clearRailCarriageOccupancyForSource(journey, sourceID, "", observedAt) || changed
	for key, stop := range journey.Stops {
		if stop != nil && stop.Occupancy != nil && stop.Occupancy.DataSourceID == sourceID {
			copy := *stop
			copy.Occupancy = nil
			journey.Stops[key] = &copy
			changed = true
		}
	}
	return changed
}

func latestCrowdingObservedAtForSource(journey *ctdf.RealtimeJourney, sourceID string) time.Time {
	if journey == nil || sourceID == "" {
		return time.Time{}
	}
	latest := time.Time{}
	if journey.Occupancy.DataSourceID == sourceID && journey.Occupancy.ObservedAt.After(latest) {
		latest = journey.Occupancy.ObservedAt
	}
	for _, train := range journey.DetailedRailInformation.Trains {
		for _, carriage := range train.Carriages {
			if carriage.OccupancyDataSourceID == sourceID && carriage.OccupancyObservedAt.After(latest) {
				latest = carriage.OccupancyObservedAt
			}
		}
	}
	for _, stop := range journey.Stops {
		if stop != nil && stop.Occupancy != nil && stop.Occupancy.DataSourceID == sourceID && stop.Occupancy.ObservedAt.After(latest) {
			latest = stop.Occupancy.ObservedAt
		}
	}
	return latest
}

func shouldAcceptCrowding(existingAt, incomingAt time.Time) bool {
	return existingAt.IsZero() || incomingAt.IsZero() || !incomingAt.Before(existingAt)
}

func mergeStopOccupancy(existing, incoming *ctdf.RealtimeJourneyStopOccupancy) *ctdf.RealtimeJourneyStopOccupancy {
	if incoming == nil {
		return existing
	}
	if existing == nil {
		return incoming
	}
	if strings.EqualFold(existing.Timing, "AfterDeparture") && strings.EqualFold(incoming.Timing, "Arrival") &&
		strings.EqualFold(incoming.PercentageType, "Estimated") {
		return existing
	}
	if shouldAcceptCrowding(existing.ObservedAt, incoming.ObservedAt) {
		merged := *incoming
		if existing.DataSourceID == incoming.DataSourceID && existing.VehicleID == incoming.VehicleID && strings.EqualFold(existing.Timing, incoming.Timing) {
			if merged.Percentage == nil {
				merged.Percentage = existing.Percentage
				if merged.PercentageType == "" {
					merged.PercentageType = existing.PercentageType
				}
			}
			if !isPassengerRestrictionStatus(merged.Status) && isPassengerRestrictionStatus(existing.Status) {
				merged.Status = existing.Status
			}
		}
		return &merged
	}
	return existing
}

func isPassengerRestrictionStatus(status string) bool {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "NOT_BOARDABLE", "NOT_ACCEPTING_PASSENGERS":
		return true
	default:
		return false
	}
}

func clearRealtimeStopBoardingRestriction(stop *ctdf.RealtimeJourneyStops, sourceID, vehicleID string, observedAt time.Time) bool {
	if stop == nil || stop.Occupancy == nil || !strings.EqualFold(stop.Occupancy.Status, "NOT_BOARDABLE") ||
		stop.Occupancy.DataSourceID != sourceID ||
		(stop.Occupancy.VehicleID != "" && vehicleID != "" && stop.Occupancy.VehicleID != vehicleID) ||
		(!stop.Occupancy.ObservedAt.IsZero() && observedAt.Before(stop.Occupancy.ObservedAt)) {
		return false
	}
	if stop.Occupancy.Percentage == nil {
		stop.Occupancy = nil
	} else {
		updated := *stop.Occupancy
		updated.Status = ""
		updated.ObservedAt = observedAt
		stop.Occupancy = &updated
	}
	return true
}

// queueActualStopObservations captures only explicit provider actuals. Stop
// references that occur more than once require an explicit matching Order.
func queueActualStopObservations(
	ctx context.Context,
	realtimeJourney *ctdf.RealtimeJourney,
	stopOccurrences map[string][]int,
	actualUpdates []VehicleLocationEventActualStopUpdate,
	event *VehicleUpdateEvent,
	recordedAt time.Time,
) error {
	if realtimeJourney == nil || realtimeJourney.Journey == nil || event == nil {
		return nil
	}
	datasetID := ""
	if event.DataSource != nil {
		datasetID = event.DataSource.DatasetID
	}
	for _, update := range actualUpdates {
		callIndex := -1
		if update.HasOrder {
			orderedCall := realtimeJourney.Journey.StopCall(update.Order)
			if orderedCall != nil && orderedCall.StopRef == update.StopID {
				callIndex = update.Order
			}
		}
		if callIndex < 0 && !update.HasOrder {
			occurrences := stopOccurrences[update.StopID]
			if len(occurrences) == 1 {
				callIndex = occurrences[0]
			}
		}
		if callIndex < 0 {
			continue
		}
		for _, actual := range []struct {
			eventType string
			at        time.Time
		}{
			{journeyperformance.EventArrival, update.ArrivalTime},
			{journeyperformance.EventDeparture, update.DepartureTime},
		} {
			if actual.at.IsZero() {
				continue
			}
			observation, ok := journeyperformance.NewActualObservation(
				realtimeJourney, callIndex, actual.eventType, actual.at,
				event.SourceType, datasetID, "reported_actual", update.SourceRevision, update.RevisionAt, recordedAt,
			)
			if !ok {
				continue
			}
			if err := journeyperformance.Enqueue(ctx, observation); err != nil {
				log.Warn().Err(err).Str("journey", realtimeJourney.PrimaryIdentifier).Msg("Failed to queue realtime journey performance observation")
				return err
			}
		}
	}
	return nil
}

// GTFS omits absolute times for delay-only updates. Resolve those against the
// service day before adding delay, keeping zero times absent and 24h+ clocks.
func stopPredictionTime(value, scheduled time.Time, delaySeconds int, serviceDate time.Time, location *time.Location) time.Time {
	delay := time.Duration(0)
	if value.IsZero() || value.Year() == 1970 {
		value = scheduled
		delay = time.Duration(delaySeconds) * time.Second
	}
	if value.IsZero() {
		return time.Time{}
	}
	if value.Year() <= 1 {
		value = serviceTimeOnDate(serviceDate, value, location)
	}
	return value.Add(delay)
}

// Predictions describe a call as next until its departure, including dwell.
// If every usable time has passed, progress is uncertain and stays as stored.
func nextStopAt(realtimeJourney *ctdf.RealtimeJourney, occurrences map[string][]int, serviceDate time.Time, location *time.Location, observedAt time.Time) int {
	journey := realtimeJourney.Journey
	for index, call := range journey.StopCalls() {
		ref, arrival, departure := call.StopRef, call.Arrival, call.Departure
		arrival = stopPredictionTime(arrival, time.Time{}, 0, serviceDate, location)
		departure = stopPredictionTime(departure, time.Time{}, 0, serviceDate, location)
		stop := realtimeJourney.Stops[ctdf.RealtimeJourneyStopKey(ref, index)]
		// Existing records can still use stop-reference keys without an index.
		if stop == nil && len(occurrences[ref]) > 0 && occurrences[ref][0] == index {
			stop = realtimeJourney.Stops[ref]
		}
		if stop != nil {
			arrival = stopPredictionTime(stop.ArrivalTime, arrival, 0, serviceDate, location)
			departure = stopPredictionTime(stop.DepartureTime, departure, 0, serviceDate, location)
		}
		if call.End || arrival.After(departure) {
			departure = arrival
		}
		if departure.After(observedAt) {
			return index
		}
	}
	return -1
}

func journeyStopOccurrenceIndex(journey *ctdf.Journey, stopRef string, occurrence int) int {
	for index, call := range journey.StopCalls() {
		if call.StopRef == stopRef {
			if occurrence == 0 {
				return index
			}
			occurrence--
		}
	}
	return -1
}

func serviceTimeOnDate(serviceDate time.Time, serviceTime time.Time, location *time.Location) time.Time {
	if location == nil {
		location = time.Local
	}
	serviceDayStart := time.Date(serviceDate.Year(), serviceDate.Month(), serviceDate.Day(), 12, 0, 0, 0, location).Add(-12 * time.Hour)
	encodedStart := time.Date(0, time.January, 1, 0, 0, 0, 0, serviceTime.Location())
	return serviceDayStart.Add(serviceTime.Sub(encodedStart))
}

func estimateFutureStops(journey *ctdf.Journey, startIndex int, offset time.Duration) []*ctdf.RealtimeJourneyStops {
	stops := make([]*ctdf.RealtimeJourneyStops, 0, len(journey.Calls))
	index := -1
	for callIndex := 1; callIndex < len(journey.Calls); callIndex++ {
		call := &journey.Calls[callIndex]
		if call.Start {
			continue
		}
		index++
		if index < startIndex {
			continue
		}
		arrival, departure := estimatedCallTimes(journey, callIndex, &offset)
		stops = append(stops, &ctdf.RealtimeJourneyStops{
			StopRef: call.StopRef, JourneyStopIndex: index + 1,
			TimeType:    ctdf.RealtimeJourneyStopTimeEstimatedFuture,
			ArrivalTime: arrival, DepartureTime: departure,
		})
	}
	return stops
}

func estimatedCallTimes(journey *ctdf.Journey, callIndex int, offset *time.Duration) (arrival, departure time.Time) {
	call := &journey.Calls[callIndex]
	arrival = call.Arrival.Add(*offset).Round(time.Minute)
	if callIndex+1 < len(journey.Calls) {
		if call.End {
			call = &journey.Calls[callIndex+1]
		}
		scheduled := call.Departure
		departure = scheduled
		if arrival.After(departure) {
			departure = arrival
		}
		*offset = departure.Sub(scheduled)
	}
	return arrival, departure
}

func absDuration(value time.Duration) time.Duration {
	if value < 0 {
		return -value
	}
	return value
}

// Compare predictions without allocating a replacement slice. Recomputing the
// expected times also detects timetable edits and delay absorbed by dwell time.
func futureStopsNeedRebuild(journey *ctdf.RealtimeJourney, keys []string, start int, offset time.Duration, location *time.Location) bool {
	i := -1
	for callIndex := 1; callIndex < len(journey.Journey.Calls); callIndex++ {
		if journey.Journey.Calls[callIndex].Start {
			continue
		}
		i++
		if i < start {
			continue
		}
		arrival, departure := estimatedCallTimes(journey.Journey, callIndex, &offset)
		if !journey.JourneyRunDate.IsZero() {
			arrival = stopPredictionTime(arrival, time.Time{}, 0, journey.JourneyRunDate, location)
			departure = stopPredictionTime(departure, time.Time{}, 0, journey.JourneyRunDate, location)
		}
		stop := journey.Stops[keys[i]]
		if stop == nil || stop.TimeType != ctdf.RealtimeJourneyStopTimeEstimatedFuture || !stop.ArrivalTime.Equal(arrival) || !stop.DepartureTime.Equal(departure) {
			return true
		}
	}
	return false
}
