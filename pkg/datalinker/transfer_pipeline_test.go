package datalinker

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/datasetversion"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

// These tests exercise the production incremental pipeline through its normal
// Mongo read path. A seeded checkpoint makes the cases incremental, rather
// than testing helper predicates in isolation.
func TestBuildIncrementalTransfersNoopAndStaleServices(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("unchanged inputs do not write", func(mt *mtest.T) {
		withTransferMockDatabase(mt, func(db *mongo.Database) {
			config := StopTransferBuildConfig{MaxDistanceMetres: 100, MinChangeSeconds: 60, WalkSpeedMetresPerSec: 1.3, BatchSize: 100, MaxNearbyTransfersPerStop: 1, SameStopGroupMultiplier: 1}.withDefaults()
			checkpoint := transferBuildCheckpoint{Rules: transferRules(config), Linked: "r1", ServiceRevision: 7}
			mt.AddMockResponses(
				findOneResponse(mt, "dataset_versions", checkpoint),
				findOneResponse(mt, "dataset_versions", bson.M{"dataset": datasetversion.StopTransfersDataset, "lastmodified": time.Now()}),
				findOneResponse(mt, "linked_stop_change_state", bson.M{"_id": linkedStopChangeStateID, "revision": "r1", "building": false, "livetoken": "live-1"}),
				findOneResponse(mt, "stops", bson.M{"_linkerpublicationtoken": "live-1"}),
				findOneResponse(mt, "stop_service_state", currentServiceState(7)),
				mtest.CreateCursorResponse(0, mt.DB.Name()+"."+transferDirtyCollection, mtest.FirstBatch),
			)
			lease := &transferBuildLease{db: db, token: "test-token"}
			if err := buildIncrementalTransfers(context.Background(), lease, config, nil); err != nil {
				mt.Fatalf("buildIncrementalTransfers: %v", err)
			}
			assertNoPipelineWrites(mt)
		})
	})
	mt.Run("stale service view defers checkpoint", func(mt *mtest.T) {
		withTransferMockDatabase(mt, func(db *mongo.Database) {
			config := StopTransferBuildConfig{MaxDistanceMetres: 100, MinChangeSeconds: 60, WalkSpeedMetresPerSec: 1.3, BatchSize: 100, MaxNearbyTransfersPerStop: 1, SameStopGroupMultiplier: 1}.withDefaults()
			checkpoint := transferBuildCheckpoint{Rules: transferRules(config), Linked: "r1", ServiceRevision: 7}
			mt.AddMockResponses(
				findOneResponse(mt, "dataset_versions", checkpoint),
				findOneResponse(mt, "dataset_versions", bson.M{"dataset": datasetversion.StopTransfersDataset, "lastmodified": time.Now()}),
				findOneResponse(mt, "linked_stop_change_state", bson.M{"_id": linkedStopChangeStateID, "revision": "r1", "building": false, "livetoken": "live-1"}),
				findOneResponse(mt, "stops", bson.M{"_linkerpublicationtoken": "live-1"}),
				findOneResponse(mt, "stop_service_state", bson.M{"_id": "static", "initialized": true, "eventRevision": int64(8), "fullRevision": int64(8), "fullPublishedRevision": int64(7), "fullActiveWriters": int64(0), "sources": bson.M{}}),
			)
			lease := &transferBuildLease{db: db, token: "test-token"}
			if err := buildIncrementalTransfers(context.Background(), lease, config, nil); err == nil {
				mt.Fatal("stale service view must not report successful publication")
			}
			assertNoPipelineWrites(mt)
		})
	})
}

func withTransferMockDatabase(mt *mtest.T, run func(*mongo.Database)) {
	previous := database.Instance
	database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
	defer func() { database.Instance = previous }()
	run(mt.DB)
}

func findOneResponse(mt *mtest.T, collection string, doc interface{}) bson.D {
	encoded, err := bson.Marshal(doc)
	if err != nil {
		mt.Fatal(err)
	}
	var document bson.D
	if err := bson.Unmarshal(encoded, &document); err != nil {
		mt.Fatal(err)
	}
	return mtest.CreateCursorResponse(0, mt.DB.Name()+"."+collection, mtest.FirstBatch, document)
}

func currentServiceState(revision int64) bson.M {
	return bson.M{"_id": "static", "initialized": true, "eventRevision": revision, "fullRevision": revision, "fullPublishedRevision": revision, "fullActiveWriters": int64(0), "sources": bson.M{}, "retired": bson.A{}}
}

func assertNoPipelineWrites(mt *mtest.T) {
	mt.Helper()
	for _, event := range mt.GetAllStartedEvents() {
		switch event.CommandName {
		case "insert", "update", "delete", "findAndModify", "bulkWrite":
			mt.Fatalf("no-op/deferred build issued Mongo write command %q: %s", event.CommandName, event.Command)
		}
	}
}

