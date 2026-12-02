package developerapi

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gofiber/fiber/v2"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type keyRequest struct {
	Label         string   `json:"label"`
	Scopes        []string `json:"scopes"`
	ExpiresInDays int      `json:"expires_in_days,omitempty"`
}

func listKeys(c *fiber.Ctx) error {
	account, err := ownerAccount(c)
	if err != nil {
		return accountError(c, err)
	}
	appID, err := parseAppID(c)
	if err != nil {
		return notFound(c)
	}
	if _, err := appForOwner(c, account.ID, appID); err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return notFound(c)
		}
		return httpError(c, err, "App lookup")
	}
	filter, limit, err := pageFilter(c, bson.M{"account_id": account.ID, "app_id": appID})
	if err != nil {
		return problem(c, fiber.StatusBadRequest, "invalid_cursor", "The page cursor is invalid")
	}
	cursor, err := database.GetCollection(keysCollection).Find(c.UserContext(), filter, options.Find().SetSort(bson.D{{Key: "created_at", Value: 1}, {Key: "_id", Value: 1}}).SetLimit(int64(limit+1)))
	if err != nil {
		return httpError(c, err, "Key list")
	}
	defer cursor.Close(c.UserContext())
	var keys []keyRecord
	if err := cursor.All(c.UserContext(), &keys); err != nil {
		return httpError(c, err, "Key list")
	}
	items, next := pageKeys(keys, limit)
	return c.JSON(fiber.Map{"items": items, "next_cursor": next})
}

func issueKey(c *fiber.Ctx) error {
	account, err := ownerAccount(c)
	if err != nil {
		return accountError(c, err)
	}
	appID, err := parseAppID(c)
	if err != nil {
		return notFound(c)
	}
	var request keyRequest
	if err := decodeBody(c, &request); err != nil {
		return problem(c, fiber.StatusBadRequest, "invalid_request", "Key label and scopes are required")
	}
	label, err := validateName(request.Label, 80)
	if err != nil {
		return problem(c, fiber.StatusBadRequest, "invalid_label", err.Error())
	}
	pepper, pepperErr := apiCredentialPepper()
	if pepperErr != nil || len(pepper) < 32 {
		return problem(c, fiber.StatusServiceUnavailable, "key_issuance_unavailable", "Developer key issuance is not configured")
	}
	now := time.Now().UTC()
	expiresAt, err := expiryFor(request.ExpiresInDays, now)
	if err != nil {
		return problem(c, fiber.StatusBadRequest, "invalid_expiry", err.Error())
	}
	_, key, secret, err := makeKey(account.ID, appID, label, request.Scopes, expiresAt)
	if err != nil {
		return problem(c, fiber.StatusBadRequest, "invalid_scopes", err.Error())
	}
	_, err = withAccountTransaction(c.UserContext(), account.ID, func(ctx mongo.SessionContext) (any, error) {
		var currentAccount accountRecord
		if err := database.GetCollection(accountsCollection).FindOne(ctx, bson.M{"_id": account.ID}).Decode(&currentAccount); err != nil {
			return nil, err
		}
		policy := tiers[effectiveTier(currentAccount)]
		var app appRecord
		if err := database.GetCollection(appsCollection).FindOne(ctx, bson.M{"_id": appID, "account_id": account.ID, "status": "active"}).Decode(&app); err != nil {
			return nil, err
		}
		key.Scopes, err = validateScopes(key.Scopes, app.Scopes)
		if err != nil {
			return nil, errInvalidScopes
		}
		count, err := database.GetCollection(keysCollection).CountDocuments(ctx, bson.M{"account_id": account.ID, "app_id": appID, "status": "active", "expires_at": bson.M{"$gt": now}})
		if err != nil {
			return nil, err
		}
		if count >= policy.KeysPerApp {
			return nil, errCapReached
		}
		if _, err := database.GetCollection(keysCollection).InsertOne(ctx, key); err != nil {
			return nil, err
		}
		return nil, audit(ctx, account.ID, account.Subject, "key.issued", key.PublicID)
	})
	if errors.Is(err, errCapReached) {
		return problem(c, fiber.StatusConflict, "key_cap_reached", "The app has reached its active key limit")
	}
	if errors.Is(err, errInvalidScopes) {
		return problem(c, fiber.StatusBadRequest, "invalid_scopes", "Key scopes must be a subset of the app scopes")
	}
	if errors.Is(err, mongo.ErrNoDocuments) {
		return notFound(c)
	}
	if err != nil {
		return httpError(c, err, "Key issuance")
	}
	c.Set(fiber.HeaderCacheControl, "no-store")
	return c.Status(fiber.StatusCreated).JSON(fiber.Map{"key": keyView(key), "secret": secret})
}

var errInvalidScopes = errors.New("key scopes must be a subset of app scopes")

