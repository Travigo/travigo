package datalinker

import (
	"strings"
	"testing"

	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestResetJourneyPublisher(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("retry affected datasets and clear the old lock", func(mt *mtest.T) {
		previous := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = previous })
		state := bson.D{{Key: "_id", Value: "static"}, {Key: "eventRevision", Value: int64(12)},
			{Key: "sources", Value: bson.M{"a": bson.M{"dataset": "feed-a", "activeWriters": int64(2)}}}}
		readState := func() bson.D {
			return mtest.CreateCursorResponse(0, mt.DB.Name()+".stop_service_state", mtest.FirstBatch, state)
		}
		success := mtest.CreateSuccessResponse(bson.E{Key: "n", Value: 1}, bson.E{Key: "nModified", Value: 1})
		mt.AddMockResponses(readState(), mtest.CreateCursorResponse(0, mt.DB.Name()+".dataset_versions", mtest.FirstBatch),
			success, success, readState(), success, success)
		if err := resetJourneyPublisher(mt.Context(), true); err != nil {
			mt.Fatal(err)
		}
		events := mt.GetAllStartedEvents()
		if len(events) != 7 {
			mt.Fatalf("expected seven commands, got %v", events)
		}
		mark := events[2].Command.Lookup("updates", "0").Document()
		if mark.Lookup("q", "dataset").StringValue() != "feed-a" ||
			mark.Lookup("u", "$set", "departuregraphjourneypending").StringValue() != "failed:recovered" {
			mt.Fatalf("dataset was not queued for retry: %s", mark)
		}
		reset := events[5].Command.Lookup("updates", "0").Document()
		if reset.Lookup("q", "eventRevision").Int64() != 12 || reset.Lookup("u", "$inc", "fullRevision").Type != 0 {
			mt.Fatalf("unexpected source reset: %s", reset)
		}
		if events[6].CommandName != "delete" || events[6].Command.Lookup("deletes", "0", "q", "_id").StringValue() != "journeys" {
			mt.Fatalf("expected only the journey lock to be cleared: %v", events[6])
		}
	})
	mt.Run("interrupted full publication requires a full republish", func(mt *mtest.T) {
		previous := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = previous })
		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, mt.DB.Name()+".stop_service_state", mtest.FirstBatch,
				bson.D{{Key: "_id", Value: "static"}, {Key: "fullActiveWriters", Value: int64(1)}}),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".dataset_versions", mtest.FirstBatch),
		)
		if err := resetJourneyPublisher(mt.Context(), true); err == nil || !strings.Contains(err.Error(), "full journey republish") {
			mt.Fatalf("expected full republish error, got %v", err)
		}
	})
	mt.Run("full graph marker blocks an incremental retry", func(mt *mtest.T) {
		previous := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = previous })
		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, mt.DB.Name()+".stop_service_state", mtest.FirstBatch, bson.D{{Key: "_id", Value: "static"}}),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".dataset_versions", mtest.FirstBatch,
				bson.D{{Key: "departuregraphjourneypending", Value: "active:old"}}),
		)
		if err := resetJourneyPublisher(mt.Context(), true); err == nil || !strings.Contains(err.Error(), "full journey republish") {
			mt.Fatalf("expected full republish error, got %v", err)
		}
	})
	mt.Run("untimed dataset leaves source counters in place", func(mt *mtest.T) {
		previous := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = previous })
		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, mt.DB.Name()+".stop_service_state", mtest.FirstBatch,
				bson.D{{Key: "_id", Value: "static"}, {Key: "sources", Value: bson.M{"a": bson.M{"dataset": "feed-a", "activeWriters": 1}}}}),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".dataset_versions", mtest.FirstBatch),
			mtest.CreateSuccessResponse(bson.E{Key: "n", Value: 0}, bson.E{Key: "nModified", Value: 0}),
		)
		if err := resetJourneyPublisher(mt.Context(), true); err == nil || !strings.Contains(err.Error(), "full journey republish") {
			mt.Fatalf("expected full republish error, got %v", err)
		}
		events := mt.GetAllStartedEvents()
		if len(events) != 3 || events[2].Command.Lookup("updates", "0", "q", "$or").Type == 0 {
			mt.Fatalf("expected timestamp check before any counter reset, got %v", events)
		}
	})
	mt.Run("full republish quarantines the graph before clearing writers", func(mt *mtest.T) {
		previous := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = previous })
		state := bson.D{{Key: "_id", Value: "static"}, {Key: "eventRevision", Value: int64(7)},
			{Key: "fullActiveWriters", Value: int64(1)}}
		readState := func() bson.D {
			return mtest.CreateCursorResponse(0, mt.DB.Name()+".stop_service_state", mtest.FirstBatch, state)
		}
		success := mtest.CreateSuccessResponse(bson.E{Key: "n", Value: 1}, bson.E{Key: "nModified", Value: 1})
		mt.AddMockResponses(readState(), success, success, readState(), success, success)
		if err := resetJourneyPublisher(mt.Context(), false); err != nil {
			mt.Fatal(err)
		}
		events := mt.GetAllStartedEvents()
		if len(events) != 6 || events[1].Command.Lookup("updates", "0", "u", "$set", "departuregraphjourneypending").StringValue() != "failed:recovered" ||
			events[4].Command.Lookup("updates", "0", "u", "$inc", "fullRevision").Int64() != 1 {
			mt.Fatalf("expected full graph quarantine before resetting writers, got %v", events)
		}
	})
}

