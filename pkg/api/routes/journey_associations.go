package routes

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/realtime/realtimestore"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// Only the full journey detail needs the opposite-side schedules. Fetch
// their published calendars in one indexed query, not a hydration per link.
func resolveJourneyAssociations(ctx context.Context, journey *ctdf.Journey, serviceDate time.Time, includeSummary bool) error {
	if len(journey.WorkingAssociations) == 0 {
		return nil // source supplied fixed references, or no working
	}
	journey.PreviousJourneyRef, journey.NextJourneyRef = "", ""
	journey.PreviousJourneyDate, journey.NextJourneyDate = "", ""
	if journey.Availability == nil || !journey.Availability.MatchDate(serviceDate) {
		return nil
	}
	type candidate struct {
		next     bool
		date     time.Time
		location string
	}
	candidates := make(map[string][]candidate)
	for _, link := range journey.WorkingAssociations {
		for _, date := range link.RelatedServiceDates(serviceDate) {
			for _, ref := range link.JourneyRefs {
				if ref != "" && ref != journey.PrimaryIdentifier {
					candidates[ref] = append(candidates[ref], candidate{link.Next, date, link.Location})
				}
			}
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	cursor, err := database.GetCollection(database.JourneysCollectionName).Find(ctx, bson.M{
		"primaryidentifier": bson.M{"$in": slices.Sorted(maps.Keys(candidates))},
	}, options.Find().SetProjection(workingJourneyProjection(includeSummary)))
	if err != nil {
		return err
	}
	defer cursor.Close(ctx)

	// Duplicate rules can identify the same dated run. Only publish a
	// direction with exactly one distinct match; never take the first hit.
	type run struct{ ref, date string }
	type matchInfo struct {
		schedule  *ctdf.Journey
		locations []string
	}
	previous, next := make(map[run]matchInfo), make(map[run]matchInfo)
	for cursor.Next(ctx) {
		var schedule ctdf.Journey
		if err := cursor.Decode(&schedule); err != nil {
			return err
		}
		for _, candidate := range candidates[schedule.PrimaryIdentifier] {
			if schedule.Availability == nil || !schedule.Availability.MatchDate(candidate.date) {
				continue
			}
			matches := previous
			if candidate.next {
				matches = next
			}
			key := run{schedule.PrimaryIdentifier, candidate.date.Format(ctdf.YearMonthDayFormat)}
			match := matches[key]
			match.schedule = &schedule
			if !slices.Contains(match.locations, candidate.location) {
				match.locations = append(match.locations, candidate.location)
			}
			matches[key] = match
		}
	}
	if err := cursor.Err(); err != nil {
		return err
	}
	var workings []datedWorking
	if len(previous) == 1 {
		for match, working := range previous {
			journey.PreviousJourneyRef, journey.PreviousJourneyDate = match.ref, match.date
			if includeSummary {
				journey.PreviousWorkingLocations = working.locations
				workings = append(workings, datedWorking{match.date, working.schedule, &journey.PreviousWorking})
			}
		}
	}
	if len(next) == 1 {
		for match, working := range next {
			journey.NextJourneyRef, journey.NextJourneyDate = match.ref, match.date
			if includeSummary {
				journey.NextWorkingLocations = working.locations
				workings = append(workings, datedWorking{match.date, working.schedule, &journey.NextWorking})
			}
		}
	}
	return summarizeWorkings(ctx, workings)
}

func workingJourneyProjection(includeSummary bool) bson.M {
	projection := bson.M{"_id": 0, "primaryidentifier": 1, "availability": 1}
	if includeSummary {
		projection["departuretime"] = 1
		projection["departuretimezone"] = 1
		projection["datasource.originalformat"] = 1
		projection["destinationdisplay"] = 1
		projection["calls"] = bson.M{"$slice": 1}
	}
	return projection
}

type datedWorking struct {
	date     string
	schedule *ctdf.Journey
	result   **ctdf.JourneyWorkingSummary
}

func (w datedWorking) originRef() string {
	if len(w.schedule.Calls) > 0 {
		return w.schedule.Calls[0].StopRef
	}
	return ""
}

func summarizeWorkings(ctx context.Context, workings []datedWorking) error {
	if len(workings) == 0 {
		return nil
	}
	// Optional enrichment should not block timetable details when a feed or
	// reference lookup is unhealthy.
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	originRefs := make(map[string]struct{}, len(workings))
	ids := make([]string, 0, len(workings))
	for _, working := range workings {
		if ref := working.originRef(); ref != "" {
			originRefs[ref] = struct{}{}
		}
		ids = append(ids, working.schedule.PrimaryIdentifier)
	}
	stops := loadStopsByReferencesContext(ctx, originRefs, bson.M{"_id": 0, "primaryidentifier": 1, "otheridentifiers": 1, "platforms.primaryidentifier": 1, "primaryname": 1})
	live, err := realtimestore.FindBoardRealtimeForJourneyIDs(ctx, ids)
	now := time.Now()
	for _, working := range workings {
		summary := &ctdf.JourneyWorkingSummary{Destination: working.schedule.DestinationDisplay}
		*working.result = summary
		if origin := stops[working.originRef()]; origin != nil {
			summary.Origin = origin.PrimaryName
		}
		loc, tzErr := time.LoadLocation(working.schedule.DepartureTimezone)
		if tzErr == nil && working.schedule.DepartureTimezone != "" {
			if date, dateErr := time.ParseInLocation(ctdf.YearMonthDayFormat, working.date, loc); dateErr == nil {
				if departure := ctdf.ScheduledDepartureOnServiceDate(working.schedule, date); !departure.IsZero() {
					summary.ScheduledDeparture = &departure
				}
			}
		}
		workingRealtime(summary, working, live[working.schedule.PrimaryIdentifier], now)
	}
	// A VSTP notification can cover several service days while the live ID
	// only names its first one. Read exact day-instance cancellation alerts.
	if alertErr := applyWorkingCancellationAlerts(ctx, workings, now); alertErr != nil {
		log.Warn().Err(alertErr).Msg("Failed to check dated working cancellation alerts")
	}
	return err
}

func applyWorkingCancellationAlerts(ctx context.Context, workings []datedWorking, now time.Time) error {
	byInstance := make(map[string][]*ctdf.JourneyWorkingSummary, len(workings))
	for _, working := range workings {
		key := "DAYINSTANCEOF:" + working.date + ":" + working.schedule.PrimaryIdentifier
		byInstance[key] = append(byInstance[key], *working.result)
	}
	cursor, err := database.GetCollection("service_alerts").Find(ctx, bson.M{
		"alerttype":          ctdf.ServiceAlertTypeJourneyCancelled,
		"matchedidentifiers": bson.M{"$in": slices.Sorted(maps.Keys(byInstance))},
		"validfrom":          bson.M{"$lt": now},
		"validuntil":         bson.M{"$gt": now},
	}, options.Find().SetProjection(bson.M{"_id": 0, "matchedidentifiers": 1, "validuntil": 1}))
	if err != nil {
		return err
	}
	defer cursor.Close(ctx)
	for cursor.Next(ctx) {
		var alert ctdf.ServiceAlert
		if err := cursor.Decode(&alert); err != nil {
			return err
		}
		if !now.Before(alert.ValidUntil) {
			continue
		}
		for _, id := range alert.MatchedIdentifiers {
			for _, summary := range byInstance[id] {
				if summary.Live == nil || summary.Live.Status != "cancelled" || summary.Live.ValidUntil.Before(alert.ValidUntil) {
					summary.Live = &ctdf.JourneyWorkingLive{Status: "cancelled", ValidUntil: alert.ValidUntil}
				}
			}
		}
	}
	return cursor.Err()
}

func workingRealtime(summary *ctdf.JourneyWorkingSummary, working datedWorking, live *ctdf.RealtimeJourney, now time.Time) {
	if live == nil || live.JourneyRunDate.IsZero() || live.JourneyRunDate.String() != working.date {
		return
	}
	// Do not call IsActive here: it can hydrate the terminal stop. Match the
	// exact run and respect its realtime expiry without loading the path.
	expires := live.ModificationDateTime.Add(4 * time.Hour) // batched board reader's freshness window
	if live.TimeoutDurationMinutes > 0 {
		timeout := live.ModificationDateTime.Add(time.Duration(live.TimeoutDurationMinutes) * time.Minute)
		if timeout.Before(expires) || live.Cancelled {
			expires = timeout
		}
	}
	if !now.Before(expires) {
		return
	}
	if live.Cancelled {
		summary.Live = &ctdf.JourneyWorkingLive{Status: "cancelled", ValidUntil: expires}
		return
	}
	if !live.ActivelyTracked || summary.ScheduledDeparture == nil || working.originRef() == "" {
		return
	}
	stop := live.RealtimeStop(working.originRef(), 0)
	if stop == nil || stop.IsDepartureCancelled() || stop.DepartureTime.IsZero() {
		return
	}
	departure := live.JourneyRunDate.RealtimeTime(*summary.ScheduledDeparture, stop.DepartureTime)
	switch stop.TimeType {
	case ctdf.RealtimeJourneyStopTimeHistorical:
		if !departure.After(now) {
			summary.Live = &ctdf.JourneyWorkingLive{Status: "departed", Departure: &departure, ValidUntil: expires}
		}
	case ctdf.RealtimeJourneyStopTimeEstimatedFuture:
		if departure.After(*summary.ScheduledDeparture) && departure.After(now) {
			// Don't show an estimate once its departure time has passed
			// or the source has not updated in an hour.
			for _, limit := range []time.Time{departure, live.ModificationDateTime.Add(time.Hour)} {
				if limit.Before(expires) {
					expires = limit
				}
			}
			if now.Before(expires) {
				summary.Live = &ctdf.JourneyWorkingLive{Status: "expected", Departure: &departure, ValidUntil: expires}
			}
		}
	}
}
