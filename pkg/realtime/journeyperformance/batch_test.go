package journeyperformance

import (
	"fmt"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/redis_client"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestObservationBatchReplay(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("retry a stale upsert and preserve unacknowledged observations", func(mt *mtest.T) {
		client, messages, obs := batchFixture(mt, 2)
		ctx := mt.Context()
		mt.AddMockResponses(mtest.CreateWriteConcernErrorResponse(mtest.WriteConcernError{Code: 64, Message: "unknown outcome"}))
		if err := processMessages(ctx, "worker", messages); err == nil || client.XLen(ctx, ObservationStream).Val() != 2 {
			mt.Fatalf("failed batch acknowledged: %v", err)
		}
		mt.ClearEvents()
		mt.AddMockResponses(mtest.CreateWriteErrorsResponse(mtest.WriteError{Index: 3, Code: 11000, Message: "duplicate key"}), mtest.CreateSuccessResponse(bson.E{Key: "n", Value: 2}))
		if err := processMessages(ctx, "worker", messages); err != nil {
			mt.Fatal(err)
		}
		events := mt.GetAllStartedEvents()
		if len(events) != 2 {
			mt.Fatalf("expected ordered write and suffix retry, got %d commands", len(events))
		}
		first, _ := events[0].Command.Lookup("updates").Array().Values()
		retry, _ := events[1].Command.Lookup("updates").Array().Values()
		if len(first) != 6 || len(retry) != 3 || retry[0].Document().Lookup("q", "_id").StringValue() != "1" || retry[0].Document().Lookup("upsert").Boolean() {
			mt.Fatal("incorrect duplicate-key retry")
		}
		if retry[2].Document().Lookup("q", "baselineschedulefingerprint").StringValue() != obs.ScheduleFingerprint {
			mt.Fatal("lost terminal guard")
		}
		if client.XLen(ctx, ObservationStream).Val() != 0 || client.ZScore(ctx, ObservedServicesKey(obs.StopRef), obs.ServiceID).Val() <= 0 {
			mt.Fatal("missing service history or unacknowledged messages")
		}
	})
}

func batchFixture(mt *mtest.T, count int) (*redis.Client, []redis.XMessage, Observation) {
	server := miniredis.RunT(mt.T)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	mt.Cleanup(func() { client.Close() })
	oldRedis, oldMongo := redis_client.Client, database.Instance
	redis_client.Client = client
	database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
	mt.Cleanup(func() { redis_client.Client, database.Instance = oldRedis, oldMongo })
	ctx := mt.Context()
	if err := client.XGroupCreateMkStream(ctx, ObservationStream, consumerGroup, "0").Err(); err != nil {
		mt.Fatal(err)
	}
	now := time.Now().UTC()
	run := timezonePerformanceRun("UTC", now.Format("2006-01-02"), 8, 0, 9, 20)
	obs, ok := NewActualObservation(run, 1, EventArrival, now, "fixture", "batch", "confirmed", "", time.Time{}, now)
	if !ok || !obs.TerminalEligible {
		mt.Fatal("invalid terminal fixture")
	}
	for i := range count {
		obs.RunID = fmt.Sprint(i)
		obs.ServiceID = "route-" + obs.RunID
		if err := Enqueue(ctx, obs); err != nil {
			mt.Fatal(err)
		}
	}
	streams, err := client.XReadGroup(ctx, &redis.XReadGroupArgs{Group: consumerGroup, Consumer: "worker", Streams: []string{ObservationStream, ">"}, Count: int64(count)}).Result()
	if err != nil {
		mt.Fatal(err)
	}
	return client, streams[0].Messages, obs
}

func TestObservationBatchIsolatesRejectedWrite(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	for offset := range 3 {
		mt.Run(fmt.Sprintf("failed write %d", offset), func(mt *mtest.T) {
			client, messages, obs := batchFixture(mt, 3)
			ctx := mt.Context()
			rejected := mtest.CreateWriteErrorsResponse(mtest.WriteError{Index: 3 + offset, Code: 121, Message: "rejected"})
			mt.AddMockResponses(rejected, mtest.CreateSuccessResponse())
			if err := processMessages(ctx, "worker", messages); err != nil {
				mt.Fatal(err)
			}
			events := mt.GetAllStartedEvents()
			if len(events) != 2 {
				mt.Fatalf("got %d commands", len(events))
			}
			suffix, _ := events[1].Command.Lookup("updates").Array().Values()
			if len(suffix) != 3 || suffix[0].Document().Lookup("q", "_id").StringValue() != "2" {
				mt.Fatal("continued the rejected observation or skipped its neighbour")
			}
			pending, err := client.XPending(ctx, ObservationStream, consumerGroup).Result()
			if err != nil || pending.Count != 1 || pending.Lower != messages[1].ID || client.XLen(ctx, ObservationStream).Val() != 1 {
				mt.Fatalf("wrong pending message: %+v %v", pending, err)
			}
			key := ObservedServicesKey(obs.StopRef)
			if client.ZCard(ctx, key).Val() != 2 || client.ZScore(ctx, key, "route-1").Err() != redis.Nil {
				mt.Fatal("incorrect service associations")
			}
			// A repeat rejection must also leave the isolated observation pending.
			mt.AddMockResponses(mtest.CreateWriteErrorsResponse(mtest.WriteError{Index: offset, Code: 121, Message: "rejected"}))
			if err := processMessages(ctx, "worker", messages[1:2]); err != nil || client.XLen(ctx, ObservationStream).Val() != 1 {
				mt.Fatalf("repeat failure lost pending message: %v", err)
			}
			mt.AddMockResponses(mtest.CreateSuccessResponse())
			if err := processMessages(ctx, "worker", messages[1:2]); err != nil || client.XLen(ctx, ObservationStream).Val() != 0 || client.ZCard(ctx, key).Val() != 3 {
				mt.Fatalf("recovery failed: %v", err)
			}
		})
	}
}

