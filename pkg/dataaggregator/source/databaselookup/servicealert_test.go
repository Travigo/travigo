package databaselookup

import (
	"github.com/travigo/travigo/pkg/dataaggregator/query"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
	"testing"
)

func TestAlertQueryPropagatesDatabaseFailures(t *testing.T) {
	mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock)).Run("failure", func(mt *mtest.T) {
		previous := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = previous })
		mt.AddMockResponses(mtest.CreateCommandErrorResponse(mtest.CommandError{Code: 13, Message: "unavailable"}))
		if alerts, err := (Source{}).ServiceAlertsForMatchingIdentifiersQuery(query.ServiceAlertsForMatchingIdentifiers{MatchingIdentifiers: []string{"stop"}}); err == nil || alerts != nil {
			mt.Fatal("database failure returned as valid result")
		}
	})
}
