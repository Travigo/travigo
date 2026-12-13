package developerapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/stretchr/testify/require"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func mockDatabase(mt *mtest.T) {
	previous := database.Instance
	database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
	mt.Cleanup(func() { database.Instance = previous })
}

func TestOwnerBackfillRace(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	for name, update := range map[string]bson.D{
		"already updated":       mtest.CreateSuccessResponse(bson.E{Key: "n", Value: 0}),
		"concurrent enrollment": mtest.CreateWriteErrorsResponse(mtest.WriteError{Code: 11000, Message: "duplicate owner"}),
	} {
		mt.Run(name, func(mt *mtest.T) {
			mockDatabase(mt)
			ns := mt.DB.Name() + "." + accountsCollection
			id := primitive.NewObjectID()
			mt.AddMockResponses(
				mtest.CreateCursorResponse(0, ns, mtest.FirstBatch),
				mtest.CreateCursorResponse(0, ns, mtest.FirstBatch, bson.D{{Key: "_id", Value: primitive.NewObjectID()}}),
				update,
				mtest.CreateCursorResponse(0, ns, mtest.FirstBatch, bson.D{{Key: "_id", Value: id}, {Key: "owner_key", Value: ownerKey("issuer", "user")}}),
			)
			owner, err := findOwnerAccount(context.Background(), "issuer", "user")
			require.NoError(mt, err)
			require.NotNil(mt, owner)
			require.Equal(mt, id, owner.ID)
		})
	}
}

func TestForeignAppHidden(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("keys scoped to owner", func(mt *mtest.T) {
		mockDatabase(mt)
		id, foreign := primitive.NewObjectID(), primitive.NewObjectID()
		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, mt.DB.Name()+"."+accountsCollection, mtest.FirstBatch, bson.D{{Key: "_id", Value: id}}),
			mtest.CreateCursorResponse(0, mt.DB.Name()+"."+appsCollection, mtest.FirstBatch),
		)
		app := fiber.New()
		app.Use(func(c *fiber.Ctx) error {
			c.Locals("account_issuer", "issuer")
			c.Locals("account_userid", "subject")
			return c.Next()
		})
		Register(app)
		res, err := app.Test(httptest.NewRequest("GET", "/apps/"+foreign.Hex()+"/keys", nil))
		require.NoError(mt, err)
		res.Body.Close()
		require.Equal(mt, 404, res.StatusCode)
		events := mt.GetAllStartedEvents()
		require.Len(mt, events, 2)
		require.Equal(mt, ownerKey("issuer", "subject"), events[0].Command.Lookup("filter", "owner_key").StringValue())
		require.Equal(mt, id, events[1].Command.Lookup("filter", "account_id").ObjectID())
		require.Equal(mt, foreign, events[1].Command.Lookup("filter", "_id").ObjectID())
	})
}

func TestKeyLifecycle(t *testing.T) {
	now := time.Now().UTC()
	expiry, err := expiryFor(0, now)
	require.NoError(t, err)
	require.Equal(t, now.Add(90*24*time.Hour), expiry)
	_, err = expiryFor(366, now)
	require.Error(t, err)
	signer := keySigner{1, bytes.Repeat([]byte{1}, 32)}
	key, secret, err := signer.createKeyRecord(primitive.NewObjectID(), primitive.NewObjectID(), "test", []string{"stops:read"}, expiry)
	require.NoError(t, err)
	require.Regexp(t, "^trv_live_"+key.PublicID+"[.][a-zA-Z0-9_-]{43}$", secret)
	require.True(t, signer.valid(key, secret, now))
	require.False(t, signer.valid(key, secret+"x", now))
	require.False(t, signer.valid(key, secret, expiry))
	require.False(t, keySigner{2, signer.pepper}.valid(key, secret, now))
	key.Status = "revoked"
	require.False(t, signer.valid(key, secret, now))
	data, err := json.Marshal(keyView(key))
	require.NoError(t, err)
	require.NotContains(t, string(data), secret)
	require.NotContains(t, string(data), "digest")
	require.Equal(t, "revoked", keyView(key).Status)
}

