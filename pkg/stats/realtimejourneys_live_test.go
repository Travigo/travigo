package stats

import (
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/realtime/vehicletracker/identifiers"
	"github.com/travigo/travigo/pkg/redis_client"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestLiveTrackerCoverage(t *testing.T) {
	now := time.Now()
	stale := now.Add(-time.Hour)
	r := LiveCoverage{AsOf: now}
	r.observe(&LiveCoverageRun{}, nil)
	r.observe(&LiveCoverageRun{Expected: true}, nil)
	r.observe(&LiveCoverageRun{Expected: true}, &ctdf.RealtimeJourney{VehicleLocationObservedAt: &stale})
	for _, source := range []ctdf.RealtimeJourneyReliabilityType{ctdf.RealtimeJourneyReliabilityExternalProvided, ctdf.RealtimeJourneyReliabilityTripDelay, ctdf.RealtimeJourneyReliabilityLocationWithTrack} {
		live := &ctdf.RealtimeJourney{ModificationDateTime: now, Reliability: source, VehicleLocation: ctdf.Location{Type: "Point"}, VehicleLocationObservedAt: &stale, Stops: map[string]*ctdf.RealtimeJourneyStops{"b": {TimeType: ctdf.RealtimeJourneyStopTimeEstimatedFuture, ArrivalTime: now.Add(time.Minute)}}}
		if source == ctdf.RealtimeJourneyReliabilityLocationWithTrack {
			live.VehicleLocationObservedAt = &now
		}
		r.observe(&LiveCoverageRun{Expected: true}, live)
	}
	if r.Scheduled != 6 || r.Expected != 5 || r.Fresh != 3 || r.Stale != 1 || r.Missing != 1 || r.GPS != 1 || r.ProviderPredictions != 1 || r.GPSPredictions != 1 || r.TripDelay != 1 {
		t.Fatalf("wrong breakdown %+v", r)
	}
}

func TestLiveTrackerCoverageOvernight(t *testing.T) {
	t.Chdir("../..")
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("North West GTFS evidence", func(mt *mtest.T) {
		server := miniredis.RunT(mt.T)
		oldDB, oldClient := database.Instance, redis_client.Client
		database.Instance = &database.MongoInstance{Database: mt.DB, Client: mt.Client}
		redis_client.Client = redis.NewClient(&redis.Options{Addr: server.Addr()})
		defer func() { redis_client.Client.Close(); database.Instance, redis_client.Client = oldDB, oldClient }()
		now := time.Date(2026, 12, 16, 0, 10, 0, 0, time.UTC)
		clock := time.Date(0, 1, 1, 23, 45, 0, 0, time.UTC)
		const dataset = "gb-dft-bods-gtfs-schedule-north-west"
		const journey = dataset + "-journey-123"
		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, mt.DB.Name()+".services", mtest.FirstBatch, bson.D{{Key: "primaryidentifier", Value: "line"}, {Key: "otheridentifiers", Value: bson.A{"regional"}}}),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".dataset_versions", mtest.FirstBatch),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".journeys", mtest.FirstBatch, bson.D{
				{Key: "primaryidentifier", Value: journey}, {Key: "serviceref", Value: "regional"},
				{Key: "datasource", Value: bson.M{"datasetid": dataset, "originalformat": "gtfs-schedule"}},
				{Key: "otheridentifiers", Value: bson.M{"GTFS-TripID": "123", "GTFS-RouteID": "R"}},
				{Key: "departuretimezone", Value: "Europe/London"}, {Key: "direction", Value: "0"},
				{Key: "availability", Value: bson.M{"match": bson.A{bson.M{"type": "Date", "value": "2026-12-15"}}}},
				{Key: "calls", Value: bson.A{bson.M{"start": true, "departure": clock}, bson.M{"end": true, "arrival": clock.Add(time.Hour)}}},
			}),
		)
		key := identifiers.MappingKey(identifiers.GTFSMappingID("gb-dft-bods-gtfs-realtime-realtime-2026-12-16-123", "R", "0", true))
		if err := redis_client.Client.HSet(mt.Context(), key, "journey_id", journey, "last_updated", now.UnixNano(), "service_date", "2026-12-15").Err(); err != nil {
			mt.Fatal(err)
		}
		r, err := LiveJourneyCoverage(mt.Context(), now, "line", "")
		if err != nil || r.Scheduled != 1 || r.Expected != 1 || r.Missing != 1 || r.Runs[0].Service != "line" || r.Runs[0].GTFSEvidence != "matchedWithoutFreshData" {
			mt.Fatalf("report %+v, err %v", r, err)
		}
	})
}
