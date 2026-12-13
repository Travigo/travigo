package developerapi

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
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

func listKeys(c *fiber.Ctx, account *accountRecord) error {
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

func issueKey(c *fiber.Ctx, account *accountRecord) error {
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
	signer, pepperErr := signerFor(apiCredentialPepperVersion())
	if pepperErr != nil {
		return problem(c, fiber.StatusServiceUnavailable, "key_issuance_unavailable", "Developer key issuance is not configured")
	}
	now := time.Now().UTC()
	expiresAt, err := expiryFor(request.ExpiresInDays, now)
	if err != nil {
		return problem(c, fiber.StatusBadRequest, "invalid_expiry", err.Error())
	}
	key, secret, err := signer.createKeyRecord(account.ID, appID, label, request.Scopes, expiresAt)
	if err != nil {
		return problem(c, fiber.StatusBadRequest, "invalid_scopes", err.Error())
	}
	err = withAccountTransaction(c.UserContext(), account.ID, func(ctx mongo.SessionContext, currentAccount accountRecord) error {
		if err := checkKeyGrant(ctx, currentAccount, appID, key.Scopes, now, false); err != nil {
			return err
		}
		if _, err := database.GetCollection(keysCollection).InsertOne(ctx, key); err != nil {
			return err
		}
		return audit(ctx, account.ID, account.Subject, "key.issued", key.PublicID)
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

// Check the live grants and cap while the owning account is locked for this transaction.
func checkKeyGrant(ctx mongo.SessionContext, account accountRecord, appID primitive.ObjectID, scopes []string, now time.Time, rotating bool) error {
	var app appRecord
	if err := database.GetCollection(appsCollection).FindOne(ctx, bson.M{"_id": appID, "account_id": account.ID, "status": "active"}).Decode(&app); err != nil {
		return err
	}
	if len(scopes) == 0 {
		return errInvalidScopes
	}
	for _, scope := range scopes {
		if !slices.Contains(account.Scopes, scope) || !slices.Contains(app.Scopes, scope) {
			return errInvalidScopes
		}
	}
	limit := tiers[effectiveTier(account)].KeysPerApp
	if rotating {
		limit++
	}
	count, err := database.GetCollection(keysCollection).CountDocuments(ctx, bson.M{"account_id": account.ID, "app_id": appID, "status": "active", "expires_at": bson.M{"$gt": now}})
	if err != nil {
		return err
	}
	if count >= limit {
		return errCapReached
	}
	return nil
}

var errInvalidScopes = errors.New("key scopes must be a subset of app scopes")

func rotateKey(c *fiber.Ctx, account *accountRecord) error {
	appID, err := parseAppID(c)
	if err != nil {
		return notFound(c)
	}
	publicID := c.Params("keyID")
	signer, pepperErr := signerFor(apiCredentialPepperVersion())
	if pepperErr != nil {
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
	secret, newKey, oldExpiry, err := signer.rotateMaterial(c.UserContext(), account.ID, appID, publicID, request.Label, request.Scopes, account.Subject, now)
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

func (signer keySigner) rotateMaterial(ctx context.Context, accountID, appID primitive.ObjectID, publicID, requestedLabel string, requestedScopes []string, actor string, now time.Time) (string, keyRecord, time.Time, error) {
	var newSecret string
	var newKey keyRecord
	var oldExpiry time.Time
	err := withAccountTransaction(ctx, accountID, func(ctx mongo.SessionContext, account accountRecord) error {
		var old keyRecord
		if err := database.GetCollection(keysCollection).FindOne(ctx, bson.M{"public_id": publicID, "account_id": accountID, "app_id": appID}).Decode(&old); err != nil {
			return err
		}
		if old.Status != "active" || !old.ExpiresAt.After(now) || old.ReplacedBy != "" {
			return errKeyConflict
		}
		scopes := old.Scopes
		if requestedScopes != nil {
			validatedScopes, scopeErr := validateScopes(requestedScopes, old.Scopes)
			if scopeErr != nil {
				return errInvalidScopes
			}
			scopes = validatedScopes
		}
		if err := checkKeyGrant(ctx, account, appID, scopes, now, true); err != nil {
			return err
		}
		label := strings.TrimSpace(requestedLabel)
		if label == "" {
			label = rotatedKeyLabel(old.Label)
		}
		label, err := validateName(label, 80)
		if err != nil {
			return errInvalidLabel
		}
		newKey, newSecret, err = signer.createKeyRecord(accountID, appID, label, scopes, now.Add(90*24*time.Hour))
		if err != nil {
			return err
		}
		oldExpiry = old.ExpiresAt
		deadline := now.Add(24 * time.Hour)
		if deadline.Before(oldExpiry) {
			oldExpiry = deadline
		}
		result, err := database.GetCollection(keysCollection).UpdateOne(ctx, bson.M{"_id": old.ID, "replaced_by": bson.M{"$exists": false}}, bson.M{"$set": bson.M{"replaced_by": newKey.PublicID, "overlap_ends_at": oldExpiry, "expires_at": oldExpiry}})
		if err != nil {
			return err
		}
		if result.MatchedCount != 1 {
			return errKeyConflict
		}
		if _, err := database.GetCollection(keysCollection).InsertOne(ctx, newKey); err != nil {
			return err
		}
		return audit(ctx, accountID, actor, "key.rotated", old.PublicID)
	})
	if err != nil {
		return "", keyRecord{}, time.Time{}, err
	}
	return newSecret, newKey, oldExpiry, nil
}

func revokeKey(c *fiber.Ctx, account *accountRecord) error {
	appID, err := parseAppID(c)
	if err != nil {
		return notFound(c)
	}
	publicID := c.Params("keyID")
	err = withAccountTransaction(c.UserContext(), account.ID, func(ctx mongo.SessionContext, _ accountRecord) error {
		var key keyRecord
		if err := database.GetCollection(keysCollection).FindOne(ctx, bson.M{"public_id": publicID, "account_id": account.ID, "app_id": appID}).Decode(&key); err != nil {
			return err
		}
		if key.Status == "revoked" {
			return nil
		}
		now := time.Now().UTC()
		if _, err := database.GetCollection(keysCollection).UpdateOne(ctx, bson.M{"_id": key.ID}, bson.M{"$set": bson.M{"status": "revoked", "revoked_at": now}}); err != nil {
			return err
		}
		return audit(ctx, account.ID, account.Subject, "key.revoked", publicID)
	})
	if errors.Is(err, mongo.ErrNoDocuments) {
		return notFound(c)
	}
	if err != nil {
		return httpError(c, err, "Key revocation")
	}
	return c.SendStatus(fiber.StatusNoContent)
}

func (signer keySigner) digest(secret string) []byte {
	mac := hmac.New(sha256.New, signer.pepper)
	mac.Write([]byte(secret))
	return mac.Sum(nil)
}

func (signer keySigner) createKeyRecord(accountID, appID primitive.ObjectID, label string, scopes []string, expiresAt time.Time) (keyRecord, string, error) {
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
	now := time.Now().UTC()
	return keyRecord{PublicID: publicID, AccountID: accountID, AppID: appID, Label: label, Scopes: validScopes, Digest: signer.digest(secret), DigestVer: signer.version, Status: "active", CreatedAt: now, ExpiresAt: expiresAt}, secret, nil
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
