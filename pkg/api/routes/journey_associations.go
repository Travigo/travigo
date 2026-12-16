package routes

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// Only the full journey detail needs the opposite-side schedules. Fetch
// their published calendars in one indexed query, not a hydration per link.
func resolveJourneyAssociations(ctx context.Context, journey *ctdf.Journey, serviceDate time.Time) error {
	if len(journey.WorkingAssociations) == 0 {
		return nil // source supplied fixed references, or no working
	}
	journey.PreviousJourneyRef, journey.NextJourneyRef = "", ""
	journey.PreviousJourneyDate, journey.NextJourneyDate = "", ""
	if journey.Availability == nil || !journey.Availability.MatchDate(serviceDate) {
		return nil
	}
	type candidate struct {
		next bool
		date time.Time
	}
	candidates := make(map[string][]candidate)
	for _, link := range journey.WorkingAssociations {
		for _, date := range link.RelatedServiceDates(serviceDate) {
			for _, ref := range link.JourneyRefs {
				if ref != "" && ref != journey.PrimaryIdentifier {
					candidates[ref] = append(candidates[ref], candidate{link.Next, date})
				}
			}
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	cursor, err := database.GetCollection(database.JourneysCollectionName).Find(ctx, bson.M{
		"primaryidentifier": bson.M{"$in": slices.Sorted(maps.Keys(candidates))},
	}, options.Find().SetProjection(bson.M{"_id": 0, "primaryidentifier": 1, "availability": 1}))
	if err != nil {
		return err
	}
	defer cursor.Close(ctx)

	// Duplicate rules can identify the same dated run. Only publish a
	// direction with exactly one distinct match; never take the first hit.
	type run struct{ ref, date string }
	previous, next := make(map[run]struct{}), make(map[run]struct{})
	for cursor.Next(ctx) {
		var schedule struct {
			PrimaryIdentifier string
			Availability      *ctdf.Availability
		}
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
			matches[run{schedule.PrimaryIdentifier, candidate.date.Format(ctdf.YearMonthDayFormat)}] = struct{}{}
		}
	}
	if err := cursor.Err(); err != nil {
		return err
	}
	if len(previous) == 1 {
		for match := range previous {
			journey.PreviousJourneyRef, journey.PreviousJourneyDate = match.ref, match.date
		}
	}
	if len(next) == 1 {
		for match := range next {
			journey.NextJourneyRef, journey.NextJourneyDate = match.ref, match.date
		}
	}
	return nil
}
