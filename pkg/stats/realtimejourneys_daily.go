package stats

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/realtime/realtimestore"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const realtimeJourneyDailyStatsCollection = "realtime_journey_daily_stats"
const realtimeJourneyDailyResponseBytes = 16 * 1024 * 1024

var ErrRealtimeJourneyDailyResponseTooLarge = errors.New("daily realtime data exceeds response limit")
var ErrRealtimeJourneyCoverageNotFound = errors.New("service or operator not found")

// RealtimeJourneyServiceCount counts distinct realtime runs for a service.
type RealtimeJourneyServiceCount struct {
	ServiceID string `bson:"serviceid" json:"serviceid"`
	Journeys  int64  `bson:"journeys" json:"journeys"`
}

// RealtimeJourneyDailySnapshot stores one cumulative count per service date.
type RealtimeJourneyDailySnapshot struct {
	Date      string                        `bson:"_id" json:"date"`
	UpdatedAt time.Time                     `bson:"updatedat" json:"updatedat"`
	Services  []RealtimeJourneyServiceCount `bson:"services" json:"services"`
	Total     int64                         `bson:"total" json:"-"`
}

// PublishRealtimeJourneyDailySnapshots persists the counts from open service
// dates, including recent past dates with late observations or failed publishes.
func PublishRealtimeJourneyDailySnapshots(ctx context.Context, at time.Time) error {
	counts, err := realtimestore.DailyJourneyServiceCounts(ctx, at)
	if err != nil {
		return err
	}
	collection := database.GetCollection(realtimeJourneyDailyStatsCollection)
	var publishErrors []error
	for date, serviceCounts := range counts {
		if err := saveRealtimeJourneyDailySnapshot(ctx, collection, date, at.UTC(), serviceCounts); err != nil {
			publishErrors = append(publishErrors, fmt.Errorf("publish realtime journey stats for %s: %w", date, err))
		}
	}
	return errors.Join(publishErrors...)
}

func saveRealtimeJourneyDailySnapshot(ctx context.Context, collection *mongo.Collection, date string, at time.Time, counts map[string]int64) error {
	filter := bson.M{"_id": date}
	for range 4 {
		var existing RealtimeJourneyDailySnapshot
		err := collection.FindOne(ctx, filter).Decode(&existing)
		if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
			return err
		}
		newSnapshot := errors.Is(err, mongo.ErrNoDocuments)

		// Keep counts monotonic even if another stats run publishes first or
		// Redis loses its temporary state. Only new Redis observations can
		// increase the corresponding stored service count.
		merged := make(map[string]int64, len(counts))
		for _, service := range existing.Services {
			merged[service.ServiceID] = service.Journeys
		}
		for service, count := range counts {
			merged[service] = max(merged[service], count)
		}
		snapshot := RealtimeJourneyDailySnapshot{
			Date: date, UpdatedAt: at,
			Services: make([]RealtimeJourneyServiceCount, 0, len(merged)),
		}
		for serviceID, count := range merged {
			snapshot.Services = append(snapshot.Services, RealtimeJourneyServiceCount{ServiceID: serviceID, Journeys: count})
			snapshot.Total += count
		}
		if !newSnapshot && snapshot.Total == existing.Total {
			return nil
		}
		sort.Slice(snapshot.Services, func(i, j int) bool {
			return snapshot.Services[i].ServiceID < snapshot.Services[j].ServiceID
		})

		if newSnapshot {
			if _, err := collection.InsertOne(ctx, snapshot); !mongo.IsDuplicateKeyError(err) {
				return err
			}
			continue
		}
		result, err := collection.UpdateOne(ctx,
			bson.M{"_id": date, "total": existing.Total},
			bson.M{"$set": bson.M{"services": snapshot.Services, "total": snapshot.Total}, "$max": bson.M{"updatedat": at}},
		)
		if err != nil || result.MatchedCount == 1 {
			return err
		}
	}
	return errors.New("concurrent stats writes prevented saving the daily count")
}

// GetRealtimeJourneyDailySnapshots reads a bounded date range in ascending
// order. When serviceID is supplied, Mongo returns only the requested count.
func GetRealtimeJourneyDailySnapshots(ctx context.Context, from, to string, serviceID string, limit int64) ([]RealtimeJourneyDailySnapshot, error) {
	filter := bson.M{"_id": bson.M{"$gte": from, "$lte": to}}
	findOptions := options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}).SetLimit(limit)
	if serviceID != "" {
		findOptions.SetProjection(bson.M{"updatedat": 1, "services": bson.M{"$elemMatch": bson.M{"serviceid": serviceID}}})
	}
	cursor, err := database.GetCollection(realtimeJourneyDailyStatsCollection).Find(ctx, filter, findOptions)
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)

	snapshots := make([]RealtimeJourneyDailySnapshot, 0)
	totalBytes := 0
	for cursor.Next(ctx) {
		totalBytes += len(cursor.Current)
		if totalBytes > realtimeJourneyDailyResponseBytes {
			return nil, ErrRealtimeJourneyDailyResponseTooLarge
		}
		var snapshot RealtimeJourneyDailySnapshot
		if err := cursor.Decode(&snapshot); err != nil {
			return nil, err
		}
		if serviceID != "" && len(snapshot.Services) == 0 {
			snapshot.Services = []RealtimeJourneyServiceCount{{ServiceID: serviceID}}
		}
		snapshots = append(snapshots, snapshot)
	}
	return snapshots, cursor.Err()
}

// RealtimeJourneyCoverage describes how many scheduled journeys were observed
// with realtime data for one service date.
type RealtimeJourneyCoverage struct {
	Date              string  `json:"date"`
	TrackedJourneys   int64   `json:"trackedJourneys"`
	ScheduledJourneys int64   `json:"scheduledJourneys"`
	Percentage        float64 `json:"percentage"`
}

