package indexer

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/datasetversion"
	"github.com/travigo/travigo/pkg/stopservices"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"golang.org/x/sync/errgroup"
)

func TestRetirementInvalidatesOnlyDependentStopIndexes(t *testing.T) {
	uri := os.Getenv("TRAVIGO_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("set TRAVIGO_TEST_MONGODB_URI for MongoDB integration tests")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Disconnect(context.Background())
	db := client.Database("travigo_retirement_test_" + primitive.NewObjectID().Hex())
	defer db.Drop(context.Background())
	previous := database.Instance
	database.Instance = &database.MongoInstance{Client: client, Database: db}
	defer func() { database.Instance = previous }()
	insert := func(name string, rows ...any) {
		t.Helper()
		if _, err := db.Collection(name).InsertMany(ctx, rows); err != nil {
			t.Fatal(err)
		}
	}
	row := func(id, owner string, aliases ...string) bson.M {
		return bson.M{"primaryidentifier": id, "otheridentifiers": aliases, "datasource": bson.M{"datasetid": owner}}
	}
	insert(stopservices.StateCollectionName, bson.M{"_id": "static", "initialized": true})
	insert("services_raw", row("removed", "old"), row("unmerged", "old"))
	insert("services", row("merged", "retained", "removed", "survivor"), row("unmerged", "old"))
	insert(stopservices.RefsCollectionName,
		bson.M{"dataset": "old", "stopref": "platform", "serviceref": "unmerged"},
		bson.M{"dataset": "other", "stopref": "alias", "serviceref": "survivor"})
	insert(database.JourneysCollectionName, bson.M{"datasource": bson.M{"datasetid": "other"}, "serviceref": "survivor", "calls": bson.A{bson.M{"stopref": "alias"}}})
	insert("stops_raw", row("gone", "old"), row("remaining", "split"))
	station := row("station", "rail")
	station["platforms"] = bson.A{bson.M{"primaryidentifier": "platform"}}
	insert("stops", station, row("merged-stop", "old", "gone", "remaining"), row("bus-stop", "bus", "alias"), row("remote", "unrelated"))
	ids := []string{"old"}
	versions := db.Collection("dataset_versions")
	if RetiredStopIndexScope(ctx, ids) != nil {
		t.Fatal("scoped retirement with missing source versions")
	}
	now := time.Now().Truncate(time.Millisecond)
	insert("dataset_versions", bson.M{"dataset": "old", "lastmodified": now.Add(-time.Hour)},
		bson.M{"dataset": "linker-stops", "lastmodified": now}, bson.M{"dataset": "linker-services", "lastmodified": now})
	scope := RetiredStopIndexScope(ctx, ids)
	if !slices.Equal(scope, []string{"bus", "rail", "split"}) {
		t.Fatalf("scope %v", scope)
	}
	if err := RequestStopIndexRebuild(ctx, scope); err != nil {
		t.Fatal(err)
	}
	if RetiredStopIndexScope(ctx, ids) != nil {
		t.Fatal("narrowed an outstanding rebuild")
	}
	for _, id := range []string{"bus", "rail", "split", "unrelated"} {
		insert("dataset_versions", bson.M{"dataset": id, "indexedstopsversion": time.Now()})
	}
	for _, kind := range []string{"stop", "service", "journey"} {
		if err := datasetversion.Upsert(ctx, ctdf.DatasetVersion{Dataset: datasetversion.LinkerDataset(kind), LastModified: time.Now().Add(time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := invalidateRetiredStopIndexes(ctx, versions); err != nil {
		t.Fatal(err)
	}
	remaining, err := versions.Distinct(ctx, "dataset", bson.M{"indexedstopsversion": bson.M{"$exists": true}})
	if err != nil || len(remaining) != 1 || remaining[0] != "unrelated" {
		t.Fatalf("remaining %v, %v", remaining, err)
	}

	// The next import changes a raw ID and is cancelled before both linkers finish.
	if _, err := db.Collection("stops_raw").UpdateOne(ctx, bson.M{"primaryidentifier": "gone"}, bson.M{"$set": bson.M{"primaryidentifier": "replacement"}}); err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"old", "linker-stops"} {
		if err := datasetversion.Upsert(ctx, ctdf.DatasetVersion{Dataset: id, LastModified: now.Add(time.Duration(i+2) * time.Hour)}); err != nil {
			t.Fatal(err)
		}
		if RetiredStopIndexScope(ctx, ids) != nil {
			t.Fatalf("scoped retirement despite stale links after updating %s", id)
		}
	}

	var group errgroup.Group
	for _, id := range []string{"bus", "rail", "split"} {
		group.Go(func() error { return RequestStopIndexRebuild(ctx, []string{id}) })
	}
	if err := group.Wait(); err != nil {
		t.Fatal(err)
	}
	readScope := func() []string {
		t.Helper()
		var v struct {
			IDs   []string  `bson:"stopindexdatasets"`
			After time.Time `bson:"stopindexrebuildafter"`
		}
		if err := versions.FindOne(ctx, bson.M{"dataset": "linker-stops"}).Decode(&v); err != nil || v.After.IsZero() {
			t.Fatalf("missing request: %+v %v", v, err)
		}
		slices.Sort(v.IDs)
		return v.IDs
	}
	if got := readScope(); !slices.Equal(got, scope) {
		t.Fatalf("lost concurrent requests: %v", got)
	}
	if err := RequestStopIndexRebuild(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := RequestStopIndexRebuild(ctx, []string{"rail"}); err != nil {
		t.Fatal(err)
	}
	if got := readScope(); got != nil {
		t.Fatalf("narrowed full request to %v", got)
	}
}
