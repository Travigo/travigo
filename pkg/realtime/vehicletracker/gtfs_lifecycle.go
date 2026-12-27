package vehicletracker

import (
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/realtime/vehicletracker/identifiers"
)

// Carry changes in the existing metadata map. Index by position in the
// message, since a skipped stop may have only a sequence or repeat a stop ID.
const GTFSChange = "GTFSChange"

func GTFSSkippedKey(i int) string { return "GTFSSkipped:" + strconv.Itoa(i) }

func bindGTFSStops(u *VehicleLocationUpdate, journeyID string) {
	// BODS already supplies national ATCO references, independent of the schedule.
	if !strings.HasSuffix(u.IdentifyingInformation["LinkedDataset"], "-*-gtfs-schedule") {
		return
	}
	for i := range u.StopUpdates {
		stop := &u.StopUpdates[i]
		stop.StopID = identifiers.GTFSStopForJourney(stop.StopID, journeyID)
	}
	if u.AtStop != nil {
		u.AtStop.StopID = identifiers.GTFSStopForJourney(u.AtStop.StopID, journeyID)
	}
}

// A skipped time describes a service change, even when its sequence
// conflicts with the timetable and we cannot apply the cancellation.
func discardSkippedTimes(info map[string]string, resolved []resolvedStopUpdate) {
	if info[GTFSChange] != "skipped" {
		return
	}
	for i := range resolved {
		if info[GTFSSkippedKey(i)] != "true" {
			continue
		}
		stop := &resolved[i].update
		stop.ArrivalTime, stop.DepartureTime = time.Time{}, time.Time{}
		stop.ArrivalOffset, stop.DepartureOffset = 0, 0
		stop.HasArrivalOffset, stop.HasDepartureOffset = false, false
	}
}

func gtfsLifecycle(cached *cachedTrackedJourney, u *VehicleLocationUpdate, resolved []resolvedStopUpdate, previous *ctdf.RealtimeJourney, prefix string) (*VehicleLocationUpdate, bool) {
	change := u.IdentifyingInformation[GTFSChange]
	if change == "" && (previous == nil || previous.DatedCancellationDeadline().IsZero() || len(resolved) == 0) {
		return u, false
	}
	copy := *u
	if change == "cancelled" {
		copy.IdentifyingInformation = maps.Clone(u.IdentifyingInformation)
		copy.IdentifyingInformation[SIRIJourneyCancellation] = SIRICancelled
		copy.Location = ctdf.Location{}
		return &copy, true
	}
	var info map[string]string
	for i := range resolved {
		r := &resolved[i]
		stop := &r.update
		skipped := change == "skipped" && u.IdentifyingInformation[GTFSSkippedKey(i)] == "true"
		if !skipped && (previous == nil || stop.ExcludeForecast || !stopUpdateHasTimePrediction(*stop)) {
			continue
		}
		idx := r.journeyStopIndex
		call := cached.stopCall(cached.Journey, idx)
		if call == nil || (stop.StopID != "" && call.StopRef != stop.StopID) || (stop.HasStopSequence && performanceStopIndex(cached, *stop) != idx) {
			continue
		}
		key := SIRICallCancellationKey(call.StopRef, idx)
		state := SIRICancelled
		if !skipped {
			// Only a new timed observation from the cancelling feed can
			// implicitly reinstate its GTFS trip or skipped call.
			if previous.Cancelled && !previous.VehicleRefObservedAt[prefix+SIRIJourneyCancellation].IsZero() {
				if info == nil {
					info = maps.Clone(u.IdentifyingInformation)
				}
				info[SIRIJourneyCancellation] = SIRIReinstated
			}
			if info[key] == SIRICancelled || previous.VehicleRefObservedAt[prefix+SIRIArrivalCancellationKey(call.StopRef, idx)].IsZero() {
				continue
			}
			state = SIRIReinstated
		}
		if info == nil {
			info = maps.Clone(u.IdentifyingInformation)
		}
		stop.HasJourneyStopIndex = true
		stop.JourneyStopIndex = idx
		stop.StopID = call.StopRef
		info[key] = state
	}
	if info == nil {
		return u, false
	}
	copy.IdentifyingInformation = info
	return &copy, true
}
