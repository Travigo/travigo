package manager

import (
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/dataimporter/formats/gtfs"
	"go.mongodb.org/mongo-driver/bson"
)

func TestGTFSOvernightCleanupBeforeMidnight(t *testing.T) {
	raw := integrationMongoDB(t).Collection(database.JourneysRawCollectionName)
	ctx := t.Context()
	old := ctdf.DataSourceReference{OriginalFormat: "gtfs-schedule", DatasetID: "tram", Timestamp: "old"}
	next := old
	next.Timestamp = "new"
	now := time.Date(2026, 12, 26, 22, 50, 0, 0, time.UTC) // 23:50 in Warsaw
	departure := time.Date(0, 1, 1, 23, 32, 0, 0, time.UTC)
	trip := ctdf.Journey{
		DataSource: &old, DepartureTimezone: "Europe/Warsaw", DepartureTime: departure,
		Availability: &ctdf.Availability{Match: []ctdf.AvailabilityRule{{Type: ctdf.AvailabilityDate, Value: "2026-12-26"}}},
		Calls: []ctdf.JourneyCall{
			{Departure: departure},
			{Arrival: time.Date(0, 1, 2, 0, 12, 0, 0, time.UTC), Departure: time.Date(0, 1, 2, 0, 13, 0, 0, time.UTC)},
			{Arrival: time.Date(0, 1, 2, 2, 26, 0, 0, time.UTC)},
		},
	}
	for _, id := range []string{"running", "future", "replacement"} {
		j := trip
		j.PrimaryIdentifier = id
		switch id {
		case "future":
			j.Calls = append([]ctdf.JourneyCall(nil), trip.Calls...)
			j.DepartureTime = departure.Add(23 * time.Minute)
			j.Calls[0].Departure = j.DepartureTime
		case "replacement":
			j.DataSource = &next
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
	var retained ctdf.Journey
	if err := raw.FindOne(ctx, bson.M{"primaryidentifier": "running"}).Decode(&retained); err != nil {
		t.Errorf("running trip lost during refresh: %v", err)
	} else if retained.DataSource.Timestamp != next.Timestamp || len(retained.Calls) != 3 || !retained.Expiry.Equal(time.Date(2026, 12, 27, 2, 26, 0, 0, time.UTC)) || !retained.Availability.MatchDate(now) || retained.Availability.MatchDate(now.AddDate(0, 0, 1)) {
		t.Errorf("incorrect retained trip: %+v", retained)
	}
	for id, want := range map[string]int64{"running": 1, "future": 0, "replacement": 1} {
		if n, err := raw.CountDocuments(ctx, bson.M{"primaryidentifier": id}); err != nil || n != want {
			t.Errorf("%s count %d, want %d; err %v", id, n, want, err)
		}
	}
}
