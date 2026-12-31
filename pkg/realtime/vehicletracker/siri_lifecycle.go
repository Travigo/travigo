package vehicletracker

import (
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
)

// SIRI Lite lifecycle metadata uses the existing queue map so old tuple
// readers can decode rolling deploy messages. They see no cancelled ETAs.
const (
	SIRIJourneyCancellation = "SIRILiteJourneyCancellation"
	SIRICallCancellation    = "SIRILiteCallCancellation:"
	siriArrivalCancellation = "SIRILiteArrivalCancellation:"
	siriDepartCancellation  = "SIRILiteDepartureCancellation:"
	SIRILifecycle           = "SIRILiteLifecycle"
	SIRICancellationOnly    = "SIRILiteCancellationOnly"
	SIRICancellationMaxAge  = 48 * time.Hour
	SIRICancelled           = "cancelled"
	SIRIReinstated          = "reinstated"
)

func SIRICallCancellationKey(ref string, index int) string {
	return SIRICallCancellation + strconv.Itoa(index) + ":" + ref
}

func SIRIArrivalCancellationKey(ref string, index int) string {
	return siriArrivalCancellation + strconv.Itoa(index) + ":" + ref
}

func SIRIDepartureCancellationKey(ref string, index int) string {
	return siriDepartCancellation + strconv.Itoa(index) + ":" + ref
}

func siriLifecycle(event *VehicleUpdateEvent) bool {
	return event.SourceType == "siri-lite" && event.MessageType == VehicleUpdateEventTypeTrip &&
		event.VehicleLocationUpdate.IdentifyingInformation[SIRILifecycle] == "true" &&
		event.VehicleLocationUpdate.IdentifyingInformation["StrictGTFSTrip"] == "true"
}

type siriCallLifecycle struct {
	whole, arrival, departure string
}

func siriCallStatus(update *VehicleLocationUpdate, call VehicleLocationEventStopUpdate) siriCallLifecycle {
	if !call.HasJourneyStopIndex || call.StopID == "" {
		return siriCallLifecycle{}
	}
	info, ref, index := update.IdentifyingInformation, call.StopID, call.JourneyStopIndex
	return siriCallLifecycle{info[SIRICallCancellationKey(ref, index)], info[SIRIArrivalCancellationKey(ref, index)], info[SIRIDepartureCancellationKey(ref, index)]}
}

func (state siriCallLifecycle) apply(previous *ctdf.RealtimeJourneyStops) (arrival, departure bool) {
	if state.whole == SIRICancelled {
		return true, true
	}
	arrival, departure = previous.IsArrivalCancelled(), previous.IsDepartureCancelled()
	if state.whole == SIRIReinstated {
		arrival, departure = false, false
	}
	switch state.arrival {
	case SIRICancelled:
		arrival = true
	case SIRIReinstated:
		arrival = false
	}
	switch state.departure {
	case SIRICancelled:
		departure = true
	case SIRIReinstated:
		departure = false
	}
	return
}

// Old cancellation evidence is actionable only for exact, dated stops whose
// scheduled service is still relevant. Keep the original event timestamp;
// this path must never reinstate or revive a forecast.
func constrainSIRICancellationSnapshot(cached *cachedTrackedJourney, update *VehicleLocationUpdate, resolved []resolvedStopUpdate, serviceDate time.Time, zone *time.Location, now, observedAt time.Time) (*VehicleLocationUpdate, []resolvedStopUpdate) {
	if observedAt.IsZero() || observedAt.Before(now.Add(-SIRICancellationMaxAge)) || observedAt.After(now.Add(time.Minute)) {
		return nil, nil
	}
	relevantTime := func(scheduled ctdf.ServiceTime) bool {
		at := ctdf.DateOf(serviceDate).Resolve(scheduled, zone, cached.Journey.ClockConvention())
		return !at.Before(now.Add(-time.Hour)) && !at.After(now.Add(SIRICancellationMaxAge))
	}
	relevant := func(call *ctdf.JourneyCall) bool {
		return call != nil && (relevantTime(call.Arrival) || relevantTime(call.Departure))
	}

	info := maps.Clone(update.IdentifyingInformation)
	whole := false
	if info[SIRIJourneyCancellation] == SIRICancelled {
		for _, call := range cached.Journey.StopCalls() {
			if relevant(call) {
				whole = true
				break
			}
		}
	}
	if !whole {
		delete(info, SIRIJourneyCancellation)
	}
	var kept []resolvedStopUpdate
	for _, r := range resolved {
		state := siriCallStatus(update, r.update)
		call := cached.stopCall(cached.Journey, r.journeyStopIndex)
		if call == nil || call.StopRef != r.update.StopID || r.update.JourneyStopIndex != r.journeyStopIndex {
			continue
		}
		full := state.whole == SIRICancelled && relevant(call)
		arrival := state.arrival == SIRICancelled && relevantTime(call.Arrival)
		departure := state.departure == SIRICancelled && relevantTime(call.Departure)
		for _, item := range []struct {
			retain bool
			key    string
		}{
			{full, SIRICallCancellationKey(call.StopRef, r.journeyStopIndex)},
			{arrival, SIRIArrivalCancellationKey(call.StopRef, r.journeyStopIndex)},
			{departure, SIRIDepartureCancellationKey(call.StopRef, r.journeyStopIndex)},
		} {
			if !item.retain {
				delete(info, item.key)
			}
		}
		if full || arrival || departure {
			kept = append(kept, resolvedStopUpdate{
				journeyStopIndex: r.journeyStopIndex,
				update:           VehicleLocationEventStopUpdate{StopID: r.update.StopID, HasJourneyStopIndex: true, JourneyStopIndex: r.journeyStopIndex},
			})
		}
	}
	if len(kept) == 0 && !whole {
		return nil, nil
	}
	return &VehicleLocationUpdate{Timeframe: update.Timeframe, IdentifyingInformation: info}, kept
}

