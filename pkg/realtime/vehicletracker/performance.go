package vehicletracker

import (
	"context"
	"math"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/realtime/journeyperformance"
)

func hasArrivalEvidence(u *VehicleLocationUpdate) bool {
	if u == nil {
		return false
	}
	if u.TripDelaySeconds != nil || (u.PositionRecordedAt != nil && !u.PositionRecordedAt.IsZero() && (u.AtStop != nil || u.Location.Type == "Point")) {
		return true
	}
	for _, stop := range u.StopUpdates {
		if !stop.ExcludeForecast && (isRealtimePredictionTime(stop.ArrivalTime) || stop.HasArrivalOffset) {
			return true
		}
	}
	return false
}

// Process once per matched trip or location-only event, outside live-write retries.
func (consumer *BatchConsumer) recordVehicleArrival(id string, event *VehicleUpdateEvent, cached *cachedTrackedJourney) {
	u := event.VehicleLocationUpdate
	if cached == nil || cached.Journey == nil || !hasArrivalEvidence(u) {
		return
	}
	position := u.PositionRecordedAt != nil && !u.PositionRecordedAt.IsZero() && (u.AtStop != nil || u.Location.Type == "Point")
	date, err := time.Parse("2006-01-02", u.Timeframe)
	if err != nil {
		return
	}
	journey := cached.Journey
	if journey.Availability != nil && !journey.Availability.MatchDate(date) {
		return
	}
	run := &ctdf.RealtimeJourney{Journey: journey, Service: journey.Service, JourneyRunDate: date}
	terminal := len(cached.StopKeys)
	enqueue := func(index int, at, recorded time.Time, evidence string) bool {
		obs, ok := journeyperformance.NewArrivalEstimate(run, index, at, recorded, event.SourceType, realtimeEventDatasetID(event), evidence)
		if !ok {
			return false
		}
		if err := journeyperformance.Enqueue(context.Background(), obs); err != nil {
			log.Warn().Err(err).Str("journey", id).Msg("Failed to queue vehicle arrival")
			return false
		}
		return true
	}
	if position {
		index := -1
		evidence := journeyperformance.EvidenceAtStop
		if u.AtStop != nil {
			index = performanceStopIndex(cached, *u.AtStop)
		} else {
			index = nearbyArrival(cached.hydratedJourney(event.MessageType != VehicleUpdateEventTypeLocationOnly), u.Location)
			evidence = journeyperformance.EvidenceGPS
		}
		if index > 0 && evidence == journeyperformance.EvidenceGPS && len(cached.StopOccurrences[cached.stopCall(journey, index).StopRef]) != 1 {
			index = -1
		}
		if index > 0 {
			sent := enqueue(index, *u.PositionRecordedAt, *u.PositionRecordedAt, evidence)
			if sent && index == terminal {
				return
			}
		}
	}
	if terminal <= 0 || event.RecordedAt.IsZero() {
		return
	}
	var delay int
	if u.TripDelaySeconds != nil {
		delay = int(*u.TripDelaySeconds)
	} else {
		found := false
		for _, stop := range u.StopUpdates {
			if stop.ExcludeForecast || (!stop.HasArrivalOffset && !isRealtimePredictionTime(stop.ArrivalTime)) || performanceStopIndex(cached, stop) != terminal {
				continue
			}
			if !stop.ArrivalTime.IsZero() && stop.ArrivalTime.Year() != 1970 {
				enqueue(terminal, stop.ArrivalTime, event.RecordedAt, journeyperformance.EvidenceForecast)
				return
			}
			if stop.HasArrivalOffset {
				delay = stop.ArrivalOffset
				found = true
				break
			}
		}
		if !found {
			return
		}
	}
	localDate := time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, consumer.loadLocation(journey.DepartureTimezone))
	scheduled := ctdf.ScheduledTimeOnServiceDate(journey, terminal-1, localDate, ctdf.BoardTypeArrival)
	if !scheduled.IsZero() {
		enqueue(terminal, scheduled.Add(time.Duration(delay)*time.Second), event.RecordedAt, journeyperformance.EvidenceForecast)
	}
}

func performanceStopIndex(cached *cachedTrackedJourney, stop VehicleLocationEventStopUpdate) int {
	index := resolveStopUpdateIndex(cached, stop)
	if stop.HasStopSequence {
		seq, ok := cached.GTFSStopSequences[stop.StopSequence]
		if !ok || seq != index {
			return -1
		}
	}
	if stop.HasJourneyStopIndex && index != stop.JourneyStopIndex {
		return -1
	}
	return index
}

// A single fix is an estimate, not proof of stopping. Reject overlapping
// catchments (including repeated visits) instead of guessing a call.
func nearbyArrival(journey *ctdf.Journey, point ctdf.Location) int {
	if point.Type != "Point" || len(point.Coordinates) < 2 || (point.Coordinates[0] == 0 && point.Coordinates[1] == 0) {
		return -1
	}
	found := -1
	for i, call := range journey.StopCalls() {
		if call.Stop == nil || call.Stop.Location == nil || len(call.Stop.Location.Coordinates) < 2 {
			continue
		}
		// A latitude degree spans over 110 km even at the equator.
		if math.Abs(point.Coordinates[1]-call.Stop.Location.Coordinates[1]) > 30.0/110000 {
			continue
		}
		if point.Distance(call.Stop.Location) <= 30 {
			if i == 0 || found >= 0 {
				return -1
			}
			found = i
		}
	}
	return found
}
