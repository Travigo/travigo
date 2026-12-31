package routes

import (
	"context"
	"fmt"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/realtime/realtimestore"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// Keep published timetable links separate from generic live assertions.
func resolveLiveWorkings(ctx context.Context, journey *ctdf.Journey, realtime *ctdf.RealtimeJourney, day time.Time, summaries bool) (*ctdf.RealtimeJourney, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	date := day.Format(ctdf.YearMonthDayFormat)
	facts, err := realtimestore.WorkingFactsForRun(ctx, realtimestore.WorkingRun{Ref: journey.PrimaryIdentifier, Date: date}, time.Now())
	if err != nil || len(facts) == 0 {
		return realtime, err
	}
	response := &ctdf.RealtimeJourney{
		PrimaryIdentifier: fmt.Sprintf(ctdf.RealtimeJourneyIDFormat, date, journey.PrimaryIdentifier),
		JourneyRunDate:    ctdf.DateOf(day),
	}
	if realtime != nil {
		copy := *realtime
		response = &copy
	}
	type match struct {
		target realtimestore.WorkingRun
		until  time.Time
	}
	prev, next := map[realtimestore.WorkingRun]match{}, map[realtimestore.WorkingRun]match{}
	var missingPrev, missingNext bool
	for _, a := range facts {
		if a.Other.Ref == "" {
			if a.Next {
				missingNext = true
			} else {
				missingPrev = true
			}
			continue
		}
		if a.Withdrawn {
			response.RemovedWorkings = append(response.RemovedWorkings, ctdf.RemovedJourneyWorking{
				Next: a.Next, JourneyRef: a.Other.Ref, JourneyDate: a.Other.Date, Location: a.Location, ValidUntil: a.ValidUntil,
			})
			continue
		}
		m := prev
		if a.Next {
			m = next
		}
		if m[a.Other].until.Before(a.ValidUntil) {
			m[a.Other] = match{a.Other, a.ValidUntil}
		}
	}
	var selectTargets []match
	var directions []bool
	if !missingPrev && len(prev) == 1 {
		for _, m := range prev {
			selectTargets = append(selectTargets, m)
			directions = append(directions, false)
		}
	}
	if !missingNext && len(next) == 1 {
		for _, m := range next {
			selectTargets = append(selectTargets, m)
			directions = append(directions, true)
		}
	}
	if len(selectTargets) == 0 {
		if len(response.RemovedWorkings) == 0 {
			return realtime, nil
		}
		return response, nil
	}

	// The published schedule may have changed since the assertion. Ensure
	// the precise journey still exists on that date; do not guess.
	refs := make([]string, 0, len(selectTargets))
	for _, m := range selectTargets {
		refs = append(refs, m.target.Ref)
	}
	projection := workingJourneyProjection(summaries)
	cursor, err := database.GetCollection(database.JourneysCollectionName).Find(ctx, bson.M{"primaryidentifier": bson.M{"$in": refs}}, options.Find().SetProjection(projection))
	if err != nil {
		if len(response.RemovedWorkings) > 0 {
			return response, err
		}
		return realtime, err
	}
	defer cursor.Close(ctx)
	var schedules []*ctdf.Journey
	if err := cursor.All(ctx, &schedules); err != nil {
		if len(response.RemovedWorkings) > 0 {
			return response, err
		}
		return realtime, err
	}
	byRef := make(map[string]*ctdf.Journey, len(schedules))
	for _, schedule := range schedules {
		byRef[schedule.PrimaryIdentifier] = schedule
	}
	var workings []datedWorking
	for i, m := range selectTargets {
		d, err := time.Parse(ctdf.YearMonthDayFormat, m.target.Date)
		schedule := byRef[m.target.Ref]
		if err != nil || schedule == nil || schedule.Availability == nil || !schedule.Availability.MatchDate(d) {
			continue
		}
		if directions[i] {
			response.NextJourneyRef, response.NextJourneyDate, response.NextWorkingValidUntil = m.target.Ref, m.target.Date, &m.until
			if summaries {
				workings = append(workings, datedWorking{m.target.Date, schedule, &response.NextWorking})
			}
		} else {
			response.PreviousJourneyRef, response.PreviousJourneyDate, response.PreviousWorkingValidUntil = m.target.Ref, m.target.Date, &m.until
			if summaries {
				workings = append(workings, datedWorking{m.target.Date, schedule, &response.PreviousWorking})
			}
		}
	}
	if err := summarizeWorkings(ctx, workings); err != nil {
		log.Warn().Err(err).Msg("Live workings returned without some optional details")
	}
	if realtime == nil && response.PreviousJourneyRef == "" && response.NextJourneyRef == "" && len(response.RemovedWorkings) == 0 {
		return nil, nil
	}
	return response, nil
}