func TestFullJourneyPublicationClearsScopedQuarantines(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("full replacement clears scoped markers", func(mt *mtest.T) {
		previous := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = previous })
		success := mtest.CreateSuccessResponse(bson.E{Key: "n", Value: 1}, bson.E{Key: "nModified", Value: 1})
		collections := func() bson.D {
			return mtest.CreateCursorResponse(0, mt.DB.Name()+".$cmd.listCollections", mtest.FirstBatch)
		}
		cursor := func(name string) bson.D {
			return mtest.CreateCursorResponse(0, mt.DB.Name()+"."+name, mtest.FirstBatch)
		}
		mt.AddMockResponses(
			collections(), success, // ensure live collection
			cursor("stop_service_state"), success, // reset old journey lock
			success,                                                 // quarantine full publication
			success, collections(), success, cursor("journeys_raw"), // stage the raw collection
			success, success, cursor("journeys_staging"), collections(), success, success, // replace live collection
			success, success, success, success, // drop staging, checkpoint, clear scoped markers, complete
			cursor("dataset_versions"), // pending GTFS cleanup
		)
		if err := NewPlainCopyLinker("journey").Run(PlainCopyConfig{}); err != nil {
			var commands []string
			for _, event := range mt.GetAllStartedEvents() {
				commands = append(commands, event.CommandName)
			}
			mt.Fatalf("full publication: %v, commands %v", err, commands)
		}
		var cleared bool
		for _, event := range mt.GetAllStartedEvents() {
			if event.CommandName != "update" {
				continue
			}
			update := event.Command.Lookup("updates", "0").Document()
			if _, err := update.LookupErr("u", "$unset", "departuregraphjourneypending"); err == nil &&
				update.Lookup("q", "dataset").Type == bson.TypeEmbeddedDocument {
				ids, err := update.Lookup("q", "dataset", "$nin").Array().Values()
				if err != nil || len(ids) != 2 || ids[0].StringValue() != "linker-journeys" || ids[1].StringValue() != "departure-graph-retirement" {
					mt.Fatalf("full cleanup must preserve the full and retirement markers: %s", update)
				}
				cleared = true
			}
		}
		if !cleared {
			mt.Fatal("full replacement did not clear scoped journey quarantines")
		}
	})
}
