package datalinker

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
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
	require.NoError(t, err)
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
	require.NoError(t, err)
	defer fixture.Close()
	var doc transxchange.TransXChange
	require.NoError(t, doc.ParseFile(fixture))
	stops := db.Collection("stops_raw")
	const id = "gb-atco-9990TEST0001"
	prior := ctdf.Stop{
		PrimaryIdentifier: id,
		PrimaryName:       "Existing Square",
		DataSource:        &ctdf.DataSourceReference{DatasetID: "naptan"},
		Accessibility:     &ctdf.AccessibilityProfile{WheelchairAccess: "yes", EscalatorFreeAccess: "partial", AssistanceAvailable: "yes", AssistanceAvailabilityCondition: "Available if booked"},
	}
	_, err = stops.InsertOne(ctx, prior)
	require.NoError(t, err)

	// An assessment isn't a stop. The other source may not have arrived yet.
	doc.StopPoints = append(doc.StopPoints, &transxchange.StopPoint{
		AtcoCode: "9990MISSING", StopAccessibility: &transxchange.StopAccessibility{WheelchairAccess: "true"},
	})
	importDoc := func(snapshot string) {
		t.Helper()
		_, err := doc.Import(dataset, &ctdf.DataSourceReference{DatasetID: dataset.Identifier, Timestamp: snapshot})
		require.NoError(t, err)
	}
	stage := db.Collection("stops_staging")
	link := func() *ctdf.AccessibilityProfile {
		t.Helper()
		require.NoError(t, copyCollection(stops.Name(), stage.Name()))
		linker := NewLinker[*ctdf.Stop]("stop", stopLinkPipeline())
		require.NoError(t, linker.mergeStaged(ctx, stops, stage))
		n, err := stage.CountDocuments(ctx, bson.M{})
		require.NoError(t, err)
		require.Equal(t, int64(1), n)

		var result ctdf.Stop
		require.NoError(t, stage.FindOne(ctx, bson.M{}).Decode(&result))
		require.Equal(t, prior.PrimaryName, result.PrimaryName)
		require.NotNil(t, result.DataSource)
		require.Equal(t, prior.DataSource.DatasetID, result.DataSource.DatasetID)
		require.NotNil(t, result.Accessibility)
		return result.Accessibility
	}

	importDoc("first")
	profile := link()
	require.Equal(t, ctdf.AccessibilityStatusNo, profile.WheelchairAccess)
	require.Equal(t, prior.Accessibility.EscalatorFreeAccess, profile.EscalatorFreeAccess)
	require.Equal(t, ctdf.AccessibilityStatusYes, profile.StepFreeAccess)
	require.NotNil(t, profile.NumberOfSteps)
	require.Zero(t, *profile.NumberOfSteps)
	require.Len(t, profile.AssistanceTimes, 2)
	require.Equal(t, ctdf.AccessibilityStatusPartial, profile.AssistanceAvailable)

	// An additional file in this snapshot only replaces the fields it supplies.
	doc.StopPoints = []*transxchange.StopPoint{{AtcoCode: " 9990TEST0001 ", StopAccessibility: &transxchange.StopAccessibility{
		AssistanceAvailability: "none", Note: "$literal text",
	}}}
	importDoc("first")
	profile = link()
	require.Equal(t, ctdf.AccessibilityStatusNo, profile.WheelchairAccess)
	require.Equal(t, ctdf.AccessibilityStatusNo, profile.AssistanceAvailable)
	require.Empty(t, profile.AssistanceAvailabilityCondition)
	require.Equal(t, "$literal text", profile.Note)

	// A new snapshot can withdraw earlier overrides without losing the
	// original NaPTAN assessment. A linked stop still resolves by raw ATCO.
	doc.StopPoints[0].StopAccessibility = &transxchange.StopAccessibility{StepFreeAccess: "false"}
	importDoc("next")
	_, err = stops.InsertOne(ctx, ctdf.Stop{PrimaryIdentifier: "other", OtherIdentifiers: []string{id}, DataSource: &ctdf.DataSourceReference{DatasetID: "other"}})
	require.NoError(t, err)
	profile = link()
	require.Equal(t, prior.Accessibility.WheelchairAccess, profile.WheelchairAccess)
	require.Equal(t, ctdf.AccessibilityStatusNo, profile.StepFreeAccess)
	require.Empty(t, profile.Note)
	require.Empty(t, profile.AssistanceTimes)
	require.Equal(t, prior.Accessibility.AssistanceAvailabilityCondition, profile.AssistanceAvailabilityCondition)
}
