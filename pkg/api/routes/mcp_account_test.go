package routes

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataaggregator"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestMCPAccountTransport(t *testing.T) {
	dispatch := NewMCPAccountTransport()
	status, _ := dispatch(t.Context(), "", "saved_list", "", nil)
	require.Equal(t, 401, status)
	for _, op := range []string{"saved_delete", "commutes_update", "account", "saved_create?userid=bob", "saved_list/../saved_create"} {
		status, _ = dispatch(t.Context(), "alice", op, "", nil)
		require.Equal(t, 400, status)
	}
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("subject and allowlist", func(mt *mtest.T) {
		previous := database.Instance
		defer func() { database.Instance = previous }()
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		for op, collection := range map[string]string{"saved_list": "saved_objects", "commutes_list": "user_commutes", "notifications_list": "user_notification_subscriptions"} {
			mt.ClearEvents()
			mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+"."+collection, mtest.FirstBatch, bson.D{{Key: "userid", Value: "alice"}, {Key: "primaryidentifier", Value: "item"}}))
			status, data := dispatch(mt.Context(), "alice", op, "", nil)
			require.Equal(mt, 200, status, string(data))
			require.NotContains(mt, string(data), "alice")
			require.Contains(mt, string(data), `"id":"item"`)
			find := mt.GetStartedEvent().Command
			require.Equal(mt, collection, find.Lookup("find").StringValue())
			require.Equal(mt, "alice", find.Lookup("filter", "userid").StringValue())
		}
		for _, id := range []string{"", "../saved", "a/b", "a?view=web", "a%2Fb"} {
			status, _ := dispatch(mt.Context(), "alice", "saved_delete", id, nil)
			require.Equal(mt, 400, status)
		}
		mt.ClearEvents()
		status, _ := dispatch(mt.Context(), "alice", "commutes_create", "", []byte("{}"))
		require.Equal(mt, 400, status)
		require.Empty(mt, mt.GetAllStartedEvents())
		previousAggregator := dataaggregator.GlobalAggregator
		defer func() { dataaggregator.GlobalAggregator = previousAggregator }()
		dataaggregator.GlobalAggregator = dataaggregator.Aggregator{}
		dataaggregator.GlobalAggregator.RegisterSource(boardTestSource{stop: &ctdf.Stop{PrimaryName: "test"}})
		for _, test := range []struct{ op, collection, body string }{
			{"commutes_create", "user_commutes", `{"name":"Work","originRef":"cbg","destinationRef":"ely","arrivalAtDestinationTime":"09:00","returnDepartureTime":"17:30","daysOfWeek":["Monday"],"userid":"bob"}`},
			{"saved_create", "saved_objects", `{"Type":"Stop","ObjectIdentifier":"cbg","userid":"bob"}`},
			{"notifications_create", "user_notification_subscriptions", `{"eventType":"ServiceAlertCreated","daysOfWeek":["Monday"],"values":{"StopRef":"cbg","ServiceAlertTypes":["Delays"]},"userid":"bob"}`},
		} {
			mt.ClearEvents()
			ns := mt.DB.Name() + "." + test.collection
			if test.op == "saved_create" {
				mt.AddMockResponses(mtest.CreateCursorResponse(0, ns, mtest.FirstBatch))
			}
			if test.op != "commutes_create" {
				mt.AddMockResponses(mtest.CreateCursorResponse(0, ns, mtest.FirstBatch, bson.D{{Key: "n", Value: int32(0)}}))
			}
			mt.AddMockResponses(mtest.CreateSuccessResponse(bson.E{Key: "n", Value: 1}))
			status, data := dispatch(mt.Context(), "alice", test.op, "", []byte(test.body))
			require.Contains(mt, []int{200, 201}, status, string(data))
			events := mt.GetAllStartedEvents()
			insert := events[len(events)-1].Command
			require.Equal(mt, test.collection, insert.Lookup("insert").StringValue())
			require.Equal(mt, "alice", insert.Lookup("documents", "0", "userid").StringValue())
			group := strings.TrimSuffix(test.op, "_create")
			mt.ClearEvents()
			if group == "saved" {
				mt.AddMockResponses(mtest.CreateCursorResponse(0, ns, mtest.FirstBatch, bson.D{{Key: "primaryidentifier", Value: "duplicate"}}))
				status, _ := dispatch(mt.Context(), "alice", "saved_update", "entry", []byte(test.body))
				require.Equal(mt, 409, status)
				require.Len(mt, mt.GetAllStartedEvents(), 1)
				mt.ClearEvents()
				mt.AddMockResponses(mtest.CreateCursorResponse(0, ns, mtest.FirstBatch), mtest.CreateSuccessResponse(bson.E{Key: "n", Value: 1}, bson.E{Key: "nModified", Value: 1}))
			} else {
				mt.AddMockResponses(mtest.CreateSuccessResponse(bson.E{Key: "value", Value: bson.D{{Key: "primaryidentifier", Value: "entry"}}}))
			}
			status, data = dispatch(mt.Context(), "alice", group+"_update", "entry", []byte(test.body))
			require.Equal(mt, 200, status, string(data))
			events = mt.GetAllStartedEvents()
			cmd := events[len(events)-1].Command
			filter := cmd.Lookup("query")
			if group == "saved" {
				filter = cmd.Lookup("updates", "0", "q")
				require.Equal(mt, buildSavedObjectPrimaryIdentifier("alice", "Stop", "cbg"), cmd.Lookup("updates", "0", "u", "$set", "primaryidentifier").StringValue())
			}
			require.Equal(mt, "alice", filter.Document().Lookup("userid").StringValue())
			require.Equal(mt, "entry", filter.Document().Lookup("primaryidentifier").StringValue())
			for n, want := range map[int]int{0: 404, 1: 200} {
				mt.ClearEvents()
				mt.AddMockResponses(mtest.CreateSuccessResponse(bson.E{Key: "n", Value: n}))
				status, _ = dispatch(mt.Context(), "alice", group+"_delete", "entry", nil)
				require.Equal(mt, want, status)
				del := mt.GetStartedEvent().Command
				require.Equal(mt, test.collection, del.Lookup("delete").StringValue())
				require.Equal(mt, "alice", del.Lookup("deletes", "0", "q", "userid").StringValue())
				require.Equal(mt, "entry", del.Lookup("deletes", "0", "q", "primaryidentifier").StringValue())
				require.EqualValues(mt, 1, del.Lookup("deletes", "0", "limit").AsInt64())
			}
		}
	})
}