func rotateKey(c *fiber.Ctx) error {
	account, err := ownerAccount(c)
	if err != nil {
		return accountError(c, err)
	}
	appID, err := parseAppID(c)
	if err != nil {
		return notFound(c)
	}
	publicID := c.Params("keyID")
	pepper, pepperErr := apiCredentialPepper()
	if pepperErr != nil || len(pepper) < 32 {
		return problem(c, fiber.StatusServiceUnavailable, "key_issuance_unavailable", "Developer key issuance is not configured")
	}
	var request struct {
		Label  string   `json:"label,omitempty"`
		Scopes []string `json:"scopes,omitempty"`
	}
	if len(c.Body()) > 0 {
		if err := decodeBody(c, &request); err != nil {
			return problem(c, fiber.StatusBadRequest, "invalid_request", "Rotation request is invalid")
		}
	}
	now := time.Now().UTC()
	secret, newKey, oldExpiry, err := rotateMaterial(c.UserContext(), account.ID, appID, publicID, request.Label, request.Scopes, account.Subject, now)
	if err != nil {
		if errors.Is(err, errKeyConflict) {
			return problem(c, fiber.StatusConflict, "rotation_conflict", "This key has already been rotated")
		}
		if errors.Is(err, errCapReached) {
			return problem(c, fiber.StatusConflict, "key_cap_reached", "The app has reached its temporary rotation key limit")
		}
		if errors.Is(err, errInvalidLabel) {
			return problem(c, fiber.StatusBadRequest, "invalid_label", "The key label must contain between 1 and 80 characters")
		}
		if errors.Is(err, mongo.ErrNoDocuments) {
			return notFound(c)
		}
		if errors.Is(err, errInvalidScopes) {
			return problem(c, fiber.StatusConflict, "scope_conflict", "The app no longer grants the key scopes")
		}
		return httpError(c, err, "Key rotation")
	}
	c.Set(fiber.HeaderCacheControl, "no-store")
	return c.Status(fiber.StatusCreated).JSON(fiber.Map{"key": keyView(newKey), "secret": secret, "old_key_expires_at": oldExpiry})
}

var errKeyConflict = errors.New("key cannot be rotated")
var errInvalidLabel = errors.New("invalid key label")

func rotateMaterial(ctx context.Context, accountID, appID primitive.ObjectID, publicID, requestedLabel string, requestedScopes []string, actor string, now time.Time) (string, keyRecord, time.Time, error) {
	var newSecret string
	var newKey keyRecord
	var oldExpiry time.Time
	_, err := withAccountTransaction(ctx, accountID, func(ctx mongo.SessionContext) (any, error) {
		var account accountRecord
		if err := database.GetCollection(accountsCollection).FindOne(ctx, bson.M{"_id": accountID}).Decode(&account); err != nil {
			return nil, err
		}
		keyLimit := tiers[effectiveTier(account)].KeysPerApp
		var old keyRecord
		if err := database.GetCollection(keysCollection).FindOne(ctx, bson.M{"public_id": publicID, "account_id": accountID, "app_id": appID}).Decode(&old); err != nil {
			return nil, err
		}
		if old.Status != "active" || !old.ExpiresAt.After(now) || old.ReplacedBy != "" {
			return nil, errKeyConflict
		}
		var app appRecord
		if err := database.GetCollection(appsCollection).FindOne(ctx, bson.M{"_id": appID, "account_id": accountID, "status": "active"}).Decode(&app); err != nil {
			return nil, err
		}
		scopes := old.Scopes
		if requestedScopes != nil {
			validatedScopes, scopeErr := validateScopes(requestedScopes, old.Scopes)
			if scopeErr != nil {
				return nil, errInvalidScopes
			}
			scopes = validatedScopes
		}
		if _, err := validateScopes(scopes, app.Scopes); err != nil {
			return nil, errInvalidScopes
		}
		count, err := database.GetCollection(keysCollection).CountDocuments(ctx, bson.M{"account_id": accountID, "app_id": appID, "status": "active", "expires_at": bson.M{"$gt": now}})
		if err != nil {
			return nil, err
		}
		if count >= keyLimit+1 {
			return nil, errCapReached
		}
		label := strings.TrimSpace(requestedLabel)
		if label == "" {
			label = rotatedKeyLabel(old.Label)
		}
		label, err = validateName(label, 80)
		if err != nil {
			return nil, errInvalidLabel
		}
		newKey, newSecret, err = createKeyRecord(accountID, appID, label, scopes, now.Add(90*24*time.Hour))
		if err != nil {
			return nil, err
		}
		oldExpiry = old.ExpiresAt
		deadline := now.Add(24 * time.Hour)
		if deadline.Before(oldExpiry) {
			oldExpiry = deadline
		}
		if _, err := database.GetCollection(keysCollection).UpdateOne(ctx, bson.M{"_id": old.ID, "replaced_by": bson.M{"$exists": false}}, bson.M{"$set": bson.M{"replaced_by": newKey.PublicID, "overlap_ends_at": oldExpiry, "expires_at": oldExpiry}}); err != nil {
			return nil, err
		}
		if _, err := database.GetCollection(keysCollection).InsertOne(ctx, newKey); err != nil {
			return nil, err
		}
		return nil, audit(ctx, accountID, actor, "key.rotated", old.PublicID)
	})
	return newSecret, newKey, oldExpiry, err
}

