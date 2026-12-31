package identifiers

import (
	"context"
	"fmt"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/realtime/telemetry"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type primaryIdentifierResult struct {
	PrimaryIdentifier string `bson:"primaryidentifier"`
}

func findPrimaryIdentifiers(collection *mongo.Collection, query bson.M, limit int64) ([]string, error) {
	opts := options.Find().SetProjection(bson.D{
		bson.E{Key: "primaryidentifier", Value: 1},
	}).SetLimit(limit)

	cursor, err := collection.Find(context.Background(), query, opts)
	if err != nil {
		return nil, err
	}
	defer cursor.Close(context.Background())

	var identifiers []string
	for cursor.Next(context.Background()) {
		var result primaryIdentifierResult
		if err := cursor.Decode(&result); err != nil {
			return nil, err
		}

		identifiers = append(identifiers, result.PrimaryIdentifier)
	}

	return identifiers, cursor.Err()
}

type siriJourneyCandidates struct {
	day        ctdf.ServiceDate
	available  []*ctdf.Journey
	count      int
	exactMatch *ctdf.Journey
}

func getAvailableJourneys(journeysCollection *mongo.Collection, framedVehicleJourneyDate time.Time, query bson.M, _ time.Time, findOpts ...*options.FindOptions) (siriJourneyCandidates, error) {
	return readSiriCandidates(journeysCollection, framedVehicleJourneyDate, query, telemetry.SiriCandidateDocuments, true, append(findOpts, siriCandidateProjection)...)
}

var siriCandidateProjection = options.Find().SetProjection(bson.D{

	{Key: "_id", Value: 0},
	{Key: "primaryidentifier", Value: 1},
	{Key: "serviceref", Value: 1},
	{Key: "operatorref", Value: 1},
	{Key: "otheridentifiers.GTFS-TripID", Value: 1},
	{Key: "otheridentifiers.GTFS-RouteID", Value: 1},
	{Key: "calls.activity", Value: 1},
	{Key: "direction", Value: 1},
	{Key: "departuretime", Value: 1},
	{Key: "departuretimezone", Value: 1},
	{Key: "datasource.originalformat", Value: 1},
	{Key: "destinationdisplay", Value: 1},
	{Key: "availability", Value: 1},
	{Key: "calls.stopref", Value: 1},
	{Key: "calls.start", Value: 1},
	{Key: "calls.end", Value: 1},
	{Key: "calls.arrival", Value: 1},
	{Key: "calls.departure", Value: 1},
})

func readSiriCandidates(collection *mongo.Collection, date time.Time, query bson.M, documents telemetry.Counter, includePath bool, opts ...*options.FindOptions) (siriJourneyCandidates, error) {
	candidates := siriJourneyCandidates{day: ctdf.DateOf(date)}
	count, err := scanSiriCandidates(collection, query, documents, includePath, func(journey *ctdf.Journey, _ int) {
		candidates.add(journey, date)
	}, opts...)
	candidates.count = count
	return candidates, err
}

func scanSiriCandidates(collection *mongo.Collection, query bson.M, documents telemetry.Counter, includePath bool, add func(*ctdf.Journey, int), opts ...*options.FindOptions) (int, error) {
	return scanSiriCandidateDocuments(collection, query, documents, func(cursor *mongo.Cursor) error {
		var decoded ctdf.Journey
		if err := cursor.Decode(&decoded); err != nil {
			return fmt.Errorf("decode SIRI journey: %w", err)
		}
		if includePath {
			if err := decoded.ValidatePath(); err != nil {
				return fmt.Errorf("decode SIRI journey path %q: %w", decoded.PrimaryIdentifier, err)
			}
		}
		add(&decoded, len(cursor.Current))
		return nil
	}, opts...)
}

func scanSiriCandidateDocuments(collection *mongo.Collection, query bson.M, documents telemetry.Counter, visit func(*mongo.Cursor) error, opts ...*options.FindOptions) (int, error) {
	started := time.Now()
	defer func() { telemetry.Observe(telemetry.SiriCandidateQuery, time.Since(started)) }()
	count := 0
	defer func() { telemetry.Add(documents, int64(count)) }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cursor, err := collection.Find(ctx, query, opts...)
	if err != nil {
		return 0, err
	}
	defer cursor.Close(ctx)

	for cursor.Next(ctx) {
		count++
		if err := visit(cursor); err != nil {
			return count, err
		}
	}
	return count, cursor.Err()
}

func (candidates *siriJourneyCandidates) add(journey *ctdf.Journey, date time.Time) {
	if journey.Availability != nil && journey.Availability.MatchDate(date) {
		candidates.available = append(candidates.available, journey)
	}
}
