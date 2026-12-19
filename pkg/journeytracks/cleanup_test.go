package journeytracks

import (
	"context"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestCleanupOSMRailTracksProtectsJourneyReferences(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("only delete unreferenced tracks", func(mt *mtest.T) {
		previous := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = previous })

		reply := func(collection string, documents ...bson.D) {
			mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+"."+collection, mtest.FirstBatch, documents...))
		}
		reply("journey_tracks",
			bson.D{{Key: "primaryidentifier", Value: "raw-fallback"}},
			bson.D{{Key: "primaryidentifier", Value: "staged"}},
			bson.D{{Key: "primaryidentifier", Value: "live"}},
			bson.D{{Key: "primaryidentifier", Value: "unused"}},
		)
		reply(database.JourneysRawCollectionName, bson.D{{Key: "calls", Value: bson.A{
			bson.D{{Key: "outgoing", Value: bson.D{{Key: "trackref", Value: "raw-fallback"}}}},
		}}})
		reply(database.JourneysStagingCollectionName, bson.D{{Key: "trackref", Value: "staged"}})
		reply(database.JourneysCollectionName, bson.D{{Key: "calls", Value: bson.A{
			bson.D{{Key: "outgoing", Value: bson.D{{Key: "trackref", Value: "live"}}}},
		}}})
		reply(RouteCollectionName)
		mt.AddMockResponses(mtest.CreateSuccessResponse(bson.E{Key: "n", Value: 1}))

		source := &ctdf.DataSourceReference{DatasetID: "osm", OriginalFormat: "gb-osm-rail-tracks", Timestamp: "123"}
		if err := CleanupOSMRailTracks(context.Background(), source); err != nil {
			mt.Fatal(err)
		}
		events := mt.GetAllStartedEvents()
		if len(events) != 6 || events[5].CommandName != "delete" {
			mt.Fatalf("expected five reads and one delete, got %v", events)
		}
		deletions, err := events[5].Command.Lookup("deletes").Array().Values()
		if err != nil || len(deletions) != 1 {
			mt.Fatalf("delete requests = %v, %v", deletions, err)
		}
		refs, err := deletions[0].Document().Lookup("q", "primaryidentifier", "$in").Array().Values()
		if err != nil || len(refs) != 1 || refs[0].StringValue() != "unused" {
			mt.Fatalf("deleted track refs = %v, %v", refs, err)
		}
	})
}

func TestPublishedGTFSRetainsRequestOnCleanupFailure(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("failed track query", func(mt *mtest.T) {
		previous := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		defer func() { database.Instance = previous }()
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "db.dataset_versions", mtest.FirstBatch, bson.D{{Key: "dataset", Value: "feed"}, {Key: "pendinggtfstrackcleanup", Value: "123"}}),
			mtest.CreateCommandErrorResponse(mtest.CommandError{Code: 2, Message: "failed"}))
		if CleanupPublishedGTFS(t.Context(), time.Now()) == nil {
			mt.Fatal("expected failure")
		}
		events := mt.GetAllStartedEvents()
		if len(events) != 2 || events[1].Command.Lookup("filter", "datasource.timestamp", "$lt").StringValue() != "123" {
			mt.Fatal("must only read earlier generations and retain the request")
		}
	})
}
