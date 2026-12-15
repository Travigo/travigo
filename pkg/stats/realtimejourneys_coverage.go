package stats

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/departuregraph"
	"github.com/travigo/travigo/pkg/realtime/nationalrail/railutils"
	"github.com/travigo/travigo/pkg/realtime/realtimestore"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

var ErrRealtimeJourneyCoverageNotFound = errors.New("service or operator not found")

// RealtimeJourneyCoverage describes realtime coverage of the current timetable
// for one service date or a range ending on Date. A nil tracked count means observations are unavailable.
type RealtimeJourneyCoverage struct {
	Date              string   `json:"date"`
	StartDate         string   `json:"startDate,omitempty"`
	TrackedJourneys   *int64   `json:"trackedJourneys"`
	ScheduledJourneys int64    `json:"scheduledJourneys"`
	Percentage        *float64 `json:"percentage"`
}

type coverageService struct {
	PrimaryIdentifier string   `bson:"primaryidentifier"`
	OtherIdentifiers  []string `bson:"otheridentifiers"`
}

type coverageJourney struct {
	PrimaryIdentifier string             `bson:"primaryidentifier"`
	ServiceRef        string             `bson:"serviceref"`
	Availability      *ctdf.Availability `bson:"availability"`
	OtherIdentifiers  struct {
		TrainUID string `bson:"TrainUID"`
	} `bson:"otheridentifiers"`
}

// GetRealtimeJourneyCoverage intersects active scheduled runs with the
// still-retained observed runs. The separate daily aggregates keep all realtime
// runs, including ones that cannot be matched to the timetable.
func GetRealtimeJourneyCoverage(ctx context.Context, date, serviceID, operatorID string) (RealtimeJourneyCoverage, error) {
	serviceDate, err := time.Parse(ctdf.YearMonthDayFormat, date)
	if err != nil {
		return RealtimeJourneyCoverage{}, err
	}
	return journeyCoverage(ctx, serviceDate, 1, serviceID, operatorID)
}

// PreviousJourneyCoverage excludes the incomplete current UTC service date.
func PreviousJourneyCoverage(ctx context.Context, now time.Time, serviceID, operatorID string) (RealtimeJourneyCoverage, error) {
	yesterday := now.UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
	return journeyCoverage(ctx, yesterday, 3, serviceID, operatorID)
}

func journeyCoverage(ctx context.Context, end time.Time, days int, serviceID, operatorID string) (RealtimeJourneyCoverage, error) {
	var coverage RealtimeJourneyCoverage
	if (serviceID == "") == (operatorID == "") {
		return coverage, errors.New("specify exactly one service or operator")
	}
	services, err := realtimeJourneyCoverageServices(ctx, serviceID, operatorID)
	if err != nil {
		return coverage, err
	}

	serviceByRef, references := coverageServiceRefs(services)
	return aggregateCoverage(end, days, func(date time.Time) (int64, int64, bool, error) {
		scheduled, err := scheduledCoverageRuns(ctx, date, serviceByRef, references)
		if err != nil {
			return 0, 0, false, err
		}
		tracked, available, err := countTrackedRuns(ctx, date.Format(ctdf.YearMonthDayFormat), scheduled)
		return int64(len(scheduled)), tracked, available, err
	})
}

func aggregateCoverage(end time.Time, days int, daily func(time.Time) (scheduled, tracked int64, available bool, err error)) (RealtimeJourneyCoverage, error) {
	coverage := RealtimeJourneyCoverage{Date: end.Format(ctdf.YearMonthDayFormat)}
	start := end.AddDate(0, 0, 1-days)
	if days > 1 {
		coverage.StartDate = start.Format(ctdf.YearMonthDayFormat)
	}
	var total int64
	complete := true
	for date := start; !date.After(end); date = date.AddDate(0, 0, 1) {
		scheduled, tracked, available, err := daily(date)
		if err != nil {
			return RealtimeJourneyCoverage{}, err
		}
		coverage.ScheduledJourneys += scheduled
		total += tracked
		// Missing observations on a scheduled day must not appear as zero tracking.
		if scheduled > 0 && !available {
			complete = false
		}
	}
	if complete && coverage.ScheduledJourneys > 0 {
		coverage.TrackedJourneys = &total
		percentage := float64(total) / float64(coverage.ScheduledJourneys) * 100
		coverage.Percentage = &percentage
	}
	return coverage, nil
}

