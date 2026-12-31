package nrod

import (
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/realtime/realtimestore"
	"github.com/travigo/travigo/pkg/redis_client"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestReinstatementClearsDatedDarwinCancellation(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	old := redis_client.Client
	redis_client.Client = client
	t.Cleanup(func() { redis_client.Client = old; client.Close() })
	mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock)).Run("reinstate", func(mt *mtest.T) {
		previous := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = previous })
		day := time.Now().UTC().Truncate(24 * time.Hour)
		run := &ctdf.RealtimeJourney{PrimaryIdentifier: "run", JourneyRunDate: ctdf.DateOf(day), OtherIdentifiers: map[string]string{"TrainID": "train"}, Journey: &ctdf.Journey{PrimaryIdentifier: "scheduled"}, Cancelled: true, ModificationDateTime: time.Now()}
		if err := realtimestore.SaveRealtimeJourney(mt.Context(), run); err != nil {
			mt.Fatal(err)
		}
		mt.AddMockResponses(mtest.CreateSuccessResponse())
		(&TrustReinstatement{TrainID: "train"}).Process(nil)
		updated, err := realtimestore.FindByIdentifier(mt.Context(), "run")
		if err != nil || updated == nil || updated.Cancelled {
			mt.Fatalf("not reinstated: %v", err)
		}
		for _, event := range mt.GetAllStartedEvents() {
			if event.CommandName == "delete" && event.Command.Lookup("deletes", "0", "q", "primaryidentifier").StringValue() == "gb-railcancel-"+day.Format("2006-01-02")+":scheduled" {
				return
			}
		}
		mt.Fatal("missing cancellation delete")
	})
}
