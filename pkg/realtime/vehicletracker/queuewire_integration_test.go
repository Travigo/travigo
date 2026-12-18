package vehicletracker

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/adjust/rmq/v5"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/realtime/journeyperformance"
	"github.com/travigo/travigo/pkg/realtime/telemetry"
	"github.com/travigo/travigo/pkg/redis_client"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestRealtimeQueueConsumesBinaryActualAndRejectsLegacyJSON(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("binary raw RMQ delivery", func(mt *mtest.T) {
		setupIdentificationTestRedis(mt.T)
		previousDatabase := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = previousDatabase })
		mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+".journeys", mtest.FirstBatch,
			bson.D{{Key: "primaryidentifier", Value: "schedule-trip"}}))
		conn, err := rmq.OpenConnectionWithRedisClient("binary-test", redis_client.Client, nil)
		if err != nil {
			mt.Fatal(err)
		}
		defer func() {
			select {
			case <-conn.StopAllConsuming():
			case <-time.After(5 * time.Second):
				mt.Error("RMQ did not stop")
			}
		}()
		queue, err := conn.OpenQueue("realtime-queue")
		if err != nil {
			mt.Fatal(err)
		}

		now := time.Now().UTC()
		date := now.Format("2006-01-02")
		actual := time.Date(now.Year(), now.Month(), now.Day(), 12, 1, 0, 0, time.UTC)
		journey := &ctdf.Journey{PrimaryIdentifier: "schedule-trip", ServiceRef: "service", DepartureTimezone: "UTC", Calls: []ctdf.JourneyCall{
			{Start: true, StopRef: "origin", Departure: time.Date(0, 1, 1, 11, 50, 0, 0, time.UTC)},
			{End: true, StopRef: "terminal", Arrival: time.Date(0, 1, 1, 12, 0, 0, 0, time.UTC)},
		}}
		actualEvent := &VehicleUpdateEvent{
			LocalID: "feed-trip", MessageType: VehicleUpdateEventTypeTrip, SourceType: "siri-lite",
			DataSource: &ctdf.DataSourceReference{DatasetID: "feed"}, SubmittedAt: now, RecordedAt: actual.Add(time.Second),
			VehicleLocationUpdate: &VehicleLocationUpdate{
				Timeframe:              date,
				IdentifyingInformation: map[string]string{"TripID": "trip", "LinkedDataset": "schedule"},
				ActualStopUpdates: []VehicleLocationEventActualStopUpdate{{
					StopID: "terminal", ArrivalTime: actual, HasOrder: true, Order: 1, SourceRevision: "fixture",
				}},
			},
		}
		binary, err := EncodeRealtimeQueueEvent(actualEvent)
		if err != nil {
			mt.Fatal(err)
		}
		// This is valid legacy JSON. Use a harmless message type so the
		// test fails on an accidental dual reader without unrelated work.
		legacy, err := json.Marshal(&VehicleUpdateEvent{
			LocalID: "legacy", MessageType: "Fixture", SourceType: "siri-lite", SubmittedAt: now, RecordedAt: now,
		})
		if err != nil {
			mt.Fatal(err)
		}
		if err := queue.PublishBytes(rmq.PayloadBytesWithHeader(binary, http.Header{"Trace-Id": {"binary"}}), legacy); err != nil {
			mt.Fatal(err)
		}
		if err := queue.StartConsuming(batchSize, trackerPollInterval); err != nil {
			mt.Fatal(err)
		}
		entry := &cachedTrackedJourney{Journey: journey, journeyID: "schedule-trip", StopOccurrences: journeyStopOccurrences(journey)}
		consumer := &BatchConsumer{trackedJourneyCache: &trackedJourneyCache{journeyCache: map[string]*cachedTrackedJourney{"schedule-trip": entry}}}
		seen := telemetry.Snapshot().Counters["malformed"]
		done := make(chan struct{})
		if _, err := queue.AddBatchConsumerFunc("binary-test", batchSize, trackerBatchWait, func(ds rmq.Deliveries) {
			consumer.Consume(ds)
			close(done)
		}); err != nil {
			mt.Fatal(err)
		}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			mt.Fatal("tracker did not consume the binary batch")
		}
		if got := telemetry.Snapshot().Counters["malformed"] - seen; got != 1 {
			mt.Fatalf("expected tracker to discard exactly the legacy JSON record, got %d", got)
		}
		stats, err := conn.CollectStats([]string{"realtime-queue"})
		if err != nil {
			mt.Fatal(err)
		}
		s := stats.QueueStats["realtime-queue"]
		if s.ReadyCount != 0 || s.UnackedCount() != 0 || s.RejectedCount != 0 {
			mt.Fatalf("exact raw deliveries were not acknowledged: %v", s)
		}
		msgs, err := redis_client.Client.XRange(mt.Context(), journeyperformance.ObservationStream, "-", "+").Result()
		if err != nil || len(msgs) != 1 {
			mt.Fatalf("expected one resulting actual observation, got %d: %v", len(msgs), err)
		}
		var observation journeyperformance.Observation
		if err := json.Unmarshal([]byte(msgs[0].Values["observation"].(string)), &observation); err != nil {
			mt.Fatal(err)
		}
		if observation.RunID != "schedule-trip:"+date || observation.CallIndex != 1 ||
			observation.EvidenceClass != journeyperformance.EvidenceProviderActual || observation.SourceRevision != "fixture" ||
			!observation.ActualAt.Equal(actual) || observation.ActualAt.Sub(observation.ScheduledAt) != time.Minute {
			mt.Fatalf("changed actual evidence after binary processing: %+v", observation)
		}
	})
}
