package stats

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/realtime/realtimestore"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const realtimeJourneyDailyStatsCollection = "realtime_journey_daily_stats"
const realtimeJourneyDailyResponseBytes = 16 * 1024 * 1024

var ErrRealtimeJourneyDailyResponseTooLarge = errors.New("daily realtime data exceeds response limit")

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