func lifecycleForecastUpdate(cached *cachedTrackedJourney, previous *ctdf.RealtimeJourney, update *VehicleLocationUpdate, resolved resolvedStopUpdate, wholeCancelled bool) bool {
	if wholeCancelled || !stopUpdateHasTimePrediction(resolved.update) {
		return false
	}
	call := cached.stopCall(cached.Journey, resolved.journeyStopIndex)
	if call == nil {
		return false
	}
	var state siriCallLifecycle
	if resolved.update.HasJourneyStopIndex && resolved.update.JourneyStopIndex == resolved.journeyStopIndex && call.StopRef == resolved.update.StopID {
		state = siriCallStatus(update, resolved.update)
	}
	arrival, departure := state.apply(previous.RealtimeStop(call.StopRef, resolved.journeyStopIndex))
	return (!arrival && (isRealtimePredictionTime(resolved.update.ArrivalTime) || resolved.update.HasArrivalOffset || resolved.update.ArrivalOffset != 0)) ||
		(!departure && (isRealtimePredictionTime(resolved.update.DepartureTime) || resolved.update.HasDepartureOffset || resolved.update.DepartureOffset != 0))
}

// Like the dated deadline, keep claims in the snapshot's internal timestamp
// map. DataSource can change on unrelated GPS or crowding observations.
const cancellationPrefix = "\x00cancelled:"

func mergeCancellationClaims(cached *cachedTrackedJourney, previous *ctdf.RealtimeJourney, u *VehicleLocationUpdate, resolved []resolvedStopUpdate, prefix string, at time.Time) (*VehicleLocationUpdate, map[string]time.Time) {
	var observed, times map[string]time.Time
	var others map[string]bool
	if previous != nil {
		observed = previous.VehicleRefObservedAt
		for key := range observed {
			if !strings.HasPrefix(key, cancellationPrefix) || strings.HasPrefix(key, prefix) {
				continue
			}
			if _, scope, ok := strings.Cut(key[len(cancellationPrefix):], "\x00"); ok {
				if others == nil {
					others = make(map[string]bool)
				}
				others[scope] = true
			}
		}
	}
	var info map[string]string
	set := func(scope, state string) {
		if state == "" {
			return
		}
		key := prefix + scope
		if state == SIRICancelled || !observed[key].IsZero() {
			if times == nil {
				times = maps.Clone(observed)
				if times == nil {
					times = make(map[string]time.Time)
				}
			}
			if state == SIRICancelled {
				times[key] = at
			} else {
				delete(times, key)
			}
		}
		if state == SIRIReinstated && others[scope] {
			if info == nil {
				info = maps.Clone(u.IdentifyingInformation)
			}
			info[scope] = SIRICancelled
		}
	}
	set(SIRIJourneyCancellation, u.IdentifyingInformation[SIRIJourneyCancellation])
	for _, r := range resolved {
		stop := r.update
		call := cached.stopCall(cached.Journey, r.journeyStopIndex)
		if call == nil || call.StopRef != stop.StopID || stop.JourneyStopIndex != r.journeyStopIndex {
			continue
		}
		state := siriCallStatus(u, stop)
		if state == (siriCallLifecycle{}) {
			continue
		}
		// A whole-call change applies to both sides unless SIRI explicitly
		// overrides one direction on reinstatement.
		if state.whole == SIRICancelled || state.arrival == "" {
			state.arrival = state.whole
		}
		if state.whole == SIRICancelled || state.departure == "" {
			state.departure = state.whole
		}
		set(SIRIArrivalCancellationKey(call.StopRef, r.journeyStopIndex), state.arrival)
		set(SIRIDepartureCancellationKey(call.StopRef, r.journeyStopIndex), state.departure)
	}
	if info == nil {
		return u, times
	}
	copy := *u
	copy.IdentifyingInformation = info
	return &copy, times
}