func TestRotationOverlapAndConflict(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	signer := keySigner{1, bytes.Repeat([]byte{1}, 32)}
	account, app := primitive.NewObjectID(), primitive.NewObjectID()
	now := time.Now().UTC().Truncate(time.Millisecond)
	for _, tc := range []struct {
		name            string
		expiry, overlap time.Duration
		replaced        bool
	}{
		{"cap overlap", 48 * time.Hour, 24 * time.Hour, false},
		{"retain earlier expiry", time.Hour, time.Hour, false},
		{"already rotated", time.Hour, 0, true},
	} {
		mt.Run(tc.name, func(mt *mtest.T) {
			mockDatabase(mt)
			old := bson.D{{Key: "_id", Value: primitive.NewObjectID()}, {Key: "status", Value: "active"}, {Key: "expires_at", Value: now.Add(tc.expiry)}, {Key: "scopes", Value: bson.A{"stops:read"}}}
			if tc.replaced {
				old = append(old, bson.E{Key: "replaced_by", Value: "other"})
			}
			ns := mt.DB.Name() + "." + keysCollection
			mt.AddMockResponses(
				mtest.CreateSuccessResponse(bson.E{Key: "value", Value: bson.M{"_id": account, "tier": "free", "scopes": bson.A{"stops:read"}}}),
				mtest.CreateCursorResponse(0, ns, mtest.FirstBatch, old),
			)
			if !tc.replaced {
				written := mtest.CreateSuccessResponse(bson.E{Key: "n", Value: 1})
				mt.AddMockResponses(
					mtest.CreateCursorResponse(0, mt.DB.Name()+"."+appsCollection, mtest.FirstBatch, bson.D{{Key: "scopes", Value: bson.A{"stops:read"}}}),
					mtest.CreateCursorResponse(0, ns, mtest.FirstBatch, bson.D{{Key: "n", Value: 3}}),
					written, written, written,
				)
			}
			mt.AddMockResponses(mtest.CreateSuccessResponse())
			secret, key, end, err := signer.rotateMaterial(context.Background(), account, app, "old", "new", nil, "actor", now)
			if tc.replaced {
				require.ErrorIs(mt, err, errKeyConflict)
				require.Empty(mt, secret)
				return
			}
			require.NoError(mt, err)
			require.True(mt, signer.valid(key, secret, now))
			require.Equal(mt, now.Add(tc.overlap), end)
			events := mt.GetAllStartedEvents()
			require.Equal(mt, "commitTransaction", events[len(events)-1].CommandName)
			require.Equal(mt, account, events[1].Command.Lookup("filter", "account_id").ObjectID())
			require.Equal(mt, app, events[1].Command.Lookup("filter", "app_id").ObjectID())
			require.Equal(mt, key.PublicID, events[4].Command.Lookup("updates", "0", "u", "$set", "replaced_by").StringValue())
		})
	}
}

func TestRevokeKeyIsIdempotent(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("repeat revocation", func(mt *mtest.T) {
		mockDatabase(mt)
		owner := accountRecord{ID: primitive.NewObjectID(), Subject: "owner"}
		appID, keyID := primitive.NewObjectID(), primitive.NewObjectID()
		app := fiber.New()
		app.Delete("/:appID/:keyID", func(c *fiber.Ctx) error { return revokeKey(c, &owner) })
		ok := mtest.CreateSuccessResponse(bson.E{Key: "n", Value: 1})
		for _, status := range []string{"active", "revoked"} {
			mt.AddMockResponses(
				mtest.CreateSuccessResponse(bson.E{Key: "value", Value: owner}),
				mtest.CreateCursorResponse(0, mt.DB.Name()+"."+keysCollection, mtest.FirstBatch, bson.D{{Key: "_id", Value: keyID}, {Key: "status", Value: status}}),
			)
			if status == "active" {
				mt.AddMockResponses(ok, ok)
			}
			mt.AddMockResponses(mtest.CreateSuccessResponse())
			res, err := app.Test(httptest.NewRequest("DELETE", "/"+appID.Hex()+"/key", nil))
			require.NoError(mt, err)
			res.Body.Close()
			require.Equal(mt, 204, res.StatusCode)
		}
		var commands []string
		for _, event := range mt.GetAllStartedEvents() {
			commands = append(commands, event.CommandName)
		}
		require.Equal(mt, []string{"findAndModify", "find", "update", "insert", "commitTransaction", "findAndModify", "find", "commitTransaction"}, commands)
	})
}
