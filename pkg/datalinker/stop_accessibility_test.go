package datalinker

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"github.com/travigo/travigo/pkg/dataimporter/formats/transxchange"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func TestImportStopAccessibility(t *testing.T) {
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
	db := client.Database("travigo_txc_" + primitive.NewObjectID().Hex())
	previous := database.Instance
	database.Instance = &database.MongoInstance{Client: client, Database: db}
	defer func() {
		database.Instance = previous
		if err := db.Drop(ctx); err != nil {
			t.Error(err)
		}
		client.Disconnect(ctx)
	}()
	dataset := datasets.DataSet{Identifier: "test"}

	fixture, err := os.Open("../dataimporter/formats/transxchange/testdata/stop-accessibility-2.5.xml")
	if err != nil {
		t.Fatal(err)
	}
	defer fixture.Close()
	var doc transxchange.TransXChange
	if err := doc.ParseFile(fixture); err != nil {
		t.Fatal(err)
	}
	stops := db.Collection("stops_raw")
	const id = "gb-atco-9990TEST0001"
	prior := ctdf.Stop{
		PrimaryIdentifier: id,
		PrimaryName:       "Existing Square",
		DataSource:        &ctdf.DataSourceReference{DatasetID: "naptan"},
		Accessibility:     &ctdf.AccessibilityProfile{WheelchairAccess: "yes", EscalatorFreeAccess: "partial", AssistanceAvailable: "yes", AssistanceAvailabilityCondition: "Available if booked"},
	}
	if _, err := stops.InsertOne(ctx, prior); err != nil {
		t.Fatal(err)
	}

	// An assessment isn't a stop. The other source may not have arrived yet.
	doc.StopPoints = append(doc.StopPoints, &transxchange.StopPoint{
		AtcoCode: "9990MISSING", StopAccessibility: &transxchange.StopAccessibility{WheelchairAccess: "true"},
	})
	importDoc := func(snapshot string) {
		t.Helper()
		if _, err := doc.Import(dataset, &ctdf.DataSourceReference{DatasetID: dataset.Identifier, Timestamp: snapshot}); err != nil {
			t.Fatal(err)
		}
	}
	stage := db.Collection("stops_staging")
	link := func() *ctdf.AccessibilityProfile {
		t.Helper()
		if err := copyCollection(stops.Name(), stage.Name()); err != nil {
			t.Fatal(err)
		}
		if err := NewLinker[*ctdf.Stop]("stop", stopLinkPipeline()).mergeStaged(ctx, stops, stage); err != nil {
			t.Fatal(err)
		}
		if n, err := stage.CountDocuments(ctx, bson.M{}); err != nil || n != 1 {
			t.Fatalf("got %d stops: %v", n, err)
		}
		var result ctdf.Stop
		if err := stage.FindOne(ctx, bson.M{}).Decode(&result); err != nil {
			t.Fatal(err)
		}
		if result.PrimaryName != prior.PrimaryName || result.DataSource == nil || result.DataSource.DatasetID != "naptan" {
			t.Fatalf("stop ownership changed: %+v", result)
		}
		return result.Accessibility
	}

	importDoc("first")
	profile := link()
	if profile == nil || profile.WheelchairAccess != "no" || profile.EscalatorFreeAccess != "partial" || profile.StepFreeAccess != "yes" ||
		profile.NumberOfSteps == nil || *profile.NumberOfSteps != 0 || len(profile.AssistanceTimes) != 2 || profile.AssistanceAvailable != "partial" {
		t.Fatalf("expected TxC overrides and NaPTAN escalator status, got %+v", profile)
	}

	// An additional file in this snapshot only replaces the fields it supplies.
	doc.StopPoints = []*transxchange.StopPoint{{AtcoCode: " 9990TEST0001 ", StopAccessibility: &transxchange.StopAccessibility{
		AssistanceAvailability: "none", Note: "$literal text",
	}}}
	importDoc("first")
	profile = link()
	if profile == nil || profile.WheelchairAccess != "no" || profile.AssistanceAvailable != "no" || profile.AssistanceAvailabilityCondition != "" || profile.Note != "$literal text" {
		t.Fatalf("incorrect merge across archive members: %+v", profile)
	}

	// A new snapshot can withdraw earlier overrides without losing the
	// original NaPTAN assessment. A linked stop still resolves by raw ATCO.
	doc.StopPoints[0].StopAccessibility = &transxchange.StopAccessibility{StepFreeAccess: "false"}
	importDoc("next")
	if _, err := stops.InsertOne(ctx, ctdf.Stop{PrimaryIdentifier: "other", OtherIdentifiers: []string{id}, DataSource: &ctdf.DataSourceReference{DatasetID: "other"}}); err != nil {
		t.Fatal(err)
	}
	profile = link()
	if profile == nil || profile.WheelchairAccess != "yes" || profile.StepFreeAccess != "no" || profile.Note != "" || len(profile.AssistanceTimes) != 0 || profile.AssistanceAvailabilityCondition != "Available if booked" {
		t.Fatalf("stale or missing assessment after refresh: %+v", profile)
	}
}