func applyDatedLifecycle(cached *cachedTrackedJourney, realtime *ctdf.RealtimeJourney, update *VehicleLocationUpdate, updates map[string]*ctdf.RealtimeJourneyStops, resolved []resolvedStopUpdate, serviceDate time.Time, zone *time.Location) {
	switch update.IdentifyingInformation[SIRIJourneyCancellation] {
	case SIRICancelled:
		realtime.Cancelled = true
	case SIRIReinstated:
		realtime.Cancelled = false
	}
	// A GPS or trip-delay estimate can replace stops absent from the
	// provider message. Keep dated cancellations until a resolved update
	// explicitly changes their state below.
	if !realtime.DatedCancellationDeadline().IsZero() {
		for _, stop := range updates {
			prior := realtime.RealtimeStop(stop.StopRef, stop.JourneyStopIndex)
			if prior.IsArrivalCancelled() || prior.IsDepartureCancelled() {
				stop.ArrivalCancelled, stop.DepartureCancelled = prior.IsArrivalCancelled(), prior.IsDepartureCancelled()
				stop.Cancelled = stop.ArrivalCancelled && stop.DepartureCancelled
			}
		}
	}
	for _, r := range resolved {
		call := cached.stopCall(cached.Journey, r.journeyStopIndex)
		if call == nil {
			continue
		}
		var state siriCallLifecycle
		// Do not treat a stop-only fallback as proof of the affected call.
		if r.journeyStopIndex == r.update.JourneyStopIndex && call.StopRef == r.update.StopID {
			state = siriCallStatus(update, r.update)
		}
		earlier := realtime.RealtimeStop(call.StopRef, r.journeyStopIndex)
		if state == (siriCallLifecycle{}) && !earlier.IsArrivalCancelled() && !earlier.IsDepartureCancelled() {
			continue
		}
		arrival, departure := state.apply(earlier)
		key := ctdf.RealtimeJourneyStopKey(call.StopRef, r.journeyStopIndex)
		stop := updates[key]
		if stop == nil {
			if earlier != nil {
				copy := *earlier
				stop = &copy
			} else if arrival || departure {
				stop = &ctdf.RealtimeJourneyStops{StopRef: call.StopRef, JourneyStopIndex: r.journeyStopIndex, TimeType: ctdf.RealtimeJourneyStopTimeEstimatedFuture}
			} else {
				continue
			}
		}
		stop.ArrivalCancelled, stop.DepartureCancelled = arrival, departure
		stop.Cancelled = arrival && departure
		updates[key] = stop
	}
	if realtime.Cancelled {
		realtime.ActivelyTracked = false
		realtime.NextStopRef, realtime.DepartedStopRef = "", ""
		for key, earlier := range realtime.Stops {
			if earlier == nil || earlier.TimeType != ctdf.RealtimeJourneyStopTimeEstimatedFuture || updates[key] != nil {
				continue
			}
			copy := *earlier
			updates[key] = &copy
		}
	}

	hasCancellation := realtime.Cancelled
	for _, stop := range updates {
		if stop.TimeType == ctdf.RealtimeJourneyStopTimeEstimatedFuture {
			if realtime.Cancelled || stop.IsArrivalCancelled() {
				stop.ArrivalTime = time.Time{}
			}
			if realtime.Cancelled || stop.IsDepartureCancelled() {
				stop.DepartureTime = time.Time{}
			}
		}
		hasCancellation = hasCancellation || stop.IsArrivalCancelled() || stop.IsDepartureCancelled()
	}
	if !hasCancellation || !realtime.DatedCancellationDeadline().IsZero() {
		return
	}

	// A cancellation announced hours ahead must outlive forecast freshness.
	// Retain through this dated run, capped at 48h from its service midnight.
	var end time.Time
	for _, call := range cached.Journey.Calls {
		for _, scheduled := range []ctdf.ServiceTime{call.Arrival, call.Departure} {
			if dated := ctdf.DateOf(serviceDate).Resolve(scheduled, zone, cached.Journey.ClockConvention()); dated.After(end) {
				end = dated
			}
		}
	}
	if !end.IsZero() {
		end = end.Add(time.Hour)
		limit := time.Date(serviceDate.Year(), serviceDate.Month(), serviceDate.Day(), 0, 0, 0, 0, zone).Add(48 * time.Hour)
		if end.After(limit) {
			end = limit
		}
		realtime.SetDatedCancellationDeadline(end)
	}
}