func revokeKey(c *fiber.Ctx) error {
	account, err := ownerAccount(c)
	if err != nil {
		return accountError(c, err)
	}
	appID, err := parseAppID(c)
	if err != nil {
		return notFound(c)
	}
	publicID := c.Params("keyID")
	_, err = withAccountTransaction(c.UserContext(), account.ID, func(ctx mongo.SessionContext) (any, error) {
		var key keyRecord
		if err := database.GetCollection(keysCollection).FindOne(ctx, bson.M{"public_id": publicID, "account_id": account.ID, "app_id": appID}).Decode(&key); err != nil {
			return nil, err
		}
		if key.Status == "revoked" {
			return nil, nil
		}
		now := time.Now().UTC()
		if _, err := database.GetCollection(keysCollection).UpdateOne(ctx, bson.M{"_id": key.ID}, bson.M{"$set": bson.M{"status": "revoked", "revoked_at": now}}); err != nil {
			return nil, err
		}
		return nil, audit(ctx, account.ID, account.Subject, "key.revoked", publicID)
	})
	if errors.Is(err, mongo.ErrNoDocuments) {
		return notFound(c)
	}
	if err != nil {
		return httpError(c, err, "Key revocation")
	}
	return c.SendStatus(fiber.StatusNoContent)
}

func makeKey(accountID, appID primitive.ObjectID, label string, requestedScopes []string, expiresAt time.Time) (string, keyRecord, string, error) {
	key, secret, err := createKeyRecord(accountID, appID, label, requestedScopes, expiresAt)
	return key.PublicID, key, secret, err
}

func createKeyRecord(accountID, appID primitive.ObjectID, label string, scopes []string, expiresAt time.Time) (keyRecord, string, error) {
	validScopes, err := validateScopes(scopes, freeScopes)
	if err != nil {
		return keyRecord{}, "", err
	}
	lookup := make([]byte, 12)
	secretBytes := make([]byte, 32)
	if _, err := rand.Read(lookup); err != nil {
		return keyRecord{}, "", err
	}
	if _, err := rand.Read(secretBytes); err != nil {
		return keyRecord{}, "", err
	}
	publicID := base64.RawURLEncoding.EncodeToString(lookup)
	secretPart := base64.RawURLEncoding.EncodeToString(secretBytes)
	secret := "trv_live_" + publicID + "." + secretPart
	version := apiCredentialPepperVersion()
	pepper, err := apiCredentialPepperFor(version)
	if err != nil {
		return keyRecord{}, "", err
	}
	if version < 1 || len(pepper) < 32 {
		return keyRecord{}, "", errors.New("developer key issuance is not configured")
	}
	mac := hmac.New(sha256.New, pepper)
	_, _ = mac.Write([]byte(secret))
	now := time.Now().UTC()
	return keyRecord{PublicID: publicID, AccountID: accountID, AppID: appID, Label: label, Scopes: validScopes, Digest: mac.Sum(nil), DigestVer: version, Status: "active", CreatedAt: now, ExpiresAt: expiresAt}, secret, nil
}

func rotatedKeyLabel(label string) string {
	const suffix = " (rotated)"
	maxPrefixBytes := 80 - len(suffix)
	if len(label) <= maxPrefixBytes {
		return strings.TrimSpace(label) + suffix
	}
	prefix := label[:maxPrefixBytes]
	for len(prefix) > 0 && !utf8.ValidString(prefix) {
		prefix = prefix[:len(prefix)-1]
	}
	return strings.TrimSpace(prefix) + suffix
}

func expiryFor(days int, now time.Time) (time.Time, error) {
	if days == 0 {
		days = 90
	}
	if days < 1 || days > 365 {
		return time.Time{}, fmt.Errorf("expires_in_days must be between 1 and 365")
	}
	return now.Add(time.Duration(days) * 24 * time.Hour), nil
}

func pageKeys(keys []keyRecord, limit int) ([]keyResponse, string) {
	more := len(keys) > limit
	if more {
		keys = keys[:limit]
	}
	items := make([]keyResponse, 0, len(keys))
	for _, key := range keys {
		items = append(items, keyView(key))
	}
	if !more || len(keys) == 0 {
		return items, ""
	}
	return items, encodeCursor(pageCursor{CreatedAt: keys[len(keys)-1].CreatedAt, ID: keys[len(keys)-1].ID.Hex()})
}
