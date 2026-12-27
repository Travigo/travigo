package gtfs

import (
	"context"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/realtime/vehicletracker/identifiers"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// RetainOvernightJourneys runs after all schedule upserts, before stale row
// cleanup. Only trips missing from the replacement feed are candidates.
// Keeping the same _id lets both full and incremental publication carry the
// dated run forward. Both collections already have TTL indexes on expiry.
func RetainOvernightJourneys(ctx context.Context, source *ctdf.DataSourceReference, now time.Time) error {
	raw := database.GetCollection(database.JourneysRawCollectionName)
	filter := bson.M{
		"datasource.datasetid":      source.DatasetID,
		"datasource.originalformat": source.OriginalFormat,
		"datasource.timestamp":      bson.M{"$ne": source.Timestamp},
		// GTFS encodes 24:00 as January 2 of year zero. Include the
		// preceding hour for delayed arrivals just before midnight.
		"calls.arrival": bson.M{"$gte": time.Date(0, 1, 1, 23, 0, 0, 0, time.UTC)},
	}
	cursor, err := raw.Find(ctx, filter, options.Find().SetProjection(bson.M{
		// GTFS calls already encode hours beyond 24. Only the final leg
		// is needed to resolve the arrival on the local service date.
		"calls":                     bson.M{"$slice": -2},
		"departuretimezone":         1,
		"availability":              1,
		"datasource.timestamp":      1,
		"datasource.originalformat": 1,
	}))
	if err != nil {
		return err
	}
	defer cursor.Close(ctx)
	batch := database.NewCollectionBatch(ctx, raw, 500, 1<<20)
	for cursor.Next(ctx) {
		var j ctdf.Journey
		if err := cursor.Decode(&j); err != nil {
			return err
		}
		day, expiry := overnightRun(&j, now)
		if expiry.IsZero() {
			continue
		}
		availability := ctdf.Availability{Match: []ctdf.AvailabilityRule{
			{Type: ctdf.AvailabilityDate, Value: day.Format(time.DateOnly)},
		}}
		update := mongo.NewUpdateOneModel().SetFilter(bson.M{
			"_id":                  cursor.Current.Lookup("_id"),
			"datasource.timestamp": j.DataSource.Timestamp,
		}).SetUpdate(bson.M{"$set": bson.M{
			"datasource.timestamp": source.Timestamp,
			"availability":         availability,
			"expiry":               expiry,
		}})
		if err := batch.Add(update, 512); err != nil {
			return err
		}
	}
	if err := cursor.Err(); err != nil {
		return err
	}
	return batch.Flush()
}

func overnightRun(j *ctdf.Journey, now time.Time) (time.Time, time.Time) {
	if j.Availability == nil || j.DepartureTimezone == "" {
		return time.Time{}, time.Time{}
	}
	loc, err := identifiers.ScheduleLocation(j.DepartureTimezone)
	if err != nil {
		return time.Time{}, time.Time{}
	}
	local := now.In(loc)
	day := time.Date(local.Year(), local.Month(), local.Day()-1, 0, 0, 0, 0, loc)
	if !j.Availability.MatchDate(day) {
		return time.Time{}, time.Time{}
	}
	end := ctdf.ScheduledTimeOnServiceDate(j, j.LegCount()-1, day, ctdf.BoardTypeArrival)
	expiry := end.Add(time.Hour)
	if !expiry.After(now) {
		return time.Time{}, time.Time{}
	}
	return day, expiry
}
