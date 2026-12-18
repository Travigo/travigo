package datasetversion

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestGraphChangeCheckpointAndConflict(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("checkpoint clears only its own marker", func(mt *mtest.T) {
		previous := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = previous })
		success := mtest.CreateSuccessResponse(bson.E{Key: "n", Value: 1}, bson.E{Key: "nModified", Value: 1})
		mt.AddMockResponses(success, success, success, success)
		token, err := BeginGraphChange(mt.Context(), "feed", GraphJourneys)
		if err != nil || token == "" {
			mt.Fatalf("begin token=%q err=%v", token, err)
		}
		stamp := time.Now().UTC().Truncate(time.Millisecond)
		err = CompleteGraphChange(mt.Context(), "feed", GraphJourneys, token, bson.M{"$max": bson.M{"publishedjourneysversion": stamp}})
		if err != nil {
			mt.Fatal(err)
		}
		events := mt.GetAllStartedEvents()
		parts, err := events[0].Command.Lookup("updates", "0", "u", "0", "$set", "token", "$ifNull").Array().Values()
		if err != nil || len(parts) != 2 {
			mt.Fatalf("unexpected begin condition %v %v", parts, err)
		}
		marker := events[1].Command.Lookup("updates", "0").Document()
		finish := events[2].Command.Lookup("updates", "0").Document()
		if parts[1].StringValue() != token ||
			marker.Lookup("u", "$set", string(GraphJourneys)).StringValue() != token ||
			!finish.Lookup("u", "$max", "publishedjourneysversion").Time().Equal(stamp) ||
			finish.Lookup("u", "$unset", string(GraphJourneys)).Type == 0 {
			mt.Fatalf("unexpected marker updates %v %s", parts, finish)
		}
	})
	mt.Run("active writer prevents another writer", func(mt *mtest.T) {
		previous := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = previous })
		mt.AddMockResponses(mtest.CreateSuccessResponse(bson.E{Key: "n", Value: 1}, bson.E{Key: "nModified", Value: 0}))
		if _, err := BeginGraphChange(mt.Context(), "feed", GraphTransfers); err == nil {
			mt.Fatal("expected active writer to prevent publication")
		}
	})
	mt.Run("failed write keeps a retryable quarantine", func(mt *mtest.T) {
		previous := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = previous })
		mt.AddMockResponses(
			mtest.CreateSuccessResponse(bson.E{Key: "n", Value: 1}, bson.E{Key: "nModified", Value: 1}),
			mtest.CreateSuccessResponse(bson.E{Key: "n", Value: 1}),
			mtest.CreateSuccessResponse(bson.E{Key: "n", Value: 1}),
			mtest.CreateSuccessResponse(bson.E{Key: "n", Value: 1}),
		)
		err := WithGraphChange(mt.Context(), "feed", GraphTransfers, nil, func() error { return errors.New("write failed") })
		if err == nil {
			mt.Fatal("expected failed publication")
		}
		update := mt.GetAllStartedEvents()[2].Command.Lookup("updates", "0", "u").Document()
		if token := update.Lookup("$set", string(GraphTransfers)).StringValue(); !strings.HasPrefix(token, "failed:active:") {
			mt.Fatalf("expected retryable quarantine, got %q", token)
		}
	})
}
