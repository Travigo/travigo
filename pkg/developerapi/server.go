package developerapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.mongodb.org/mongo-driver/mongo/readconcern"
	"go.mongodb.org/mongo-driver/mongo/readpref"
	"go.mongodb.org/mongo-driver/mongo/writeconcern"
)

func Register(router fiber.Router) {
	router.Use(func(c *fiber.Ctx) error {
		c.Set(fiber.HeaderCacheControl, "no-store")
		return c.Next()
	})
	router.Post("/account", enrollAccount)
	router.Get("/account", getAccount)
	router.Get("/apps", listApps)
	router.Post("/apps", createApp)
	router.Get("/apps/:appID", getApp)
	router.Patch("/apps/:appID", updateApp)
	router.Delete("/apps/:appID", disableApp)
	router.Get("/apps/:appID/keys", listKeys)
	router.Post("/apps/:appID/keys", issueKey)
	router.Post("/apps/:appID/keys/:keyID/rotate", rotateKey)
	router.Delete("/apps/:appID/keys/:keyID", revokeKey)
	router.Get("/usage", getUsage)
	router.Patch("/staff/accounts/:accountID/plan", updateAccountPlan)
}

func owner(c *fiber.Ctx) (string, string, error) {
	issuer, _ := c.Locals("account_issuer").(string)
	subject, _ := c.Locals("account_userid").(string)
	grantType, _ := c.Locals("account_grant_type").(string)
	clientID, _ := c.Locals("account_client_id").(string)
	allowedClientID := strings.TrimSpace(os.Getenv("AUTH0_ALLOWED_CLIENT_ID"))
	if issuer == "" || subject == "" || strings.HasSuffix(subject, "@clients") || grantType == "client-credentials" || allowedClientID == "" || clientID != allowedClientID {
		return "", "", errors.New("verified human identity is required")
	}
	return issuer, subject, nil
}

func ownerAccount(c *fiber.Ctx) (*accountRecord, error) {
	issuer, subject, err := owner(c)
	if err != nil {
		return nil, err
	}
	account, err := findOwnerAccount(c.UserContext(), issuer, subject)
	if err != nil {
		return nil, err
	}
	if err := refreshExpiredPlanOverride(c.UserContext(), account); err != nil {
		return nil, err
	}
	return account, nil
}

func ownerKey(issuer, subject string) string {
	digest := sha256.Sum256([]byte(issuer + "\x00" + subject))
	return fmt.Sprintf("%x", digest[:])
}

func ownerObjectID(issuer, subject string) primitive.ObjectID {
	digest := sha256.Sum256([]byte(issuer + "\x00" + subject))
	var id primitive.ObjectID
	copy(id[:], digest[:len(id)])
	return id
}

func findOwnerAccount(ctx context.Context, issuer, subject string) (*accountRecord, error) {
	collection := database.GetCollection(accountsCollection)
	key := ownerKey(issuer, subject)
	var account accountRecord
	err := collection.FindOne(ctx, bson.M{"owner_key": key}).Decode(&account)
	if err == nil {
		return &account, nil
	}
	if !errors.Is(err, mongo.ErrNoDocuments) {
		return nil, err
	}
	if err := collection.FindOne(ctx, bson.M{"issuer": issuer, "subject": subject}).Decode(&account); err != nil {
		return nil, err
	}
	result, err := collection.UpdateOne(ctx, bson.M{"_id": account.ID, "owner_key": bson.M{"$exists": false}}, bson.M{"$set": bson.M{"owner_key": key}})
	if mongo.IsDuplicateKeyError(err) {
		return nil, collection.FindOne(ctx, bson.M{"owner_key": key}).Decode(&account)
	}
	if err != nil {
		return nil, err
	}
	if result.MatchedCount == 0 {
		return nil, collection.FindOne(ctx, bson.M{"owner_key": key}).Decode(&account)
	}
	if err := collection.FindOne(ctx, bson.M{"_id": account.ID}).Decode(&account); err != nil {
		return nil, err
	}
	return &account, nil
}

func refreshExpiredPlanOverride(ctx context.Context, account *accountRecord) error {
	if account.Override == nil || account.Override.ExpiresAt.After(time.Now().UTC()) {
		return nil
	}
	collection := database.GetCollection(accountsCollection)
	now := time.Now().UTC()
	_, err := collection.UpdateOne(ctx, bson.M{"_id": account.ID, "plan_override.expires_at": bson.M{"$lte": now}}, bson.M{
		"$unset": bson.M{"plan_override": ""},
		"$inc":   bson.M{"revision": 1, "quota_revision": 1},
		"$set":   bson.M{"updated_at": now},
	})
	if err != nil {
		return err
	}
	return collection.FindOne(ctx, bson.M{"_id": account.ID}).Decode(account)
}