func countTrackedRuns(ctx context.Context, date string, scheduled map[realtimestore.DailyJourneyRunReference][]realtimestore.DailyJourneyRunReference) (int64, bool, error) {
	var refs []realtimestore.DailyJourneyRunReference
	var groupEnds []int
	for _, aliases := range scheduled {
		refs = append(refs, aliases...)
		groupEnds = append(groupEnds, len(refs))
	}
	matches, available, err := realtimestore.MatchDailyJourneyRuns(ctx, date, refs)
	if err != nil {
		return 0, false, fmt.Errorf("read observed journeys for coverage: %w", err)
	}
	if !available {
		return 0, false, nil
	}
	var tracked int64
	start := 0
	for _, end := range groupEnds {
		for _, match := range matches[start:end] {
			if match {
				tracked++
				break
			}
		}
		start = end
	}
	return tracked, true, nil
}

func activeCoverageTimetableFilter(serviceDate, now time.Time) bson.M {
	return bson.M{"$and": bson.A{
		departuregraph.ServiceDateMongoFilter([]time.Time{serviceDate}),
		bson.M{"$or": bson.A{bson.M{"expiry": bson.M{"$exists": false}}, bson.M{"expiry": bson.M{"$gt": now}}}},
	}}
}

func scheduledCoverageRuns(ctx context.Context, date time.Time, serviceByRef map[string]string, refs []string) (map[realtimestore.DailyJourneyRunReference][]realtimestore.DailyJourneyRunReference, error) {
	scheduled := make(map[realtimestore.DailyJourneyRunReference][]realtimestore.DailyJourneyRunReference)
	if len(refs) == 0 {
		return scheduled, nil
	}
	now := time.Now()
	filter := activeCoverageTimetableFilter(date, now)
	filter["serviceref"] = bson.M{"$in": refs}
	// Darwin amends a run's route while leaving its original timetable ID in place.
	filter["datasource.datasetid"] = bson.M{"$ne": railutils.DarwinAmendmentDataset}
	cursor, err := database.GetCollection(database.JourneysCollectionName).Find(ctx, filter,
		options.Find().SetProjection(bson.M{"_id": 0, "primaryidentifier": 1, "serviceref": 1, "availability": 1, "otheridentifiers.TrainUID": 1}),
	)
	if err != nil {
		return nil, fmt.Errorf("find scheduled journeys for coverage: %w", err)
	}
	defer cursor.Close(ctx)
	var journeys []coverageJourney
	hasRail := false
	for cursor.Next(ctx) {
		var journey coverageJourney
		if err := cursor.Decode(&journey); err != nil {
			return nil, fmt.Errorf("decode scheduled journey for coverage: %w", err)
		}
		if journey.PrimaryIdentifier == "" || journey.Availability == nil || !journey.Availability.MatchDate(date) {
			continue
		}
		journey.Availability = nil // Keep only the identifiers after checking this date.
		hasRail = hasRail || journey.OtherIdentifiers.TrainUID != ""
		journeys = append(journeys, journey)
	}
	if err := cursor.Err(); err != nil {
		return nil, fmt.Errorf("read scheduled journeys for coverage: %w", err)
	}

	var replaced map[string]struct{}
	if hasRail {
		replaced, err = coverageReplacementIDs(ctx, date, now)
		if err != nil {
			return nil, err
		}
	}
	dateLabel := date.Format(ctdf.YearMonthDayFormat)
	for _, journey := range journeys {
		if _, superseded := replaced[journey.PrimaryIdentifier]; superseded {
			continue
		}
		service := serviceByRef[journey.ServiceRef]
		run := realtimestore.DailyJourneyRunReference{ServiceID: service, RunID: journey.PrimaryIdentifier}
		if uid := journey.OtherIdentifiers.TrainUID; uid != "" {
			run.RunID = "gb-nationalrailrealtime-" + dateLabel + ":" + uid
		}
		aliases := scheduled[run]
		if len(aliases) == 0 {
			aliases = append(aliases, run)
		}
		if run.RunID != journey.PrimaryIdentifier {
			aliases = append(aliases, realtimestore.DailyJourneyRunReference{ServiceID: service, RunID: journey.PrimaryIdentifier})
		}
		if journey.ServiceRef != service {
			aliases = append(aliases, realtimestore.DailyJourneyRunReference{ServiceID: journey.ServiceRef, RunID: run.RunID})
			if run.RunID != journey.PrimaryIdentifier {
				aliases = append(aliases, realtimestore.DailyJourneyRunReference{ServiceID: journey.ServiceRef, RunID: journey.PrimaryIdentifier})
			}
		}
		scheduled[run] = aliases
	}
	return scheduled, nil
}

