package developerapi

import (
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type appRequest struct {
	Name   string   `json:"name"`
	Scopes []string `json:"scopes"`
}

type appPatch struct {
	Name   *string  `json:"name"`
	Scopes []string `json:"scopes"`
}

type pageCursor struct {
	CreatedAt time.Time `json:"created_at"`
	ID        string    `json:"id"`
}

func createApp(c *fiber.Ctx) error {
	account, err := ownerAccount(c)
	if err != nil {
		return accountError(c, err)
	}
	var request appRequest
	if err := decodeBody(c, &request); err != nil {
		return problem(c, fiber.StatusBadRequest, "invalid_request", "App name and scopes are required")
	}
	name, err := validateName(request.Name, 80)
	if err != nil {
		return problem(c, fiber.StatusBadRequest, "invalid_name", err.Error())
	}
	scopes, err := validateScopes(request.Scopes, account.Scopes)
	if err != nil {
		return problem(c, fiber.StatusBadRequest, "invalid_scopes", err.Error())
	}
	now := time.Now().UTC()
	app := appRecord{AccountID: account.ID, Name: name, Scopes: scopes, Status: "active", CreatedAt: now, UpdatedAt: now}
	_, err = withAccountTransaction(c.UserContext(), account.ID, func(ctx mongo.SessionContext) (any, error) {
		var currentAccount accountRecord
		if err := database.GetCollection(accountsCollection).FindOne(ctx, bson.M{"_id": account.ID}).Decode(&currentAccount); err != nil {
			return nil, err
		}
		policy := tiers[effectiveTier(currentAccount)]
		count, err := database.GetCollection(appsCollection).CountDocuments(ctx, bson.M{"account_id": account.ID, "status": "active"})
		if err != nil {
			return nil, err
		}
		if count >= policy.AppCap {
			return nil, errCapReached
		}
		result, err := database.GetCollection(appsCollection).InsertOne(ctx, app)
		if err != nil {
			return nil, err
		}
		app.ID = result.InsertedID.(primitive.ObjectID)
		if err := audit(ctx, account.ID, account.Subject, "app.created", app.ID.Hex()); err != nil {
			return nil, err
		}
		return nil, nil
	})
	if errors.Is(err, errCapReached) {
		return problem(c, fiber.StatusConflict, "app_cap_reached", "The account has reached its active app limit")
	}
	if err != nil {
		return httpError(c, err, "App creation")
	}
	c.Set(fiber.HeaderCacheControl, "no-store")
	return c.Status(fiber.StatusCreated).JSON(appView(app))
}

var errCapReached = errors.New("developer resource cap reached")

func listApps(c *fiber.Ctx) error {
	account, err := ownerAccount(c)
	if err != nil {
		return accountError(c, err)
	}
	filter, limit, err := pageFilter(c, bson.M{"account_id": account.ID})
	if err != nil {
		return problem(c, fiber.StatusBadRequest, "invalid_cursor", "The page cursor is invalid")
	}
	cursor, err := database.GetCollection(appsCollection).Find(c.UserContext(), filter, options.Find().SetSort(bson.D{{Key: "created_at", Value: 1}, {Key: "_id", Value: 1}}).SetLimit(int64(limit+1)))
	if err != nil {
		return httpError(c, err, "App list")
	}
	defer cursor.Close(c.UserContext())
	var apps []appRecord
	if err := cursor.All(c.UserContext(), &apps); err != nil {
		return httpError(c, err, "App list")
	}
	items, next := pageApps(apps, limit)
	return c.JSON(fiber.Map{"items": items, "next_cursor": next})
}

func getApp(c *fiber.Ctx) error {
	account, err := ownerAccount(c)
	if err != nil {
		return accountError(c, err)
	}
	appID, err := parseAppID(c)
	if err != nil {
		return notFound(c)
	}
	var app appRecord
	err = database.GetCollection(appsCollection).FindOne(c.UserContext(), bson.M{"_id": appID, "account_id": account.ID}).Decode(&app)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return notFound(c)
	}
	if err != nil {
		return httpError(c, err, "App lookup")
	}
	return c.JSON(appView(app))
}