func effectiveTier(account accountRecord) string {
	if account.Override != nil && account.Override.ExpiresAt.After(time.Now().UTC()) {
		return account.Override.Tier
	}
	return account.Tier
}

func enrollAccount(c *fiber.Ctx) error {
	issuer, subject, err := owner(c)
	if err != nil {
		return problem(c, fiber.StatusUnauthorized, "human_identity_required", "A verified human identity is required")
	}
	collection := database.GetCollection(accountsCollection)
	existing, err := findOwnerAccount(c.UserContext(), issuer, subject)
	if err == nil {
		return c.Status(fiber.StatusOK).JSON(accountView(*existing))
	}
	if !errors.Is(err, mongo.ErrNoDocuments) {
		return problem(c, fiber.StatusServiceUnavailable, "storage_unavailable", "Developer account storage is unavailable")
	}
	now := time.Now().UTC()
	account := accountRecord{ID: ownerObjectID(issuer, subject), Issuer: issuer, Subject: subject, OwnerKey: ownerKey(issuer, subject), Tier: "free", Status: "active", Scopes: append([]string(nil), freeScopes...), CreatedAt: now, UpdatedAt: now, Revision: 1, QuotaRevision: 1}
	result, err := collection.UpdateOne(c.UserContext(), bson.M{"_id": account.ID}, bson.M{"$setOnInsert": bson.M{
		"_id": account.ID, "issuer": account.Issuer, "subject": account.Subject, "owner_key": account.OwnerKey,
		"tier": account.Tier, "status": account.Status, "scopes": account.Scopes, "created_at": account.CreatedAt,
		"updated_at": account.UpdatedAt, "revision": account.Revision, "quota_revision": account.QuotaRevision,
	}}, options.Update().SetUpsert(true))
	if err != nil {
		if mongo.IsDuplicateKeyError(err) {
			result = &mongo.UpdateResult{}
		} else {
			return problem(c, fiber.StatusServiceUnavailable, "storage_unavailable", "Developer account could not be created")
		}
	}
	created := result.UpsertedCount == 1
	loaded, err := findOwnerAccount(c.UserContext(), issuer, subject)
	if err != nil {
		return problem(c, fiber.StatusServiceUnavailable, "storage_unavailable", "Developer account could not be loaded")
	}
	c.Set(fiber.HeaderCacheControl, "no-store")
	status := fiber.StatusOK
	if created {
		status = fiber.StatusCreated
	}
	return c.Status(status).JSON(accountView(*loaded))
}

func accountView(account accountRecord) fiber.Map {
	tier := effectiveTier(account)
	policy := tiers[tier]
	groups := make(map[string]groupPolicy, len(policy.Groups))
	for name, group := range policy.Groups {
		groups[name] = group
	}
	assignments := make(map[string]string, len(operations))
	costs := make(map[string]int64, len(operations))
	for _, operation := range operations {
		assignments[operation.ID] = operation.Group
		costs[operation.ID] = operation.Cost
	}
	view := fiber.Map{
		"id": account.ID.Hex(), "tier": tier, "base_tier": account.Tier, "status": account.Status,
		"policy": fiber.Map{
			"total_units_per_minute": policy.TotalRate, "total_burst_units": policy.TotalBurst,
			"groups": groups, "operation_groups": assignments, "operation_costs": costs,
			"app_cap": policy.AppCap, "keys_per_app_cap": policy.KeysPerApp, "key_default_expiry_days": 90, "key_max_expiry_days": 365,
		},
	}
	if account.Override != nil && account.Override.ExpiresAt.After(time.Now().UTC()) {
		view["plan_override"] = fiber.Map{"tier": account.Override.Tier, "expires_at": account.Override.ExpiresAt}
	}
	return view
}

func getAccount(c *fiber.Ctx) error {
	account, err := ownerAccount(c)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return problem(c, fiber.StatusNotFound, "account_not_found", "Developer account has not been enrolled")
	}
	if err != nil {
		return accountError(c, err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		snapshot, snapshotErr := readQuotaSnapshot(account.ID.Hex(), effectiveTier(*account), account.QuotaRevision)
		if errors.Is(snapshotErr, errQuotaPolicyStale) {
			account, err = ownerAccount(c)
			if err != nil {
				return accountError(c, err)
			}
			continue
		}
		if snapshotErr != nil {
			return problem(c, fiber.StatusServiceUnavailable, "quota_unavailable", "Current quota balances are temporarily unavailable")
		}
		view := accountView(*account)
		view["quota_snapshot"] = snapshot
		return c.JSON(view)
	}
	return problem(c, fiber.StatusServiceUnavailable, "quota_policy_changed", "Quota policy changed while loading the account; retry it")
}

func problem(c *fiber.Ctx, status int, code, message string) error {
	err := c.Status(status).JSON(fiber.Map{"type": "about:blank", "title": message, "status": status, "code": code})
	c.Set(fiber.HeaderContentType, "application/problem+json")
	return err
}

