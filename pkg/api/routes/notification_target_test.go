package routes

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func setupNotificationTestDatabase(t *testing.T) {
	t.Helper()
	uri := os.Getenv("TRAVIGO_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("requires TRAVIGO_TEST_MONGODB_URI")
	}
	ctx := context.Background()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Disconnect(ctx) })
	db := client.Database("test_push_" + primitive.NewObjectID().Hex())
	t.Cleanup(func() { db.Drop(ctx) })
	old := database.Instance
	t.Cleanup(func() { database.Instance = old })
	database.Instance = &database.MongoInstance{Client: client, Database: db}
}

func TestNotificationDeviceLifecycle(t *testing.T) {
	setupNotificationTestDatabase(t)
	ctx := context.Background()
	db := database.Instance.Database
	if err := database.EnsureNotificationTargetIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	app := fiber.New()
	app.Use(func(c *fiber.Ctx) error { c.Locals("account_userid", c.Get("User")); return c.Next() })
	AccountRouter(app)
	request := func(method, user, id, token string, success bool) {
		t.Helper()
		req := httptest.NewRequest(method, "/notificationtoken", strings.NewReader(fmt.Sprintf(`{"deviceID":%q,"token":%q}`, id, token)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User", user)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var body struct{ Success bool }
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || resp.StatusCode != 200 || body.Success != success {
			t.Fatalf("%s %s %s %s: %v status %d success %v", method, user, id, token, err, resp.StatusCode, body.Success)
		}
	}
	request("POST", "alice", "", "old", true)
	request("POST", "alice", "", "other", true)
	request("PUT", "alice", "browser", "old", true)
	request("POST", "alice", "", "old", true)
	request("PUT", "alice", "browser", "new", true)
	request("PUT", "bob", "browser", "new", false)
	request("POST", "bob", "browser", "another", true)
	targets := db.Collection("user_push_notification_target")
	count := func(filter bson.M, want int64) {
		t.Helper()
		if got, err := targets.CountDocuments(ctx, filter); err != nil || got != want {
			t.Fatalf("%v: got %d want %d: %v", filter, got, want, err)
		}
	}
	count(bson.M{"userid": "alice"}, 2)
	count(bson.M{"deviceid": "browser", "pushnotificationtoken": "new"}, 1)
	if _, err := targets.InsertOne(ctx, bson.M{"userid": "alice", "deviceid": "browser"}); !mongo.IsDuplicateKeyError(err) {
		t.Fatalf("unique device index: %v", err)
	}
	if _, err := targets.UpdateOne(ctx, bson.M{"userid": "alice", "deviceid": "browser"}, bson.M{"$unset": bson.M{"pushnotificationtoken": ""}}); err != nil {
		t.Fatal(err)
	}
	request("PUT", "alice", "browser", "repaired", true)
	request("DELETE", "alice", "browser", "old", true)
	request("PUT", "alice", "browser", "rotated", false)
	count(bson.M{"userid": "alice"}, 1)
	count(bson.M{"userid": "bob"}, 1)
	request("POST", "alice", "browser", "rotated", true)
	count(bson.M{"userid": "alice"}, 2)
}