func TestObservationBatchBoundedStaleReplay(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("32 stale terminal events", func(mt *mtest.T) {
		const count = 32
		client, messages, _ := batchFixture(mt, count)
		for i := range count {
			index := 3
			if i == 0 {
				index = 0
			}
			mt.AddMockResponses(mtest.CreateWriteErrorsResponse(mtest.WriteError{Index: index, Code: 11000, Message: "duplicate key"}))
		}
		mt.AddMockResponses(mtest.CreateSuccessResponse())
		if err := processMessages(mt.Context(), "worker", messages); err != nil {
			mt.Fatal(err)
		}
		events := mt.GetAllStartedEvents()
		total := 0
		for i, ev := range events {
			updates, err := ev.Command.Lookup("updates").Array().Values()
			if err != nil || len(updates) == 0 {
				mt.Fatalf("invalid write %v", err)
			}
			total += len(updates)
			if i > 0 && (len(updates) > 6 || updates[0].Document().Lookup("upsert").Boolean() || updates[0].Document().Lookup("q", "_id").StringValue() != fmt.Sprint(i-1)) {
				mt.Fatalf("incorrect retry at %d", i)
			}
		}
		mt.Logf("%d commands, %d update models", len(events), total)
		if len(events) != count+1 || total > 9*count || client.XLen(mt.Context(), ObservationStream).Val() != 0 {
			mt.Fatal("unbounded or incomplete replay")
		}
	})
}

func TestObservationBatchKeepsConfirmedProgress(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("uncertain retry after duplicate", func(mt *mtest.T) {
		client, messages, obs := batchFixture(mt, 4)
		ctx := mt.Context()
		mt.AddMockResponses(
			mtest.CreateWriteErrorsResponse(mtest.WriteError{Index: 3, Code: 11000, Message: "duplicate key"}),
			mtest.CreateWriteConcernErrorResponse(mtest.WriteConcernError{Code: 64, Message: "unknown outcome"}),
		)
		if err := processMessages(ctx, "worker", messages); err == nil {
			mt.Fatal("lost write concern failure")
		}
		pending, err := client.XPending(ctx, ObservationStream, consumerGroup).Result()
		if err != nil || pending.Count != 3 || pending.Lower != messages[1].ID || client.XLen(ctx, ObservationStream).Val() != 3 {
			mt.Fatalf("wrong pending suffix: %+v %v", pending, err)
		}
		key := ObservedServicesKey(obs.StopRef)
		if client.ZCard(ctx, key).Val() != 1 || client.ZScore(ctx, key, "route-0").Val() <= 0 {
			mt.Fatal("only first observation should have updated history")
		}
	})
	mt.Run("timeout after rejection and successful retry window", func(mt *mtest.T) {
		client, messages, obs := batchFixture(mt, 6)
		ctx := mt.Context()
		mt.AddMockResponses(
			mtest.CreateWriteErrorsResponse(mtest.WriteError{Index: 4, Code: 121, Message: "rejected"}),
			mtest.CreateSuccessResponse(),
			mtest.CreateCommandErrorResponse(mtest.CommandError{Code: 50, Message: "deadline exceeded"}),
		)
		if err := processMessages(ctx, "worker", messages); err == nil {
			mt.Fatal("lost timeout")
		}
		remaining, err := client.XRange(ctx, ObservationStream, "-", "+").Result()
		if err != nil || len(remaining) != 3 || remaining[0].ID != messages[1].ID || remaining[1].ID != messages[4].ID || remaining[2].ID != messages[5].ID {
			mt.Fatalf("expected rejection and uncertain suffix to remain: %v (%d entries)", err, len(remaining))
		}
		key := ObservedServicesKey(obs.StopRef)
		if client.ZCard(ctx, key).Val() != 3 || client.ZScore(ctx, key, "route-1").Err() != redis.Nil {
			mt.Fatal("incorrect service history before replay")
		}
		mt.AddMockResponses(mtest.CreateSuccessResponse())
		if err := processMessages(ctx, "worker", remaining); err != nil || client.XLen(ctx, ObservationStream).Val() != 0 || client.ZCard(ctx, key).Val() != 6 {
			mt.Fatalf("replay failed: %v", err)
		}
	})
}