func coverageReplacementIDs(ctx context.Context, date, now time.Time) (map[string]struct{}, error) {
	// A replacement may belong to a different service from its original run.
	filter := activeCoverageTimetableFilter(date, now)
	filter["datasource.datasetid"] = railutils.VSTPDataset
	filter["replacesjourneyrefs.0"] = bson.M{"$exists": true}
	cursor, err := database.GetCollection(database.JourneysCollectionName).Find(ctx, filter,
		options.Find().SetProjection(bson.M{"_id": 0, "availability": 1, "replacesjourneyrefs": 1}),
	)
	if err != nil {
		return nil, fmt.Errorf("find journey replacements for coverage: %w", err)
	}
	defer cursor.Close(ctx)
	replaced := make(map[string]struct{})
	for cursor.Next(ctx) {
		var journey ctdf.Journey
		if err := cursor.Decode(&journey); err != nil {
			return nil, fmt.Errorf("decode journey replacements for coverage: %w", err)
		}
		if journey.Availability != nil && journey.Availability.MatchDate(date) {
			for _, id := range journey.ReplacesJourneyRefs {
				replaced[id] = struct{}{}
			}
		}
	}
	return replaced, cursor.Err()
}

func realtimeJourneyCoverageServices(ctx context.Context, serviceID, operatorID string) ([]coverageService, error) {
	servicesCollection := database.GetCollection("services")
	projection := bson.M{"_id": 0, "primaryidentifier": 1, "otheridentifiers": 1}
	if serviceID != "" {
		var service coverageService
		if err := findCoverageIdentifier(ctx, servicesCollection, serviceID, projection, &service); err != nil {
			return nil, fmt.Errorf("find service for realtime journey coverage: %w", err)
		}
		return []coverageService{service}, nil
	}

	var operator coverageService
	if err := findCoverageIdentifier(ctx, database.GetCollection("operators"), operatorID, projection, &operator); err != nil {
		return nil, fmt.Errorf("find operator for realtime journey coverage: %w", err)
	}
	refs := make([]string, 0, len(operator.OtherIdentifiers)+1)
	if operator.PrimaryIdentifier != "" {
		refs = append(refs, operator.PrimaryIdentifier)
	}
	for _, id := range operator.OtherIdentifiers {
		if id != "" {
			refs = append(refs, id)
		}
	}
	cursor, err := servicesCollection.Find(ctx, bson.M{"operatorref": bson.M{"$in": refs}}, options.Find().SetProjection(projection))
	if err != nil {
		return nil, fmt.Errorf("find operator services for realtime journey coverage: %w", err)
	}
	defer cursor.Close(ctx)
	var services []coverageService
	if err := cursor.All(ctx, &services); err != nil {
		return nil, fmt.Errorf("read operator services for realtime journey coverage: %w", err)
	}
	return services, nil
}

func findCoverageIdentifier(ctx context.Context, collection *mongo.Collection, id string, projection bson.M, result *coverageService) error {
	findOptions := options.FindOne().SetProjection(projection)
	err := collection.FindOne(ctx, bson.M{"primaryidentifier": id}, findOptions).Decode(result)
	if errors.Is(err, mongo.ErrNoDocuments) {
		err = collection.FindOne(ctx, bson.M{"otheridentifiers": id}, findOptions.SetSort(bson.D{{Key: "primaryidentifier", Value: 1}})).Decode(result)
	}
	if errors.Is(err, mongo.ErrNoDocuments) {
		return ErrRealtimeJourneyCoverageNotFound
	}
	return err
}

func coverageServiceRefs(services []coverageService) (map[string]string, []string) {
	// A primary identifier takes precedence over any aliases. Ignore shared
	// aliases that cannot be safely attributed to one service.
	serviceByRef := make(map[string]string, len(services))
	for _, service := range services {
		for _, alias := range service.OtherIdentifiers {
			if alias == "" {
				continue
			}
			if current, present := serviceByRef[alias]; present && current != service.PrimaryIdentifier {
				serviceByRef[alias] = ""
			} else {
				serviceByRef[alias] = service.PrimaryIdentifier
			}
		}
	}
	for _, service := range services {
		if service.PrimaryIdentifier != "" {
			serviceByRef[service.PrimaryIdentifier] = service.PrimaryIdentifier
		}
	}
	references := make([]string, 0, len(serviceByRef))
	for ref, service := range serviceByRef {
		if service != "" {
			references = append(references, ref)
		}
	}

	return serviceByRef, references
}
