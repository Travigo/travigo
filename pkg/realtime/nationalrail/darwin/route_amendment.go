package darwin

import (
	"context"
	"maps"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/realtime/nationalrail/railutils"
	"github.com/travigo/travigo/pkg/realtime/realtimestore"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type darwinCall struct {
	stop               *ctdf.Stop
	arrival, departure time.Time
	activity           []ctdf.JourneyPathItemActivity
	platform           string
	formationID        string
}

func scheduleClock(public, working string) time.Time {
	for _, raw := range []string{public, working} {
		raw = strings.TrimSuffix(strings.TrimSpace(raw), "H")
		for _, layout := range []string{"15:04:05", "15:04", "1504"} {
			if clock, err := time.Parse(layout, raw); err == nil {
				return clock.AddDate(-1, 0, 0)
			}
		}
	}
	return time.Time{}
}

func buildDarwinCalls(calls []darwinCall) []ctdf.JourneyCall {
	if len(calls) < 2 {
		return nil
	}
	var last time.Time
	for i := range calls {
		call := &calls[i]
		if call.arrival.IsZero() {
			call.arrival = call.departure
		}
		if call.departure.IsZero() {
			call.departure = call.arrival
		}
		if call.arrival.IsZero() {
			return nil
		}
		for _, clock := range []*time.Time{&call.arrival, &call.departure} {
			for clock.Before(last) {
				*clock = clock.AddDate(0, 0, 1)
			}
			last = *clock
		}
	}
	journeyCalls := make([]ctdf.JourneyCall, 0, len(calls))
	destination := calls[len(calls)-1].stop.PrimaryName
	for index, source := range calls {
		call := ctdf.JourneyCall{
			StopRef: source.stop.PrimaryIdentifier, Stop: source.stop,
			Arrival: source.arrival, Departure: source.departure, Platform: source.platform,
			FormationID: source.formationID,
			Start:       index == 0, End: index == len(calls)-1,
		}
		call.Activity = source.activity
		if !call.End && destination != "" {
			call.Outgoing = &ctdf.JourneyLeg{DestinationDisplay: destination}
		}
		journeyCalls = append(journeyCalls, call)
	}
	return journeyCalls
}

func darwinCallActivity(activity string) []ctdf.JourneyPathItemActivity {
	switch strings.TrimSpace(activity) {
	case "TB", "U":
		return []ctdf.JourneyPathItemActivity{ctdf.JourneyPathItemActivityPickup}
	case "TF", "D":
		return []ctdf.JourneyPathItemActivity{ctdf.JourneyPathItemActivitySetdown}
	default:
		return nil
	}
}

func publishDarwinPath(ctx context.Context, run *ctdf.RealtimeJourney, calls []ctdf.JourneyCall, date string) error {
	collection := database.GetCollection("journeys")
	id := railutils.DarwinAmendmentID(run.Journey.PrimaryIdentifier, date)
	var base ctdf.Journey
	if err := collection.FindOne(ctx, bson.M{"primaryidentifier": run.Journey.PrimaryIdentifier}).Decode(&base); err != nil {
		return err
	}
	amended := base
	amended.PrimaryIdentifier = id
	amended.OtherIdentifiers = nil // Keep synthetic schedules out of TrainUID lookups.
	amended.Calls = append([]ctdf.JourneyCall(nil), calls...)
	amended.RefreshStopRefs()
	amended.DepartureTime = calls[0].Departure
	if calls[0].Outgoing != nil {
		amended.DestinationDisplay = calls[0].Outgoing.DestinationDisplay
	} else {
		amended.DestinationDisplay = ""
	}
	amended.Track, amended.TrackRef = nil, ""
	amended.ReplacesJourneyRefs = []string{base.PrimaryIdentifier}
	amended.AmendmentStopRefs = base.GetStopRefs()
	amended.Availability = &ctdf.Availability{Match: []ctdf.AvailabilityRule{{Type: ctdf.AvailabilityDate, Value: date}}}
	amended.Expiry = run.JourneyRunDate.AddDate(0, 0, 2)
	amended.DataSource = &ctdf.DataSourceReference{DatasetID: railutils.DarwinAmendmentDataset, ProviderName: "National Rail"}
	if err := amended.ValidatePath(); err != nil {
		return err
	}
	for _, name := range []string{database.JourneysRawCollectionName, database.JourneysCollectionName} {
		if _, err := database.GetCollection(name).ReplaceOne(ctx, bson.M{"primaryidentifier": id}, &amended, options.Replace().SetUpsert(true)); err != nil {
			return err
		}
	}
	updated := *run.Journey
	updated.ApplyRouteAmendment(&amended)
	remapDarwinStopState(run, &updated)
	run.Journey = &updated
	return nil
}

func remapDarwinStopState(run *ctdf.RealtimeJourney, updated *ctdf.Journey) {
	old := *run
	callIndices := remapDarwinJourneyCallIndices(old.Journey, updated)
	syncDarwinFormationLoadingState(run, updated, callIndices, true)
	run.Stops = nil
	for i, call := range old.Journey.StopCalls() {
		ref := call.StopRef
		index, mapped := callIndices[i]
		if previous := old.RealtimeStop(ref, i); previous != nil && mapped {
			stop := *previous
			stop.JourneyStopIndex = index
			if nextCall := updated.StopCall(index); nextCall != nil && call.FormationID != nextCall.FormationID &&
				stop.Occupancy != nil && stop.Occupancy.DataSourceID == darwinCrowdingSourceID {
				stop.Occupancy = nil
			}
			run.SetRealtimeStop(&stop)
		}
	}
	// The next location prediction will resolve the stop against the new path.
	run.NextStopRef, run.NextStopIndex = "", 0
}

// updateDarwinFormationIDs refreshes call-level formation metadata without
// replacing the imported timetable or its leg geometry.
func updateDarwinFormationIDs(run *ctdf.RealtimeJourney, updated *ctdf.Journey, replaceKnown bool) bool {
	if run == nil || run.Journey == nil || updated == nil {
		return false
	}
	callIndices := darwinSamePathCallIndices(run.Journey, updated)
	if callIndices == nil {
		callIndices = remapDarwinJourneyCallIndices(run.Journey, updated)
	}
	changed := syncDarwinFormationLoadingState(run, updated, callIndices, replaceKnown)
	for oldIndex, oldCall := range run.Journey.StopCalls() {
		newIndex, found := callIndices[oldIndex]
		if !found {
			continue
		}
		newCall := updated.StopCall(newIndex)
		if newCall == nil || (!replaceKnown && (oldCall.FormationID != "" || newCall.FormationID == "")) {
			continue
		}
		if oldCall.FormationID != newCall.FormationID {
			if stop := run.RealtimeStop(oldCall.StopRef, oldIndex); stop != nil && stop.Occupancy != nil &&
				stop.Occupancy.DataSourceID == darwinCrowdingSourceID {
				copy := *stop
				copy.Occupancy = nil
				run.SetRealtimeStop(&copy)
			}
			oldCall.FormationID = newCall.FormationID
			changed = true
		}
		if replaceKnown {
			if !newCall.Arrival.IsZero() && !oldCall.Arrival.Equal(newCall.Arrival) {
				oldCall.Arrival = newCall.Arrival
				changed = true
			}
			if !newCall.Departure.IsZero() && !oldCall.Departure.Equal(newCall.Departure) {
				oldCall.Departure = newCall.Departure
				changed = true
			}
		}
	}
	return changed
}

func syncDarwinFormationLoadingState(run *ctdf.RealtimeJourney, updated *ctdf.Journey, callIndices map[int]int, replaceKnown bool) bool {
	if run == nil || run.Journey == nil || updated == nil {
		return false
	}
	changed := false
	if run.DarwinFormationLoadingClearPending {
		if err := realtimestore.ClearRailDetailedLoadingSource(context.Background(), run.PrimaryIdentifier, darwinCrowdingSourceID); err != nil {
			log.Error().Err(err).Str("journey", run.PrimaryIdentifier).Msg("Failed to retry Darwin carriage loading clear")
			return false
		}
		run.DarwinFormationLoadingClearPending = false
		run.DarwinFormationLoadingLocationByFID = nil
		clearAllDarwinFormationLoadingLocally(run)
		if run.Occupancy.DataSourceID == darwinCrowdingSourceID {
			run.Occupancy = ctdf.RealtimeJourneyOccupancy{}
			run.DarwinFormationLoadingSummaryFID = ""
		}
		changed = true
	}
	if len(run.DarwinFormationLoadingLocationByFID) == 0 {
		return changed
	}
	originalLocations := run.DarwinFormationLoadingLocationByFID
	locations := maps.Clone(originalLocations)
	type locationCall struct {
		oldCall *ctdf.JourneyCall
		newCall *ctdf.JourneyCall
	}
	callsByFormation := make(map[string][]locationCall)
	for oldIndex, oldCall := range run.Journey.StopCalls() {
		var newCall *ctdf.JourneyCall
		if newIndex, found := callIndices[oldIndex]; found {
			newCall = updated.StopCall(newIndex)
		}
		oldFormationID := strings.TrimSpace(oldCall.FormationID)
		if oldFormationID == "" {
			continue
		}
		location, found := originalLocations[oldFormationID]
		if !found {
			continue
		}
		rid := darwinFormationLoadingLocationRID(location)
		if location != darwinFormationLoadingLocationKey(oldCall, rid) &&
			(oldCall.Stop == nil || location != darwinFormationLoadingLocationKeyForStopRef(oldCall, oldCall.Stop.PrimaryIdentifier, rid)) {
			continue
		}
		callsByFormation[oldFormationID] = append(callsByFormation[oldFormationID], locationCall{oldCall: oldCall, newCall: newCall})
	}

	for oldFormationID, location := range originalLocations {
		calls := callsByFormation[oldFormationID]
		// One provenance entry can identify only one call. Duplicate matching
		// calls are ambiguous, so leave their data available until a fresh load.
		if len(calls) > 1 {
			continue
		}
		rid := darwinFormationLoadingLocationRID(location)
		if len(calls) == 0 {
			changed = invalidateDarwinFormationLoading(run, locations, oldFormationID, rid) || changed
			continue
		}
		if !replaceKnown {
			continue
		}
		call := calls[0]
		newFormationID := ""
		if call.newCall != nil {
			newFormationID = strings.TrimSpace(call.newCall.FormationID)
		}
		if newFormationID != oldFormationID {
			changed = invalidateDarwinFormationLoading(run, locations, oldFormationID, rid) || changed
			continue
		}

		newLocation := darwinFormationLoadingLocationKey(call.newCall, rid)
		if newLocation != "" && newLocation != location {
			locations[oldFormationID] = newLocation
			changed = true
		}
	}
	if changed {
		if len(locations) == 0 {
			locations = nil
		}
		run.DarwinFormationLoadingLocationByFID = locations
	}
	return changed
}

func invalidateDarwinFormationLoading(run *ctdf.RealtimeJourney, locations map[string]string, formationID, rid string) bool {
	if _, err := realtimestore.ClearRailDetailedLoadingFormationSource(context.Background(), run.PrimaryIdentifier, formationID, darwinCrowdingSourceID); err != nil {
		log.Error().Err(err).Str("journey", run.PrimaryIdentifier).Str("fid", formationID).Msg("Failed to clear stale Darwin carriage loading")
		locations[formationID] = "" // Keep a retry marker for the next route/status update.
	} else {
		delete(locations, formationID)
	}
	clearDarwinFormationLoading(run, formationID)
	if run.DarwinFormationLoadingSummaryFID == formationID &&
		run.Occupancy.DataSourceID == darwinCrowdingSourceID &&
		(run.Occupancy.VehicleID == "" || rid == "" || run.Occupancy.VehicleID == rid) {
		run.Occupancy = ctdf.RealtimeJourneyOccupancy{}
		run.DarwinFormationLoadingSummaryFID = ""
	}
	return true
}

func invalidateDarwinFormationLoadingForReplacement(run *ctdf.RealtimeJourney) {
	if run == nil {
		return
	}
	locations := maps.Clone(run.DarwinFormationLoadingLocationByFID)
	if err := realtimestore.ClearRailDetailedLoadingSource(context.Background(), run.PrimaryIdentifier, darwinCrowdingSourceID); err != nil {
		log.Error().Err(err).Str("journey", run.PrimaryIdentifier).Msg("Failed to clear carriage loading for Darwin schedule replacement")
		run.DarwinFormationLoadingClearPending = true
		for formationID := range locations {
			locations[formationID] = ""
		}
	} else {
		locations = nil
		run.DarwinFormationLoadingClearPending = false
	}
	clearAllDarwinFormationLoadingLocally(run)
	run.DarwinFormationLoadingLocationByFID = locations
	if run.Occupancy.DataSourceID == darwinCrowdingSourceID {
		run.Occupancy = ctdf.RealtimeJourneyOccupancy{}
		run.DarwinFormationLoadingSummaryFID = ""
	}
}

func clearAllDarwinFormationLoadingLocally(run *ctdf.RealtimeJourney) {
	if run == nil {
		return
	}
	for trainIndex := range run.DetailedRailInformation.Trains {
		for carriageIndex := range run.DetailedRailInformation.Trains[trainIndex].Carriages {
			carriage := &run.DetailedRailInformation.Trains[trainIndex].Carriages[carriageIndex]
			if carriage.OccupancyDataSourceID == "" || carriage.OccupancyDataSourceID == darwinCrowdingSourceID {
				clearDarwinCarriageOccupancy(carriage)
			}
		}
	}
}

func darwinFormationLoadingLocationKeyForStopRef(call *ctdf.JourneyCall, stopRef, rid string) string {
	if call == nil {
		return ""
	}
	copy := *call
	copy.StopRef = stopRef
	return darwinFormationLoadingLocationKey(&copy, rid)
}

// Same-path FID updates retain call order even when a repeated stop was
// retimed. Use schedule position only after validating the complete call shape.
func darwinSamePathCallIndices(before, after *ctdf.Journey) map[int]int {
	if before == nil || after == nil {
		return nil
	}
	indices := make(map[int]int)
	count := 0
	for index, beforeCall := range before.StopCalls() {
		afterCall := after.StopCall(index)
		if afterCall == nil || beforeCall.StopRef != afterCall.StopRef ||
			beforeCall.Start != afterCall.Start || beforeCall.End != afterCall.End {
			return nil
		}
		indices[index] = index
		count++
	}
	afterCount := 0
	for range after.StopCalls() {
		afterCount++
	}
	if count != afterCount {
		return nil
	}
	return indices
}

func remapDarwinJourneyCallIndices(oldJourney, updated *ctdf.Journey) map[int]int {
	oldCalls := make(map[int]*ctdf.JourneyCall)
	oldCounts := make(map[string]int)
	for index, call := range oldJourney.StopCalls() {
		oldCalls[index] = call
		oldCounts[call.StopRef]++
	}

	newCalls := make(map[string][]int)
	newCallsByIndex := make(map[int]*ctdf.JourneyCall)
	for index, call := range updated.StopCalls() {
		newCalls[call.StopRef] = append(newCalls[call.StopRef], index)
		newCallsByIndex[index] = call
	}

	remapped := make(map[int]int, len(oldCalls))
	for oldIndex, oldCall := range oldCalls {
		candidates := newCalls[oldCall.StopRef]
		if oldCounts[oldCall.StopRef] == 1 && len(candidates) == 1 {
			remapped[oldIndex] = candidates[0]
			continue
		}

		match := -1
		for _, candidateIndex := range candidates {
			candidate := newCallsByIndex[candidateIndex]
			if !sameDarwinCallClock(oldCall, candidate) {
				continue
			}
			if match >= 0 {
				match = -1
				break
			}
			match = candidateIndex
		}
		if match >= 0 {
			remapped[oldIndex] = match
		}
	}
	newIndexCounts := make(map[int]int, len(remapped))
	for _, newIndex := range remapped {
		newIndexCounts[newIndex]++
	}
	for oldIndex, newIndex := range remapped {
		if newIndexCounts[newIndex] > 1 {
			delete(remapped, oldIndex)
		}
	}
	return remapped
}

func sameDarwinCallClock(oldCall, candidate *ctdf.JourneyCall) bool {
	if oldCall == nil || candidate == nil || (oldCall.Arrival.IsZero() && oldCall.Departure.IsZero()) {
		return false
	}
	if !oldCall.Arrival.IsZero() && (candidate.Arrival.IsZero() || !sameTimeOfDay(oldCall.Arrival, candidate.Arrival)) {
		return false
	}
	if !oldCall.Departure.IsZero() && (candidate.Departure.IsZero() || !sameTimeOfDay(oldCall.Departure, candidate.Departure)) {
		return false
	}
	return true
}

func sameTimeOfDay(left, right time.Time) bool {
	return left.Hour() == right.Hour() && left.Minute() == right.Minute() &&
		left.Second() == right.Second() && left.Nanosecond() == right.Nanosecond()
}

// Keep the imported path and its geometry when the passenger calling pattern
// is unchanged. Timing predictions and cancellations still use realtime state.
func darwinPathChanged(before *ctdf.Journey, after []ctdf.JourneyCall) bool {
	if before == nil {
		return true
	}
	beforeIndex := 0
	var origin, destination *ctdf.JourneyCall
	var found bool
	for index := 0; index+1 < len(after); index++ {
		beforeIndex, origin, destination, found = nextDarwinJourneyLeg(before, beforeIndex)
		if !found || origin.StopRef != after[index].StopRef || destination.StopRef != after[index+1].StopRef {
			return true
		}
		beforeIndex++
	}
	_, _, _, found = nextDarwinJourneyLeg(before, beforeIndex)
	return found
}

func darwinJourneysPathChanged(before, after *ctdf.Journey) bool {
	if before == nil || after == nil {
		return true
	}
	beforeIndex, afterIndex := 0, 0
	var beforeOrigin, beforeDestination, afterOrigin, afterDestination *ctdf.JourneyCall
	var beforeFound, afterFound bool
	for {
		beforeIndex, beforeOrigin, beforeDestination, beforeFound = nextDarwinJourneyLeg(before, beforeIndex)
		afterIndex, afterOrigin, afterDestination, afterFound = nextDarwinJourneyLeg(after, afterIndex)
		if !beforeFound || !afterFound {
			return beforeFound != afterFound
		}
		if beforeOrigin.StopRef != afterOrigin.StopRef || beforeDestination.StopRef != afterDestination.StopRef {
			return true
		}
		beforeIndex++
		afterIndex++
	}
}

func nextDarwinJourneyLeg(journey *ctdf.Journey, start int) (int, *ctdf.JourneyCall, *ctdf.JourneyCall, bool) {
	if journey == nil {
		return 0, nil, nil, false
	}
	for index := start; index+1 < len(journey.Calls); index++ {
		origin, destination := &journey.Calls[index], &journey.Calls[index+1]
		if !origin.End && !destination.Start {
			return index, origin, destination, true
		}
	}
	return len(journey.Calls), nil, nil, false
}

// Darwin keys updates by run, so a cached run can outlive a timetable change.
func reconcileDarwinRun(ctx context.Context, run *ctdf.RealtimeJourney, id, uid, serviceDate string, now time.Time, source *ctdf.DataSourceReference) (*ctdf.RealtimeJourney, error) {
	date, err := time.Parse(ctdf.YearMonthDayFormat, serviceDate)
	if err != nil {
		return nil, err
	}
	collection := database.GetCollection("journeys")
	cursor, err := collection.Find(ctx, bson.M{"otheridentifiers.TrainUID": uid})
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)

	var journey *ctdf.Journey
	bestPriority := -1
	for cursor.Next(ctx) {
		var candidate ctdf.Journey
		if err := cursor.Decode(&candidate); err != nil {
			return nil, err
		}
		if candidate.Availability == nil || !candidate.Availability.MatchDate(date) ||
			(!candidate.Expiry.IsZero() && !candidate.Expiry.After(time.Now())) {
			continue
		}
		priority := 0
		if candidate.DataSource != nil && candidate.DataSource.DatasetID == railutils.VSTPDataset {
			priority = 2
		} else if strings.HasSuffix(candidate.PrimaryIdentifier, ":O") {
			priority = 1
		}
		if priority > bestPriority || (priority == bestPriority && candidate.PrimaryIdentifier > journey.PrimaryIdentifier) {
			journey, bestPriority = &candidate, priority
		}
	}
	if err := cursor.Err(); err != nil || journey == nil {
		return nil, err
	}
	var amendment ctdf.Journey
	err = collection.FindOne(ctx, bson.M{
		"primaryidentifier": railutils.DarwinAmendmentID(journey.PrimaryIdentifier, serviceDate),
		"expiry":            bson.M{"$gt": time.Now()},
	}).Decode(&amendment)
	if err == nil {
		journey.ApplyRouteAmendment(&amendment)
	} else if err != mongo.ErrNoDocuments {
		return nil, err
	}
	if run != nil && run.Journey != nil && run.Journey.PrimaryIdentifier == journey.PrimaryIdentifier &&
		run.JourneyRunDate.Format(ctdf.YearMonthDayFormat) == serviceDate {
		if darwinJourneysPathChanged(run.Journey, journey) {
			remapDarwinStopState(run, journey)
			run.Journey = journey
		} else {
			updateDarwinFormationIDs(run, journey, false)
		}
		return run, nil
	}

	journey.GetService()
	if run != nil && (run.Journey == nil || run.Journey.PrimaryIdentifier != journey.PrimaryIdentifier ||
		run.JourneyRunDate.Format(ctdf.YearMonthDayFormat) != serviceDate) {
		invalidateDarwinFormationLoadingForReplacement(run)
	}
	if run == nil || run.JourneyRunDate.Format(ctdf.YearMonthDayFormat) != serviceDate {
		run = &ctdf.RealtimeJourney{
			PrimaryIdentifier: id, JourneyRunDate: date, CreationDateTime: now,
			TimeoutDurationMinutes: 181, Reliability: ctdf.RealtimeJourneyReliabilityExternalProvided,
			DataSource: source,
		}
	}
	// Predictions and cancellations for the previous schedule may refer to
	// calls that the replacement moved or removed.
	run.Journey, run.Service = journey, journey.Service
	run.Stops, run.Cancelled = nil, false
	run.NextStopRef, run.NextStopIndex = "", 0
	return run, nil
}
