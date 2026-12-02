package stopservices

import (
	"context"
	"errors"
	"os"
	"reflect"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// This test executes the aggregation and publication protocol against MongoDB.
// It never uses the application's connection settings or an existing database.
func TestMongoStaticDatasetContributions(t *testing.T) {
	uri := os.Getenv("TRAVIGO_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("set TRAVIGO_TEST_MONGODB_URI to run isolated MongoDB integration tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	db := client.Database("travigo_stopservices_test_" + primitive.NewObjectID().Hex())
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		if err := db.Drop(cleanupCtx); err != nil {
			t.Errorf("drop isolated test database: %v", err)
		}
		_ = client.Disconnect(cleanupCtx)
	})
	if err := EnsureSchema(ctx, db); err != nil {
		t.Fatal(err)
	}
	state := db.Collection(StateCollectionName)
	stateFilter := bson.M{"_id": stateDocumentID}
	// An unexpired lease left by an older binary and a failed MongoDB connection
	// must not block either the initial build or a subsequent refresh.
	if _, err := state.UpdateOne(ctx, stateFilter, bson.M{"$set": bson.M{
		"lease": bson.M{"token": "previous-builder", "expiresAt": time.Now().Add(time.Hour)},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := BatchForStops(ctx, db, []string{"shared"}); !errors.Is(err, ErrUnbuilt) {
		t.Fatalf("initial coverage: got %v, want ErrUnbuilt", err)
	}
	journey := func(dataset, service, from, to string) bson.M {
		return bson.M{
			"datasource":          bson.M{"datasetid": dataset},
			"serviceref":          service,
			"originstoprefs":      bson.A{from},
			"destinationstoprefs": bson.A{to},
			"calls": bson.A{
				bson.M{"stopref": from, "start": true, "departure": time.Date(2000, 1, 1, 9, 0, 0, 0, time.UTC), "outgoing": bson.M{}},
				bson.M{"stopref": to, "end": true, "arrival": time.Date(2000, 1, 1, 9, 10, 0, 0, time.UTC)},
			},
		}
	}
	_, err = db.Collection("journeys").InsertMany(ctx, []any{
		journey("feed-a", "shared-service", "shared", "terminal"),
		journey("feed-a", "shared-service", "shared", "terminal"),
		journey("feed-a", "a-only", "shared", "a-stop"),
		journey("feed-b", "shared-service", "shared", "terminal"),
		journey("feed-b", "b-only", "shared", "b-stop"),
		journey("gb-networkrail-vstp", "dynamic-vstp", "shared", "terminal"),
		journey("gb-nationalrail-darwin-amendment", "dynamic-darwin", "shared", "terminal"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if count, err := BuildPending(ctx, db); err != nil || count != 2 {
		t.Fatalf("initial pending build: got dataset count=%d err=%v, want 2 datasets", count, err)
	}
	assertRefs := func(want map[string][]string) {
		t.Helper()
		refs := make([]string, 0, len(want))
		for ref := range want {
			refs = append(refs, ref)
		}
		got, err := BatchForStops(ctx, db, refs)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("stop services: got %#v, want %#v", got, want)
		}
	}
	assertRefs(map[string][]string{
		"shared":   {"a-only", "b-only", "shared-service"},
		"terminal": {"shared-service"},
		"empty":    {},
	})

	// Model old rows from an expired retirement, a recent retirement of an
	// older generation, and a failed build that left no retirement metadata.
	now := time.Now().UTC()
	old := now.Add(-2 * GenerationGrace)
	refs := db.Collection(RefsCollectionName)
	for _, generation := range []string{"expired", "recent", "orphan"} {
		if _, err := refs.InsertOne(ctx, bson.M{
			"dataset": "feed-a", "generation": generation,
			"stopref": "cleanup-stop", "serviceref": "cleanup-service", "createdAt": old,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := state.UpdateOne(ctx, stateFilter, bson.M{"$set": bson.M{
		"retired": []retiredGeneration{
			{Dataset: "feed-a", Generation: "expired", RetiredAt: old},
			{Dataset: "feed-a", Generation: "recent", RetiredAt: now},
		},
	}}); err != nil {
		t.Fatal(err)
	}
	assertCleanupRows := func(want int64, generations ...string) {
		t.Helper()
		got, err := refs.CountDocuments(ctx, bson.M{"stopref": "cleanup-stop", "generation": bson.M{"$in": generations}})
		if err != nil || got != want {
			t.Fatalf("cleanup rows for %v: got %d, err=%v, want %d", generations, got, err, want)
		}
	}
	markDirty, err := BeginSourceWrite(ctx, db, "feed-a", "feed-b")
	if err != nil {
		t.Fatal(err)
	}
	if err := markDirty(ctx); err != nil {
		t.Fatal(err)
	}
	if count, err := BuildPending(ctx, db); err != nil || count != 2 {
		t.Fatalf("multi-dataset refresh: got dataset count=%d err=%v, want 2 datasets", count, err)
	}
	assertCleanupRows(0, "expired")
	assertCleanupRows(2, "recent", "orphan")
	if _, err := state.UpdateOne(ctx, stateFilter, bson.M{"$set": bson.M{
		"lastOrphanSweepAt": now.Add(-orphanSweepInterval),
	}}); err != nil {
		t.Fatal(err)
	}
	if count, err := BuildPending(ctx, db); err != nil || count != 0 {
		t.Fatalf("orphan sweep with no dirty datasets: got count=%d err=%v, want 0 datasets", count, err)
	}
	assertCleanupRows(0, "orphan")
	assertCleanupRows(1, "recent")
	assertRefs(map[string][]string{"shared": {"a-only", "b-only", "shared-service"}})

	finish, err := BeginSourceWrite(ctx, db, "feed-a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Collection("journeys").DeleteMany(ctx, bson.M{"datasource.datasetid": "feed-a"}); err != nil {
		t.Fatal(err)
	}
	// A writer in progress must not replace the last completed contribution.
	if err := BuildDataset(ctx, db, "feed-a"); !errors.Is(err, ErrSourceBusy) {
		t.Fatalf("build during publication: got %v, want ErrSourceBusy", err)
	}
	assertRefs(map[string][]string{"shared": {"a-only", "b-only", "shared-service"}})
	if err := finish(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := BuildPending(ctx, db); err != nil {
		t.Fatal(err)
	}
	// Removing one feed must retain services contributed by the other feed.
	assertRefs(map[string][]string{
		"shared":   {"b-only", "shared-service"},
		"terminal": {"shared-service"},
		"a-stop":   {},
	})
	if count, err := BuildPending(ctx, db); err != nil || count != 0 {
		t.Fatalf("unchanged refresh: got count=%d err=%v", count, err)
	}

	// Simulate a retirement retry after the previous process deleted journeys
	// and exited without finishing its writer marker.
	if _, err := BeginSourceWrite(ctx, db, "feed-b"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Collection("journeys").DeleteMany(ctx, bson.M{"datasource.datasetid": "feed-b"}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := RetireDatasets(ctx, db, []string{"feed-b"}); err != nil {
			t.Fatal(err)
		}
	}
	assertRefs(map[string][]string{"shared": {}, "b-stop": {}})
	if err := Build(ctx, db); err != nil {
		t.Fatalf("retired writer still blocks full refresh: %v", err)
	}
}