func TestChangedRepairOrigins(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("added, removed and unchanged", func(mt *mtest.T) {
		stage, old := mt.DB.Collection("stage"), mt.DB.Collection("previous")
		row := func(id string, tile string) bson.D {
			return bson.D{{Key: "_id", Value: id}, {Key: "repairtile", Value: tile}}
		}
		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, "db.stage", mtest.FirstBatch, row("added", "tile"), row("same", "tile")),
			mtest.CreateCursorResponse(0, "db.previous", mtest.FirstBatch, row("removed", ""), row("same", "")),
			mtest.CreateCursorResponse(0, "db.previous", mtest.FirstBatch),
			mtest.CreateCursorResponse(0, "db.stage", mtest.FirstBatch),
			mtest.CreateSuccessResponse(), mtest.CreateSuccessResponse(),
		)
		err := changedRepairOrigins(t.Context(), stage, old, func(seeds, fresh []transferSnapshot, removed []string) error {
			if len(fresh) != 1 || fresh[0].ID != "added" || !slices.Equal(removed, []string{"removed"}) {
				mt.Fatalf("unexpected changes %v %v", fresh, removed)
			}
			return markRepairOrigins(t.Context(), stage, seeds, 100)
		})
		if err != nil {
			mt.Fatal(err)
		}
		events := mt.GetAllStartedEvents()
		for i, field := range []string{"_id", "platforms"} {
			var ids []string
			update := events[4+i].Command.Lookup("updates", "0").Document()
			if err := update.Lookup("q", field, "$in").Unmarshal(&ids); err != nil {
				mt.Fatal(err)
			}
			slices.Sort(ids)
			if !slices.Equal(ids, []string{"added", "removed"}) || !update.Lookup("u", "$set", "affected").Boolean() {
				mt.Fatalf("unexpected %s update %v", field, update)
			}
		}
	})
	mt.Run("large removals stay bounded", func(mt *mtest.T) {
		rows := make([]bson.D, transferRepairMaxCandidates+1)
		for i := range rows {
			rows[i] = bson.D{{Key: "_id", Value: fmt.Sprintf("%06d", i)}}
		}
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "db.stage", mtest.FirstBatch))
		for batch := range slices.Chunk(rows, transferRepairStageBatch) {
			mt.AddMockResponses(mtest.CreateCursorResponse(0, "db.previous", mtest.FirstBatch, batch...))
		}
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "db.previous", mtest.FirstBatch))
		total := 0
		err := changedRepairOrigins(t.Context(), mt.DB.Collection("stage"), mt.DB.Collection("previous"), func(seeds, fresh []transferSnapshot, removed []string) error {
			if len(seeds) > transferRepairOriginBatch || len(removed) != len(seeds) || len(fresh) != 0 {
				mt.Fatal("unexpected removal batch")
			}
			total += len(removed)
			return nil
		})
		events := mt.GetAllStartedEvents()
		if !events[1].Command.Lookup("singleBatch").Boolean() || events[2].Command.Lookup("filter", "_id", "$gt").StringValue() != rows[transferRepairStageBatch-1][0].Value {
			mt.Fatal("expected single-batch paging after the last ID")
		}
		if err != nil || total != len(rows) {
			mt.Fatalf("removed %d: %v", total, err)
		}
	})
}

func TestTransferStoredEdgeLimitBeforeWrite(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("oversized", func(mt *mtest.T) {
		defer setupTransferWriterMock(mt)()
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "db.stop_transfers", mtest.FirstBatch, bson.D{{Key: "fromstopref", Value: "A"}, {Key: "tostopref", Value: strings.Repeat("x", transferRepairQueryBytes)}}))
		if _, _, _, err := reconcileTransferEdges(t.Context(), []string{"A"}, nil, StopTransferBuildConfig{}); err != errTransferRepairLimit {
			mt.Fatalf("unexpected error %v", err)
		}
		assertNoPipelineWrites(mt)
	})
}

func TestTransferPlanWithoutDirtyOrigins(t *testing.T) {
	_, affected, err := planTransferOrigins(t.Context(), StopTransferBuildConfig{}.withDefaults(), nil, map[string]transferSnapshot{"new": {ID: "new"}}, map[string]bool{"new": true}, nil, true, false, false)
	if err != nil || !affected["new"] {
		t.Fatalf("affected origins %v, %v", affected, err)
	}
}

func TestRepairMarksIncomingWalkAcrossTileBoundary(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("moved stop affects both neighbourhoods", func(mt *mtest.T) {
		before := transferSnapshot{ID: "moved", Latitude: 89.4, Longitude: -0.41892383706971376, HasService: true}
		after := transferSnapshot{ID: "moved", Latitude: 51, Longitude: 1, HasService: true}
		origin := transferSnapshot{Latitude: 89.40003362222788, Longitude: 0.010004005922029519, HasService: true}
		if squaredStopDistanceMetres(origin.stop(0), before.stop(1)) > 500*500 {
			mt.Fatal("fixture outside walking radius")
		}
		mt.AddMockResponses(findOneResponse(mt, "stage", after), findOneResponse(mt, "previous", before),
			mtest.CreateCursorResponse(0, "db.previous", mtest.FirstBatch), mtest.CreateCursorResponse(0, "db.stage", mtest.FirstBatch))
		var tiles []string
		err := changedRepairOrigins(t.Context(), mt.DB.Collection("stage"), mt.DB.Collection("previous"), func(seeds, fresh []transferSnapshot, removed []string) error {
			if len(fresh) != 1 || fresh[0].Latitude != after.Latitude || len(removed) != 0 {
				mt.Fatal("expected a single move")
			}
			return visitTransferNeighborhood(seeds, 500, true, func(filter bson.M, hint string) error {
				if hint == "repairtile_service_id" {
					tiles = append(tiles, filter["repairtile"].(bson.M)["$in"].([]string)...)
				}
				return nil
			})
		})
		if err != nil {
			mt.Fatal(err)
		}
		for _, s := range []transferSnapshot{origin, after} {
			if !slices.Contains(tiles, transferRepairSnapshotTile(s.Latitude, s.Longitude)) {
				mt.Fatalf("missing tile for %+v", s)
			}
		}
	})
}
