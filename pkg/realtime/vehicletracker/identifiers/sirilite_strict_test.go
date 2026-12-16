package identifiers

import (
	"testing"

	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestSiriLiteStrictGTFSJourneyMatchesExactTripAndCalendarOnly(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	for _, test := range []struct {
		name string
		docs []bson.D
		want string
	}{
		{"exact active", []bson.D{subwayJourney("right-day", "2026-12-16", false), subwayJourney("wrong-day", "2026-12-17", false)}, "right-day"},
		{"inactive", []bson.D{subwayJourney("wrong-day", "2026-12-17", false)}, ""},
		{"missing calendar", []bson.D{{{Key: "primaryidentifier", Value: "missing-calendar"}}}, ""},
		{"unmatched", nil, ""},
	} {
		mt.Run(test.name, func(mt *mtest.T) {
			prev := database.Instance
			database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
			defer func() { database.Instance = prev }()
			mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+".journeys", mtest.FirstBatch, test.docs...))
			identifier := &SiriLite{IdentifyingInformation: map[string]string{
				"StrictGTFSTrip": "true", "LinkedDataset": "no-entur-gtfs-schedule", "TripID": "SKY:ServiceJourney:4-123", "TripStartDate": "20261216",
				"OriginAimedDepartureTime": "2026-12-16T16:01:00+01:00", "LineRef": "SKY:Line:4",
			}}
			got, err := identifier.IdentifyJourney()
			if got != test.want || ((test.want == "") != (err != nil)) {
				mt.Fatalf("got %q, %v, want %q", got, err, test.want)
			}
			started := mt.GetAllStartedEvents()
			if len(started) != 1 {
				mt.Fatalf("expected just an exact query; got %d", len(started))
			}
			filter := started[0].Command.Lookup("filter").Document()
			if filter.Lookup("otheridentifiers.GTFS-TripID").StringValue() != "SKY:ServiceJourney:4-123" ||
				filter.Lookup("datasource.datasetid").StringValue() != "no-entur-gtfs-schedule" {
				mt.Fatalf("unexpected exact match filter: %s", filter)
			}
		})
	}
}
