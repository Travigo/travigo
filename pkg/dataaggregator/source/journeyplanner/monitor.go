package journeyplanner

import (
	"context"
	"errors"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/departuregraph"
	"github.com/travigo/travigo/pkg/realtime/nationalrail/railutils"
	"github.com/travigo/travigo/pkg/realtime/realtimestore"
)

var ErrInvalidTrip = errors.New("choose a current journey with valid boarding and arrival stops")

type LegStatus struct {
	Journey *ctdf.Journey `json:"-"`
	ctdf.MonitorLeg
	OriginName             string                              `json:"originName,omitempty"`
	DestinationName        string                              `json:"destinationName,omitempty"`
	ScheduledDeparture     time.Time                           `json:"scheduledDeparture"`
	ScheduledArrival       time.Time                           `json:"scheduledArrival"`
	Departure              time.Time                           `json:"departure"`
	Arrival                time.Time                           `json:"arrival"`
	Cancelled              bool                                `json:"cancelled"`
	MissedConnection       bool                                `json:"missedConnection"`
	Platform               string                              `json:"platform,omitempty"`
	TimeoutDurationMinutes int                                 `json:"timeoutDurationMinutes"`
	UpdatedAt              time.Time                           `json:"updatedAt"`
	Reliability            ctdf.RealtimeJourneyReliabilityType `json:"reliability,omitempty"`
}

func MonitorStatus(ctx context.Context, legs []ctdf.MonitorLeg, now time.Time) ([]LegStatus, error) {
	if len(legs) == 0 || len(legs) > 9 {
		return nil, ErrInvalidTrip
	}
	var plan departuregraph.Plan
	for _, leg := range legs {
		date, err := time.Parse(time.DateOnly, leg.ServiceDate)
		if err != nil || date.Before(now.Add(-72*time.Hour)) || date.After(now.Add(48*time.Hour)) || leg.JourneyRef == "" || len(leg.JourneyRef) > 512 || leg.Board < 0 || leg.Alight <= leg.Board || leg.ChangeSeconds < 0 || leg.ChangeSeconds > 86400 {
			return nil, ErrInvalidTrip
		}
		plan.Legs = append(plan.Legs, departuregraph.PlanLeg{JourneyRef: leg.JourneyRef, ServiceDate: leg.ServiceDate})
	}
	result := departuregraph.PlanResponse{Plans: []departuregraph.Plan{plan}}
	ids := graphJourneyIdentifiers(result)
	byDate := map[string][]string{}
	for _, leg := range legs {
		byDate[leg.ServiceDate] = append(byDate[leg.ServiceDate], leg.JourneyRef)
		if leg.AmendedPath {
			ids = append(ids, railutils.DarwinAmendmentID(leg.JourneyRef, leg.ServiceDate))
		}
	}
	journeys, err := loadSchedules(ctx, ids)
	if err != nil {
		return nil, err
	}
	// Monitoring must retain the last good snapshot during an outage.
	dated := map[string]map[string]*ctdf.RealtimeJourney{}
	for date, refs := range byDate {
		live, err := realtimestore.FindBoardRealtimeForJourneyIDsOn(ctx, refs, graphServiceDate(date, time.UTC))
		if err != nil {
			return nil, err
		}
		dated[date] = live
	}
	cancelled, err := graphCancelledJourneys(ctx, result, now, now)
	if err != nil {
		return nil, err
	}
	statuses := make([]LegStatus, 0, len(legs))
	for i, leg := range legs {
		base := journeys[leg.JourneyRef]
		if base == nil {
			return nil, ErrInvalidTrip
		}
		j := *base
		if leg.AmendedPath {
			amended := journeys[railutils.DarwinAmendmentID(leg.JourneyRef, leg.ServiceDate)]
			if amended == nil || !amended.Expiry.After(now) {
				return nil, ErrInvalidTrip
			}
			j.ApplyRouteAmendment(amended)
		}
		j.RealtimeJourney = dated[leg.ServiceDate][leg.JourneyRef]
		_, blocked := cancelled[leg.ServiceDate][leg.JourneyRef]
		status, err := monitorLeg(graphJourneyOnServiceDate(&j, leg.ServiceDate), leg, blocked)
		if err != nil {
			return nil, err
		}
		if i > 0 {
			previous := statuses[i-1]
			if status.ScheduledDeparture.Before(previous.ScheduledDeparture) {
				return nil, ErrInvalidTrip
			}
			status.MissedConnection = previous.Cancelled || previous.Arrival.Add(time.Duration(leg.ChangeSeconds)*time.Second).After(status.Departure)
		}
		statuses = append(statuses, status)
	}
	return statuses, nil
}

