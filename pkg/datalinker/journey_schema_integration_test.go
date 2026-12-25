package datalinker

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/datasetversion"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/event"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func TestJourneyPublicationRejectsInlineGeometry(t *testing.T) {
	uri := os.Getenv("TRAVIGO_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("set TRAVIGO_TEST_MONGODB_URI to run isolated MongoDB integration tests")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// Hold the invalid merge until its sibling is in flight. Otherwise a fast
	// validation failure could legitimately prevent the other worker starting.
	started := make(chan struct{})
	signal := sync.OnceFunc(func() { close(started) })
	monitor := &event.CommandMonitor{Started: func(ctx context.Context, e *event.CommandStartedEvent) {
		if name, _ := e.Command.Lookup("aggregate").StringValueOK(); name != "retry_source" {
			return
		}
		id, _ := e.Command.Lookup("pipeline", "0", "$match", "datasource.datasetid").StringValueOK()
		switch id {
		case "ok":
			signal()
		case "reject":
			select {
			case <-started:
			case <-ctx.Done():
			}
		}
	}}
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri).SetMonitor(monitor))
	if err != nil {
		t.Fatal(err)
	}
	db := client.Database("travigo_journey_test_" + primitive.NewObjectID().Hex())
	previous := database.Instance
	database.Instance = &database.MongoInstance{Client: client, Database: db}
	t.Cleanup(func() {
		database.Instance = previous
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		if err := db.Drop(cleanupCtx); err != nil {
			t.Errorf("drop isolated test database: %v", err)
		}
		_ = client.Disconnect(cleanupCtx)
	})

	for _, name := range []string{database.JourneysRawCollectionName, database.JourneysStagingCollectionName, database.JourneysCollectionName} {
		if err := database.EnsureJourneyCollection(ctx, name); err != nil {
			t.Fatal(err)
		}
	}
	raw := db.Collection(database.JourneysRawCollectionName)
	live := db.Collection(database.JourneysCollectionName)
	journey := &ctdf.Journey{
		PrimaryIdentifier: "one", ServiceRef: "service",
		TrackRef: "route-track",
		Calls:    ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{OriginStopRef: "from", DestinationStopRef: "to", TrackRef: "leg-track"}),
	}
	journey.RefreshStopRefs()
	if err := journey.ValidatePath(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Collection("journey_tracks").InsertMany(ctx, []any{
		ctdf.JourneyTrack{PrimaryIdentifier: "route-track", Track: []ctdf.Location{{Coordinates: []float64{0, 51}}, {Coordinates: []float64{1, 51}}}},
		ctdf.JourneyTrack{PrimaryIdentifier: "leg-track", Track: []ctdf.Location{{Coordinates: []float64{0, 51}}, {Coordinates: []float64{1, 51}}}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.InsertOne(ctx, journey); err != nil {
		t.Fatal(err)
	}

	invalid := bson.M{"calls": bson.A{bson.M{"stopref": "from", "outgoing": bson.M{"track": bson.A{1, 2}}}}}
	assertValidationError := func(err error) {
		t.Helper()
		var serverErr mongo.ServerError
		if !errors.As(err, &serverErr) || !serverErr.HasErrorCode(121) {
			t.Fatalf("expected document validation error, got %v", err)
		}
	}
	for _, name := range []string{database.JourneysRawCollectionName, database.JourneysStagingCollectionName, database.JourneysCollectionName} {
		collection := db.Collection(name)
		_, err := collection.InsertOne(ctx, invalid)
		assertValidationError(err)
		_, err = collection.InsertOne(ctx, bson.M{"calls": bson.A{}, "track": bson.A{}})
		assertValidationError(err)
		_, err = collection.InsertOne(ctx, bson.M{"path": bson.A{}})
		assertValidationError(err)
	}

	if err := NewPlainCopyLinker("journey").Run(PlainCopyConfig{}); err != nil {
		t.Fatal(err)
	}
	_, err = live.InsertOne(ctx, invalid)
	assertValidationError(err)

	var published ctdf.Journey
	if err := live.FindOne(ctx, bson.M{"originstoprefs": "from", "destinationstoprefs": "to"}).Decode(&published); err != nil {
		t.Fatal(err)
	}
	if stats := published.GetTracks(); stats.QueryError || stats.Hydrated != 2 {
		t.Fatalf("published tracks could not hydrate: %+v", stats)
	}

	// Publish distinct feeds together with separate stale rows and checkpoints.
	fixtures := []string{"first", "second", "third"}
	for _, id := range fixtures {
		journey.PrimaryIdentifier = id
		journey.DataSource = &ctdf.DataSourceReference{DatasetID: id, Timestamp: "one"}
		if _, err := raw.InsertOne(ctx, journey); err != nil {
			t.Fatal(err)
		}
		journey.DataSource.Timestamp = "old"
		if _, err := live.InsertOne(ctx, journey); err != nil {
			t.Fatal(err)
		}
		if err := datasetversion.Upsert(ctx, ctdf.DatasetVersion{Dataset: id, LastModified: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	if err := NewPlainCopyLinker("journey").Run(PlainCopyConfig{SkipStaging: true}); err != nil {
		t.Fatal(err)
	}
	for _, id := range fixtures {
		if err := live.FindOne(ctx, bson.M{"primaryidentifier": id, "datasource.timestamp": "one"}).Err(); err != nil {
			t.Fatal(err)
		}
	}
	if count, err := live.CountDocuments(ctx, bson.M{"datasource.timestamp": "old"}); err != nil || count != 0 {
		t.Fatalf("stale rows: %d, %v", count, err)
	}
	if pending, err := pendingJourneyDatasets(ctx, db.Collection("dataset_versions"), "linker-journeys"); err != nil || len(pending) != 0 {
		t.Fatalf("pending after publication: %v, %v", pending, err)
	}

	// Run a valid feed alongside one rejected by the live schema. Only the
	// rejected feed should remain quarantined and need a retry.
	retrySource := db.Collection("retry_source")
	for _, id := range []string{"ok", "reject"} {
		row := bson.M{"primaryidentifier": id, "datasource": bson.M{"datasetid": id, "timestamp": "one"}, "calls": bson.A{}}
		if id == "reject" {
			row["track"] = bson.A{1}
		}
		if _, err := retrySource.InsertOne(ctx, row); err != nil {
			t.Fatal(err)
		}
		if err := datasetversion.Upsert(ctx, ctdf.DatasetVersion{Dataset: id, LastModified: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	publish := func() error {
		return publishUpdatedDatasets(ctx, retrySource.Name(), live.Name(), "linker-journeys", 2)
	}
	assertValidationError(publish())
	versions := db.Collection("dataset_versions")
	pending, err := pendingJourneyDatasets(ctx, versions, "linker-journeys")
	if err != nil || len(pending) != 1 || pending[0].Dataset != "reject" {
		t.Fatalf("pending after concurrent failure: %v, %v", pending, err)
	}
	if err := versions.FindOne(ctx, bson.M{"dataset": "reject", string(datasetversion.GraphJourneys): bson.M{"$regex": "^failed:"}}).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := retrySource.UpdateOne(ctx, bson.M{"primaryidentifier": "reject"}, bson.M{"$unset": bson.M{"track": ""}}); err != nil {
		t.Fatal(err)
	}

	if err := publish(); err != nil {
		t.Fatal(err)
	}
	if pending, err := pendingJourneyDatasets(ctx, versions, "linker-journeys"); err != nil || len(pending) != 0 {
		t.Fatalf("pending after retry: %v, %v", pending, err)
	}
	if count, err := live.CountDocuments(ctx, bson.M{"primaryidentifier": bson.M{"$in": bson.A{"ok", "reject"}}}); err != nil || count != 2 {
		t.Fatalf("published %d rows, %v", count, err)
	}

	badSource := db.Collection("invalid_source")
	if _, err := badSource.InsertOne(ctx, invalid); err != nil {
		t.Fatal(err)
	}
	assertValidationError(copyCollection(badSource.Name(), live.Name()))
	cursor, err := badSource.Aggregate(ctx, incrementalMergePipeline(bson.M{}, live.Name()))
	if cursor != nil {
		defer cursor.Close(ctx)
	}
	assertValidationError(err)
}
