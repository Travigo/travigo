package gtfs

import (
	"testing"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"github.com/travigo/travigo/pkg/datasetversion"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestMissingTransfersTableRetiresPreviousRules(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("reconcile absent table", func(mt *mtest.T) {
		previous := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = previous })
		success := mtest.CreateSuccessResponse(bson.E{Key: "n", Value: 1}, bson.E{Key: "nModified", Value: 1})
		mt.AddMockResponses(success, success, success, success, success, success, success)
		err := datasetversion.WithGraphChange(mt.Context(), "feed", datasetversion.GraphTransfers, nil, func() error {
			return PublishTransfers(mt.Context(), nil, datasets.DataSet{Identifier: "feed"}, &ctdf.DataSourceReference{DatasetID: "feed"}, false)
		})
		if err != nil {
			mt.Fatal(err)
		}
		events := mt.GetAllStartedEvents()
		if len(events) != 7 || events[2].CommandName != "update" || events[3].CommandName != "delete" || events[4].CommandName != "update" {
			mt.Fatalf("unexpected reconciliation commands %v", events)
		}
		filter := events[3].Command.Lookup("deletes", "0", "q").Document()
		if filter.Lookup("datasource.datasetid").StringValue() != "feed" || filter.Lookup("modificationdatetime").Type != 0 {
			mt.Fatalf("expected all previous feed transfers to be removed, got %s", filter)
		}
	})
	mt.Run("skip cleanup preserves previous rules", func(mt *mtest.T) {
		previous := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = previous })
		needed, err := NeedsTransferPublication(mt.Context(), "feed", nil, true, false)
		if err != nil || needed {
			mt.Fatal(err)
		}
		if events := mt.GetAllStartedEvents(); len(events) != 0 {
			mt.Fatalf("unexpected writes for skipped cleanup: %v", events)
		}
	})
	mt.Run("empty feed needs no marker", func(mt *mtest.T) {
		previous := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = previous })
		mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+".stop_transfers", mtest.FirstBatch))
		needed, err := NeedsTransferPublication(mt.Context(), "feed", nil, false, false)
		if err != nil || needed {
			mt.Fatalf("needed=%t err=%v", needed, err)
		}
	})
}