// LiveStopIndexes accounts for inserted calls in the realtime path.
func (s LegStatus) LiveStopIndexes() (int, int) {
	if s.Journey != nil && s.Journey.RealtimeJourney != nil {
		if live := s.Journey.RealtimeJourney.Journey; live != nil && live.LegCount() > 0 {
			return remapGraphStopOccurrence(s.Journey, live, s.Board, s.Origin, false), remapGraphStopOccurrence(s.Journey, live, s.Alight, s.Destination, true)
		}
	}
	return s.Board, s.Alight
}

func monitorLeg(j *ctdf.Journey, leg ctdf.MonitorLeg, blocked bool) (LegStatus, error) {
	origin, _ := j.LegEndpoints(leg.Board)
	_, dest := j.LegEndpoints(leg.Alight - 1)
	if !origin.Allows(ctdf.JourneyPathItemActivityPickup) || !dest.Allows(ctdf.JourneyPathItemActivitySetdown) || origin.StopRef != leg.Origin || dest.StopRef != leg.Destination {
		return LegStatus{}, ErrInvalidTrip
	}
	loc, err := time.LoadLocation(j.DepartureTimezone)
	if err != nil {
		return LegStatus{}, ErrInvalidTrip
	}
	day := graphServiceDate(leg.ServiceDate, loc)
	if j.Availability != nil && !j.Availability.MatchDate(day) && j.RealtimeJourney == nil && !blocked {
		return LegStatus{}, ErrInvalidTrip
	}
	leg.ServiceRef = j.ServiceRef
	s := LegStatus{Journey: j, MonitorLeg: leg, Cancelled: blocked, Platform: origin.Platform}
	s.ScheduledDeparture = ctdf.ScheduledTimeOnServiceDate(j, leg.Board, day, ctdf.BoardTypeDeparture)
	s.ScheduledArrival = ctdf.ScheduledTimeOnServiceDate(j, leg.Alight-1, day, ctdf.BoardTypeArrival)
	item := ctdf.JourneyPlanRouteItem{Journey: j, ServiceDate: ctdf.DateOf(day), OriginStopRef: leg.Origin, DestinationStopRef: leg.Destination, StartTime: s.ScheduledDeparture, ArrivalTime: s.ScheduledArrival}
	if live := j.RealtimeJourney; live != nil {
		s.Cancelled = blocked || live.Cancelled || live.SuppressesBoardAt(day)
		s.Reliability = live.Reliability
		s.TimeoutDurationMinutes = live.TimeoutDurationMinutes
		s.UpdatedAt = live.ModificationDateTime
		if live.Reliability == ctdf.RealtimeJourneyReliabilityLocationWithTrack || live.Reliability == ctdf.RealtimeJourneyReliabilityLocationWithoutTrack {
			s.UpdatedAt = time.Time{}
			if live.VehicleLocationObservedAt != nil {
				s.UpdatedAt = *live.VehicleLocationObservedAt
			}
		}
		idx := leg.Board
		if live.Journey != nil && live.Journey.LegCount() > 0 {
			idx = remapGraphStopOccurrence(j, live.Journey, idx, leg.Origin, false)
		}
		if stop := live.RealtimeStop(leg.Origin, idx); stop != nil && stop.Platform != "" {
			s.Platform = stop.Platform
		}
		if !updateRealtimeCalls(&item, leg.Board, leg.Alight) {
			s.Cancelled = true
		} else if item.ArrivalTime.Before(item.StartTime) {
			item.ArrivalTime = item.StartTime.Add(s.ScheduledArrival.Sub(s.ScheduledDeparture))
		}
	}
	s.Departure, s.Arrival = item.StartTime, item.ArrivalTime
	return s, nil
}
