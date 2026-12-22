package transxchange

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func TestRecordVersionUpdate(t *testing.T) {
	modified := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var v recordVersion
	v.ModificationDateTime = modified
	if !v.needsUpdate(modified, "") {
		t.Fatal("missing datasource must be repaired")
	}
	v.DataSource = &struct{ Timestamp string }{"current"}
	if v.needsUpdate(modified, "current") || v.needsUpdate(modified.Add(-time.Hour), "current") {
		t.Fatal("replacing current record")
	}
	if !v.needsUpdate(modified.Add(time.Hour), "current") || !v.needsUpdate(modified, "next") {
		t.Fatal("skipping new record")
	}
	v.ModificationDateTime = time.Date(0, 1, 1, 0, 0, 0, 0, time.UTC)
	if !v.needsUpdate(v.ModificationDateTime, "current") {
		t.Fatal("year zero must be repaired")
	}
}

func TestImportReleasesGeometryAndPreservesRetryDecisions(t *testing.T) {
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
	for i, stamp := range []string{"first", "first", "next"} {
		doc := TransXChange{
			CreationDateTime: "2026-01-01T00:00:00", ModificationDateTime: "2026-01-01T00:00:00",
			Operators: []*Operator{{ID: "o", NationalOperatorCode: "TEST"}},
			Routes:    []*Route{{ID: "r", RouteSectionRef: []string{"rs"}}},
			RouteSections: []*RouteSection{{ID: "rs", RouteLinks: []RouteLink{{ID: "link", Distance: 20, Track: []Location{
				{LocationInner: LocationInner{Longitude: 1, Latitude: 52}},
				{LocationInner: LocationInner{Longitude: 2, Latitude: 52}},
			}}}}},
			Services:               []*Service{{ServiceCode: "s", RegisteredOperatorRef: "o", Lines: []Line{{ID: "l"}}, JourneyPatterns: []*JourneyPattern{{ID: "p", RouteRef: "r", JourneyPatternSectionRefs: "ps"}}}},
			JourneyPatternSections: []*JourneyPatternSection{{ID: "ps", JourneyPatternTimingLinks: []JourneyPatternTimingLink{{RouteLinkRef: "link", RunTime: "PT5M", From: JourneyPatternTimingLinkPoint{StopPointRef: "a"}, To: JourneyPatternTimingLinkPoint{StopPointRef: "b"}}}}},
			VehicleJourneys:        []*VehicleJourney{{VehicleJourneyCode: "v", ServiceRef: "s", LineRef: "l", JourneyPatternRef: "p", DepartureTime: "12:00:00"}},
		}
		report, err := doc.Import(dataset, &ctdf.DataSourceReference{DatasetID: "test", Timestamp: stamp})
		if err != nil {
			t.Fatal(err)
		}
		want := 1
		if i == 1 {
			want = 0
		}
		if report.ImportedJourneys != want || report.ImportedServices != want {
			t.Fatalf("run %d: %+v", i, report)
		}
		if doc.RouteSections[0].RouteLinks[0].Track != nil {
			t.Fatal("retained XML track")
		}
	}
	var j ctdf.Journey
	if err := db.Collection(database.JourneysRawCollectionName).FindOne(ctx, bson.M{"datasource.timestamp": "next"}).Decode(&j); err != nil {
		t.Fatal(err)
	}
	if len(j.Calls) != 2 || j.Calls[0].Outgoing == nil || j.Calls[0].Outgoing.TrackRef != transXChangeTrackIdentifier("test", "link") || j.Calls[0].Outgoing.Distance != 20 {
		t.Fatalf("incorrect calls: %+v", j.Calls)
	}
	var track ctdf.JourneyTrack
	if err := db.Collection("journey_tracks").FindOne(ctx, bson.M{"primaryidentifier": j.Calls[0].Outgoing.TrackRef}).Decode(&track); err != nil || len(track.Track) != 2 {
		t.Fatalf("track=%v err=%v", track, err)
	}
}
