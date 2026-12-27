package datalinker

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func TestLinkerStagedBatches(t *testing.T) {
	uri := os.Getenv("TRAVIGO_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("set TRAVIGO_TEST_MONGODB_URI to run MongoDB integration tests")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	db := client.Database("travigo_merge_" + primitive.NewObjectID().Hex())
	defer func() {
		if err := db.Drop(ctx); err != nil {
			t.Error(err)
		}
		client.Disconnect(ctx)
	}()
	t.Run("duplicate discovery", func(t *testing.T) { testDuplicateDiscovery(t, db) })
	t.Run("manual merge", func(t *testing.T) { testManualStopMerge(t, db) })
	t.Run("boarding ownership", func(t *testing.T) { testBoardingOwnership(t, db) })
	t.Run("refresh and retirement", func(t *testing.T) { testStopPublication(t, db) })
	t.Run("historical source sets", func(t *testing.T) { testHistoricalSourceSets(t, db) })
	t.Run("inactive merged stop", func(t *testing.T) { testInactiveMerge(t, db) })
	seed := func(name string, records []any) (*mongo.Collection, *mongo.Collection) {
		raw, stage := db.Collection(name+"_raw"), db.Collection(name+"_staging")
		for _, c := range []*mongo.Collection{raw, stage} {
			if _, err := c.InsertMany(ctx, records); err != nil {
				t.Fatal(err)
			}
		}
		return raw, stage
	}
	// Cross both the 1,000 identifier read limit and 1,000 operation write limit.
	const pairs = 340
	var stops []any
	for i := range pairs {
		for j := range 2 {
			stops = append(stops, ctdf.Stop{
				PrimaryIdentifier: fmt.Sprintf("stop-%d-%d", i, j),
				OtherIdentifiers:  []string{fmt.Sprintf("gb-atco-%d", i)},
				DataSource:        &ctdf.DataSourceReference{DatasetID: "fixture"},
				CreationDateTime:  time.Unix(int64(100-j), 0),
				PrimaryName:       fmt.Sprintf("name-%d", j),
			})
		}
	}
	raw, stage := seed("stops", stops)
	if err := NewLinker[*ctdf.Stop]("stop", stopLinkPipeline()).mergeStaged(ctx, raw, stage); err != nil {
		t.Fatal(err)
	}
	if n, err := stage.CountDocuments(ctx, bson.M{}); err != nil || n != pairs {
		t.Fatalf("staged stops=%d err=%v", n, err)
	}
	if n, err := stage.CountDocuments(ctx, bson.M{"primaryidentifier": bson.M{"$regex": "^tmr-stop-"}, "primaryname": "name-1"}); err != nil || n != pairs {
		t.Fatalf("oldest stops=%d err=%v", n, err)
	}
	var services []any
	for _, id := range []string{"a", "b"} {
		services = append(services, ctdf.Service{PrimaryIdentifier: id, OtherIdentifiers: []string{"alias-" + id}, ServiceName: "42", OperatorRef: "operator", BrandColour: "#123456"})
	}
	raw, stage = seed("services", services)
	if err := NewLinker[*ctdf.Service]("service", serviceLinkPipeline()).mergeStaged(ctx, raw, stage); err != nil {
		t.Fatal(err)
	}
	var service ctdf.Service
	if err := stage.FindOne(ctx, bson.M{"primaryidentifier": bson.M{"$regex": "^tmr-service-"}}).Decode(&service); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b", "alias-a", "alias-b", service.PrimaryIdentifier} {
		if !slices.Contains(service.OtherIdentifiers, id) {
			t.Fatalf("missing %s in %v", id, service.OtherIdentifiers)
		}
	}
}