func decodeBody(c *fiber.Ctx, destination any) error {
	if len(c.Body()) == 0 || len(c.Body()) > 16*1024 {
		return errors.New("request body is missing or too large")
	}
	decoder := json.NewDecoder(strings.NewReader(string(c.Body())))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return errors.New("request body must contain one JSON value")
	}
	return nil
}

func parseAppID(c *fiber.Ctx) (primitiveObjectID, error) {
	return parseObjectID(c.Params("appID"))
}

type primitiveObjectID = primitive.ObjectID

func parseObjectID(value string) (primitive.ObjectID, error) {
	return primitive.ObjectIDFromHex(value)
}

func withAccountTransaction(ctx context.Context, accountID primitive.ObjectID, callback func(mongo.SessionContext) (any, error)) (any, error) {
	session, err := database.Instance.Client.StartSession()
	if err != nil {
		return nil, err
	}
	defer session.EndSession(ctx)
	transactionOptions := options.Transaction().SetReadConcern(readconcern.Snapshot()).SetWriteConcern(writeconcern.Majority())
	return session.WithTransaction(ctx, func(sessionContext mongo.SessionContext) (any, error) {
		result, err := database.GetCollection(accountsCollection).UpdateOne(sessionContext, bson.M{"_id": accountID, "status": "active"}, bson.M{"$inc": bson.M{"revision": 1}, "$set": bson.M{"updated_at": time.Now().UTC()}})
		if err != nil {
			return nil, err
		}
		if result.MatchedCount != 1 {
			return nil, mongo.ErrNoDocuments
		}
		return callback(sessionContext)
	}, transactionOptions)
}

func appForOwner(c *fiber.Ctx, accountID, appID primitive.ObjectID) (*appRecord, error) {
	var app appRecord
	err := database.GetCollection(appsCollection).FindOne(c.UserContext(), bson.M{"_id": appID, "account_id": accountID}).Decode(&app)
	if err != nil {
		return nil, err
	}
	return &app, nil
}

func validateName(value string, max int) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > max {
		return "", fmt.Errorf("name must contain between 1 and %d characters", max)
	}
	return value, nil
}

func validateScopes(scopes, allowed []string) ([]string, error) {
	if len(scopes) == 0 || len(scopes) > len(allowed) {
		return nil, errors.New("at least one allowed scope is required")
	}
	allowedSet := make(map[string]struct{}, len(allowed))
	for _, scope := range allowed {
		allowedSet[scope] = struct{}{}
	}
	seen := make(map[string]struct{}, len(scopes))
	result := make([]string, 0, len(scopes))
	for _, scope := range scopes {
		if _, ok := allowedSet[scope]; !ok {
			return nil, fmt.Errorf("scope %q is not available", scope)
		}
		if _, ok := seen[scope]; !ok {
			seen[scope] = struct{}{}
			result = append(result, scope)
		}
	}
	return result, nil
}

func audit(ctx context.Context, accountID primitive.ObjectID, actor, action, target string) error {
	_, err := database.GetCollection(auditCollection).InsertOne(ctx, auditRecord{AccountID: accountID, Actor: actor, Action: action, TargetID: target, OccurredAt: time.Now().UTC()})
	return err
}

func apiCredentialPepper() []byte {
	return apiCredentialPepperFor(apiCredentialPepperVersion())
}

func apiCredentialPepperVersion() int {
	value := strings.TrimSpace(os.Getenv("TRAVIGO_DEVELOPER_API_KEY_PEPPER_VERSION"))
	if value == "" {
		return 1
	}
	version, err := strconv.Atoi(value)
	if err != nil || version < 1 {
		return 0
	}
	return version
}

func apiCredentialPepperFor(version int) []byte {
	if version < 1 {
		return nil
	}
	var configured map[string]string
	if value := os.Getenv("TRAVIGO_DEVELOPER_API_KEY_PEPPER_RING"); value != "" {
		if json.Unmarshal([]byte(value), &configured) == nil {
			if secret := configured[strconv.Itoa(version)]; secret != "" {
				return []byte(secret)
			}
		}
	}
	if version == 1 {
		return []byte(os.Getenv("TRAVIGO_DEVELOPER_API_KEY_PEPPER"))
	}
	return nil
}

func primaryCollection(name string) *mongo.Collection {
	return database.Instance.Database.Collection(name, options.Collection().SetReadPreference(readpref.Primary()))
}

func httpError(c *fiber.Ctx, err error, operation string) error {
	if errors.Is(err, mongo.ErrNoDocuments) {
		return problem(c, http.StatusNotFound, "not_found", "The requested developer resource was not found")
	}
	return problem(c, http.StatusServiceUnavailable, "storage_unavailable", operation+" is temporarily unavailable")
}