func updateApp(c *fiber.Ctx) error {
	account, err := ownerAccount(c)
	if err != nil {
		return accountError(c, err)
	}
	appID, err := parseAppID(c)
	if err != nil {
		return notFound(c)
	}
	var request appPatch
	if err := decodeBody(c, &request); err != nil || (request.Name == nil && request.Scopes == nil) {
		return problem(c, fiber.StatusBadRequest, "invalid_request", "Provide a name or scopes to update")
	}
	set := bson.M{"updated_at": time.Now().UTC()}
	if request.Name != nil {
		name, err := validateName(*request.Name, 80)
		if err != nil {
			return problem(c, fiber.StatusBadRequest, "invalid_name", err.Error())
		}
		set["name"] = name
	}
	if request.Scopes != nil {
		scopes, err := validateScopes(request.Scopes, account.Scopes)
		if err != nil {
			return problem(c, fiber.StatusBadRequest, "invalid_scopes", err.Error())
		}
		set["scopes"] = scopes
	}
	_, err = withAccountTransaction(c.UserContext(), account.ID, func(ctx mongo.SessionContext) (any, error) {
		result, err := database.GetCollection(appsCollection).UpdateOne(ctx, bson.M{"_id": appID, "account_id": account.ID, "status": "active"}, bson.M{"$set": set})
		if err != nil {
			return nil, err
		}
		if result.MatchedCount != 1 {
			return nil, mongo.ErrNoDocuments
		}
		return nil, audit(ctx, account.ID, account.Subject, "app.updated", appID.Hex())
	})
	if errors.Is(err, mongo.ErrNoDocuments) {
		return notFound(c)
	}
	if err != nil {
		return httpError(c, err, "App update")
	}
	var updated appRecord
	if err := database.GetCollection(appsCollection).FindOne(c.UserContext(), bson.M{"_id": appID, "account_id": account.ID}).Decode(&updated); err != nil {
		return httpError(c, err, "App lookup")
	}
	return c.JSON(appView(updated))
}

func disableApp(c *fiber.Ctx) error {
	account, err := ownerAccount(c)
	if err != nil {
		return accountError(c, err)
	}
	appID, err := parseAppID(c)
	if err != nil {
		return notFound(c)
	}
	_, err = withAccountTransaction(c.UserContext(), account.ID, func(ctx mongo.SessionContext) (any, error) {
		now := time.Now().UTC()
		result, err := database.GetCollection(appsCollection).UpdateOne(ctx, bson.M{"_id": appID, "account_id": account.ID, "status": "active"}, bson.M{"$set": bson.M{"status": "disabled", "disabled_at": now, "updated_at": now}})
		if err != nil {
			return nil, err
		}
		if result.MatchedCount != 1 {
			return nil, mongo.ErrNoDocuments
		}
		return nil, audit(ctx, account.ID, account.Subject, "app.disabled", appID.Hex())
	})
	if errors.Is(err, mongo.ErrNoDocuments) {
		return notFound(c)
	}
	if err != nil {
		return httpError(c, err, "App disable")
	}
	return c.SendStatus(fiber.StatusNoContent)
}

func pageFilter(c *fiber.Ctx, filter bson.M) (bson.M, int, error) {
	limit := 25
	if value := c.Query("limit"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 1 {
			return nil, 0, errors.New("invalid page size")
		}
		limit = parsed
		if limit > 100 {
			limit = 100
		}
	}
	if token := c.Query("cursor"); token != "" {
		cursor, err := decodeCursor(token)
		if err != nil {
			return nil, 0, err
		}
		id, err := primitive.ObjectIDFromHex(cursor.ID)
		if err != nil {
			return nil, 0, err
		}
		filter = bson.M{"$and": bson.A{filter, bson.M{"$or": bson.A{
			bson.M{"created_at": bson.M{"$gt": cursor.CreatedAt}},
			bson.M{"created_at": cursor.CreatedAt, "_id": bson.M{"$gt": id}},
		}}}}
	}
	return filter, limit, nil
}

func pageApps(apps []appRecord, limit int) ([]appResponse, string) {
	more := len(apps) > limit
	if more {
		apps = apps[:limit]
	}
	items := make([]appResponse, 0, len(apps))
	for _, app := range apps {
		items = append(items, appView(app))
	}
	if !more || len(apps) == 0 {
		return items, ""
	}
	return items, encodeCursor(pageCursor{CreatedAt: apps[len(apps)-1].CreatedAt, ID: apps[len(apps)-1].ID.Hex()})
}

func accountError(c *fiber.Ctx, err error) error {
	if errors.Is(err, mongo.ErrNoDocuments) {
		return notFound(c)
	}
	if strings.Contains(err.Error(), "verified human identity") {
		return problem(c, fiber.StatusUnauthorized, "human_identity_required", "A verified human identity is required")
	}
	return httpError(c, err, "Developer account lookup")
}

func notFound(c *fiber.Ctx) error {
	return problem(c, fiber.StatusNotFound, "not_found", "The requested developer resource was not found")
}
