package developerapi

import (
	"context"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestConcurrentUsageAggregation(t *testing.T) {
	var recorder usageRecorder
	key := usageDimension{Outcome: "admitted", OperationID: "planner.plan", KeyID: "key"}
	id := primitive.NewObjectID()
	now := time.Now().UTC()
	var group sync.WaitGroup
	for i := range 8 {
		group.Go(func() {
			for range 2000 {
				recorder.add(key, id, 5, 1, now.Add(time.Duration(i)*time.Second))
			}
		})
	}
	group.Wait()
	batch := recorder.take()
	require.Len(t, batch.totals, 1)
	require.EqualValues(t, 16000, batch.totals[key].Requests)
	require.EqualValues(t, 80000, batch.totals[key].Units)
	require.EqualValues(t, 16000, batch.totals[key].HandlerErrors)
	require.Equal(t, now.Add(7*time.Second), batch.lastUsed[id])
	recorder.add(key, id, 5, 0, now)
	next := recorder.take()
	require.NotEqual(t, usageFragmentID(batch.id, key), usageFragmentID(next.id, key))
	require.EqualValues(t, 1, next.totals[key].Requests)
	require.Nil(t, recorder.take())
}

func TestUsageFinalStatusAndThrottling(t *testing.T) {
	quotaRedis(t)
	usage.take()
	t.Cleanup(func() { usage.take() })
	op := &operationPolicy{ID: "planner.plan", Scope: "planner:read", Group: "planner", Cost: 5}
	scopes := []string{op.Scope}
	id := &authenticatedKey{Account: accountRecord{Tier: "free", Scopes: scopes}, App: appRecord{Scopes: scopes}, Key: keyRecord{Scopes: scopes}}
	app := fiber.New()
	app.Get("/", func(c *fiber.Ctx) error {
		return keyRequestHandler(c, op, func() (*authenticatedKey, error) { return id, nil })
	}, func(c *fiber.Ctx) error { return fiber.ErrBadGateway })
	for _, status := range []int{502, 429} {
		res, err := app.Test(httptest.NewRequest("GET", "/", nil))
		require.NoError(t, err)
		res.Body.Close()
		require.Equal(t, status, res.StatusCode)
		if status == 429 {
			require.Equal(t, "10", res.Header.Get("Retry-After"))
		}
	}
	batch := usage.take()
	require.Len(t, batch.totals, 2)
	for k, total := range batch.totals {
		require.EqualValues(t, 1, total.Requests)
		if k.Outcome == "admitted" {
			require.Equal(t, "5xx", k.StatusClass)
			require.EqualValues(t, 1, total.HandlerErrors)
			require.EqualValues(t, 5, total.Units)
		} else {
			require.Equal(t, "throttled", k.Outcome)
			require.Zero(t, total.Units)
		}
	}
}

func TestUsageRetryAndShutdown(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("partial write", func(mt *mtest.T) {
		mockDatabase(mt)
		usage.take()
		key := usageDimension{Outcome: "admitted", KeyID: "key", Hour: time.Now().UTC().Truncate(time.Hour)}
		id := primitive.NewObjectID()
		usage.add(key, id, 2, 0, time.Now())
		batch := usage.take()
		ok := mtest.CreateSuccessResponse(bson.E{Key: "n", Value: 1})
		mt.AddMockResponses(ok, mtest.CreateWriteErrorsResponse(mtest.WriteError{Code: 2, Message: "failed last-used write"}), ok, ok)
		require.Error(mt, batch.flush(context.Background()))
		require.NoError(mt, batch.flush(context.Background()))
		events := mt.GetAllStartedEvents()
		require.Len(mt, events, 4)
		for _, i := range []int{0, 2} {
			update := events[i].Command.Lookup("updates", "0")
			require.Equal(mt, usageFragmentID(batch.id, key), update.Document().Lookup("q", "_id").StringValue())
			require.EqualValues(mt, 1, update.Document().Lookup("u", "$setOnInsert", "requests").AsInt64())
		}
		mt.AddMockResponses(ok, ok)
		stop := StartUsageRecorder()
		usage.add(key, id, 2, 0, time.Now())
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		stop(ctx)
		require.NoError(mt, ctx.Err())
		require.Len(mt, mt.GetAllStartedEvents(), 6)
		require.Nil(mt, usage.take())
	})
}