type coverageService struct {
	PrimaryIdentifier string   `bson:"primaryidentifier"`
	OtherIdentifiers  []string `bson:"otheridentifiers"`
}

type coverageJourney struct {
	ServiceRef   string             `bson:"serviceref"`
	Availability *ctdf.Availability `bson:"availability"`
}

// GetRealtimeJourneyCoverage counts timetable journeys whose availability
// matches date and compares them with the day's distinct realtime run count.
// Exactly one of serviceID and operatorID must be provided.
func GetRealtimeJourneyCoverage(ctx context.Context, date, serviceID, operatorID string) (RealtimeJourneyCoverage, error) {
	coverage := RealtimeJourneyCoverage{Date: date}
	if (serviceID == "") == (operatorID == "") {
		return coverage, errors.New("specify exactly one service or operator")
	}

	services, err := realtimeJourneyCoverageServices(ctx, serviceID, operatorID)
	if err != nil {
		return coverage, err
	}

	serviceByReference := make(map[string]string)
	serviceIDs := make(map[string]struct{}, len(services))
	for _, service := range services {
		if service.PrimaryIdentifier == "" {
			continue
		}
		serviceIDs[service.PrimaryIdentifier] = struct{}{}
		serviceByReference[service.PrimaryIdentifier] = service.PrimaryIdentifier
		for _, identifier := range service.OtherIdentifiers {
			if identifier != "" {
				serviceByReference[identifier] = service.PrimaryIdentifier
			}
		}
	}

	serviceReferences := make([]string, 0, len(serviceByReference))
	for reference := range serviceByReference {
		serviceReferences = append(serviceReferences, reference)
	}
	if len(serviceReferences) > 0 {
		serviceDate, err := time.ParseInLocation(ctdf.YearMonthDayFormat, date, time.UTC)
		if err != nil {
			return coverage, err
		}
		journeys, err := database.GetCollection(database.JourneysCollectionName).Find(ctx,
			bson.M{"serviceref": bson.M{"$in": serviceReferences}},
			options.Find().SetProjection(bson.M{"_id": 0, "serviceref": 1, "availability": 1}),
		)
		if err != nil {
			return coverage, fmt.Errorf("find scheduled journeys for coverage: %w", err)
		}
		defer journeys.Close(ctx)
		for journeys.Next(ctx) {
			var journey coverageJourney
			if err := journeys.Decode(&journey); err != nil {
				return coverage, fmt.Errorf("decode scheduled journey for coverage: %w", err)
			}
			if journey.Availability == nil || !journey.Availability.MatchDate(serviceDate) {
				continue
			}
			if _, ok := serviceByReference[journey.ServiceRef]; ok {
				coverage.ScheduledJourneys++
			}
		}
		if err := journeys.Err(); err != nil {
			return coverage, fmt.Errorf("read scheduled journeys for coverage: %w", err)
		}
	}

	var snapshot RealtimeJourneyDailySnapshot
	err = database.GetCollection(realtimeJourneyDailyStatsCollection).FindOne(ctx,
		bson.M{"_id": date}, options.FindOne().SetProjection(bson.M{"services": 1}),
	).Decode(&snapshot)
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return coverage, fmt.Errorf("read daily realtime journey counts for coverage: %w", err)
	}
	for _, service := range snapshot.Services {
		if _, ok := serviceIDs[service.ServiceID]; ok {
			coverage.TrackedJourneys += service.Journeys
		}
	}
	if coverage.ScheduledJourneys > 0 {
		coverage.Percentage = float64(coverage.TrackedJourneys) / float64(coverage.ScheduledJourneys) * 100
	}
	return coverage, nil
}

func realtimeJourneyCoverageServices(ctx context.Context, serviceID, operatorID string) ([]coverageService, error) {
	servicesCollection := database.GetCollection("services")
	if serviceID != "" {
		var service coverageService
		err := servicesCollection.FindOne(ctx, bson.M{"$or": bson.A{
			bson.M{"primaryidentifier": serviceID},
			bson.M{"otheridentifiers": serviceID},
		}}).Decode(&service)
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, ErrRealtimeJourneyCoverageNotFound
		}
		if err != nil {
			return nil, fmt.Errorf("find service for realtime journey coverage: %w", err)
		}
		return []coverageService{service}, nil
	}

	var operator ctdf.Operator
	err := database.GetCollection("operators").FindOne(ctx, bson.M{"$or": bson.A{
		bson.M{"primaryidentifier": operatorID},
		bson.M{"otheridentifiers": operatorID},
	}}).Decode(&operator)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, ErrRealtimeJourneyCoverageNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("find operator for realtime journey coverage: %w", err)
	}

	operatorReferences := append([]string{operator.PrimaryIdentifier}, operator.OtherIdentifiers...)
	cursor, err := servicesCollection.Find(ctx, bson.M{"operatorref": bson.M{"$in": operatorReferences}},
		options.Find().SetProjection(bson.M{"_id": 0, "primaryidentifier": 1, "otheridentifiers": 1}),
	)
	if err != nil {
		return nil, fmt.Errorf("find operator services for realtime journey coverage: %w", err)
	}
	defer cursor.Close(ctx)
	services := make([]coverageService, 0)
	for cursor.Next(ctx) {
		var service coverageService
		if err := cursor.Decode(&service); err != nil {
			return nil, fmt.Errorf("decode operator service for realtime journey coverage: %w", err)
		}
		services = append(services, service)
	}
	if err := cursor.Err(); err != nil {
		return nil, fmt.Errorf("read operator services for realtime journey coverage: %w", err)
	}
	return services, nil
}
