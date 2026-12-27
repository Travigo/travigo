package manager

import (
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/dataimporter/formats/gtfs"
	"go.mongodb.org/mongo-driver/bson"
)

func TestGTFSOvernightCleanup(t *testing.T) {
	raw := integrationMongoDB(t).Collection(database.JourneysRawCollectionName)
	ctx := t.Context()
	old := ctdf.DataSourceReference{OriginalFormat: "gtfs-schedule", DatasetID: "tram", Timestamp: "old"}
	next := old
	next.Timestamp = "new"
	now := time.Date(2026, 12, 27, 0, 41, 0, 0, time.UTC)
	trip := ctdf.Journey{
		DataSource:        &old,
		DepartureTimezone: "Europe/Warsaw",
		Availability:      &ctdf.Availability{Match: []ctdf.AvailabilityRule{{Type: ctdf.AvailabilityMatchAll}}},
		Calls: []ctdf.JourneyCall{
			{Departure: time.Date(0, 1, 1, 23, 32, 0, 0, time.UTC)},
			{Arrival: time.Date(0, 1, 2, 0, 12, 0, 0, time.UTC), Departure: time.Date(0, 1, 2, 0, 13, 0, 0, time.UTC)},
			{Arrival: time.Date(0, 1, 2, 2, 26, 0, 0, time.UTC)},
		},
	}
	for _, id := range []string{"running", "replacement", "finished"} {
		j := trip
		j.PrimaryIdentifier = id
		switch id {
		case "replacement":
			j.DataSource = &next
		case "finished":
			j.Calls = j.Calls[:2]
		}
		if _, err := raw.InsertOne(ctx, j); err != nil {
			t.Fatal(err)
		}
	}
	if err := gtfs.RetainOvernightJourneys(ctx, &next, now); err != nil {
		t.Fatal(err)
	}
	if err := cleanupOldRecords(raw.Name(), &next); err != nil {
		t.Fatal(err)
	}
	if count, err := raw.CountDocuments(ctx, bson.M{}); err != nil || count != 2 {
		t.Fatalf("remaining journeys %d, error %v", count, err)
	}
	for _, id := range []string{"running", "replacement"} {
		var got ctdf.Journey
		if err := raw.FindOne(ctx, bson.M{"primaryidentifier": id}).Decode(&got); err != nil {
			t.Fatal(err)
		}
		if id == "replacement" {
			if !got.Expiry.IsZero() || !got.Availability.MatchDate(now) {
				t.Fatal("changed replacement timetable")
			}
			continue
		}
		if len(got.Calls) != 3 || got.DataSource.Timestamp != next.Timestamp {
			t.Fatal("lost original calls or failed to publish under the new timestamp")
		}
		wantExpiry := time.Date(2026, 12, 27, 2, 26, 0, 0, time.UTC)
		if !got.Expiry.Equal(wantExpiry) || got.Availability.MatchDate(now) || !got.Availability.MatchDate(now.AddDate(0, 0, -1)) {
			t.Fatalf("retained expiry %v, availability %+v", got.Expiry, got.Availability)
		}
	}
}
