package developerapi

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

type authenticatedKey struct {
	Account accountRecord
	App     appRecord
	Key     keyRecord
}

func TransportMiddleware() fiber.Handler {
	return func(c *fiber.Ctx) error {
		requestStartedAt := time.Now().UTC()
		if containsCredentialMarker(c.Path()) {
			return problem(c, fiber.StatusBadRequest, "credential_in_url", "Developer API keys must be sent in the Authorization header")
		}
		if queryContainsCredential(c) {
			return problem(c, fiber.StatusBadRequest, "credential_in_url", "Developer API keys must be sent in the Authorization header")
		}
		operation := matchOperation(c.Method(), c.Path())
		sharedTransport := IsSharedTransportPath(c.Path())
		headers := c.Context().Request.Header.PeekAll("Authorization")
		if len(headers) == 0 {
			if sharedTransport {
				browserOperation := matchBrowserOperation(c.Method(), c.Path())
				if browserOperation == nil {
					return problem(c, fiber.StatusUnauthorized, "browser_operation_not_allowed", "This transport operation is not available to the WebUI session")
				}
				return browserTransportRequest(c, browserOperation)
			}
			return c.Next()
		}
		if len(headers) != 1 {
			return problem(c, fiber.StatusUnauthorized, "invalid_credential", "A single bearer credential is required")
		}
		c.Set(fiber.HeaderCacheControl, "private, no-store")
		parts := strings.Fields(string(headers[0]))
		if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
			if sharedTransport {
				return problem(c, fiber.StatusUnauthorized, "invalid_credential", "A bearer credential is required")
			}
			return c.Next()
		}
		if !strings.HasPrefix(parts[1], "trv_live_") {
			if sharedTransport {
				return problem(c, fiber.StatusUnauthorized, "invalid_credential", "The bearer credential is invalid")
			}
			return c.Next()
		}
		if len(parts[1]) > 256 {
			return problem(c, fiber.StatusUnauthorized, "invalid_credential", "The bearer credential is invalid")
		}
		if c.Method() == fiber.MethodGet && c.Path() == "/core/openapi.json" {
			return c.Next()
		}
		if operation == nil {
			return problem(c, fiber.StatusUnauthorized, "invalid_credential", "This credential is not accepted on this route")
		}
		identity, err := authenticateKey(c, parts[1])
		if errors.Is(err, mongo.ErrNoDocuments) || errors.Is(err, errCredentialInvalid) {
			return problem(c, fiber.StatusUnauthorized, "invalid_credential", "The bearer credential is invalid")
		}
		if err != nil {
			return problem(c, fiber.StatusServiceUnavailable, "credential_store_unavailable", "Credential verification is temporarily unavailable")
		}
		if !contains(identity.Key.Scopes, operation.Scope) || !contains(identity.App.Scopes, operation.Scope) || !contains(identity.Account.Scopes, operation.Scope) {
			return problem(c, fiber.StatusForbidden, "insufficient_scope", "The key does not grant this operation")
		}
		if err := validatePublicRequest(c, operation); err != nil {
			return problem(c, fiber.StatusBadRequest, "invalid_request", err.Error())
		}
		releaseCapacity, acquired := acquireTransportCapacity(operation.Group)
		if !acquired {
			recordUsage(identity, operation, "admission_failure", 0, "", requestStartedAt)
			return problem(c, fiber.StatusServiceUnavailable, "capacity_unavailable", "The transport service is at its request capacity")
		}
		defer releaseCapacity()
		tier := effectiveTier(identity.Account)
		decision, err := admit(identity.Account.ID.Hex(), tier, identity.Account.QuotaRevision, operation)
		if errors.Is(err, errQuotaPolicyStale) {
			refreshed, refreshErr := authenticateKey(c, parts[1])
			if errors.Is(refreshErr, mongo.ErrNoDocuments) || errors.Is(refreshErr, errCredentialInvalid) {
				return problem(c, fiber.StatusUnauthorized, "invalid_credential", "The bearer credential is invalid")
			}
			if refreshErr != nil {
				return problem(c, fiber.StatusServiceUnavailable, "credential_store_unavailable", "Credential verification is temporarily unavailable")
			}
			identity = refreshed
			tier = effectiveTier(identity.Account)
			decision, err = admit(identity.Account.ID.Hex(), tier, identity.Account.QuotaRevision, operation)
		}
		if err != nil {
			recordUsage(identity, operation, "admission_failure", 0, "", requestStartedAt)
			if errors.Is(err, errQuotaPolicyStale) {
				return problem(c, fiber.StatusServiceUnavailable, "quota_policy_changed", "Quota policy changed during this request; retry it")
			}
			return problem(c, fiber.StatusServiceUnavailable, "quota_unavailable", "Quota enforcement is temporarily unavailable")
		}
		limit := operationLimit(tier, operation)
		remaining := decision.AvailableRequests
		c.Set("Travigo-RateLimit-Limit", strconv.FormatInt(limit, 10))
		c.Set("Travigo-RateLimit-Remaining", strconv.FormatInt(remaining, 10))
		if !decision.Admitted {
			if decision.RetryAfterSeconds < 1 {
				decision.RetryAfterSeconds = 1
			}
			c.Set(fiber.HeaderRetryAfter, strconv.FormatInt(decision.RetryAfterSeconds, 10))
			recordUsage(identity, operation, "throttled", 0, "", requestStartedAt)
			return problem(c, fiber.StatusTooManyRequests, "rate_limit_exceeded", "The account quota for this operation has been reached")
		}
		c.Locals("developer_account_id", identity.Account.ID.Hex())
		c.Locals("developer_app_id", identity.App.ID.Hex())
		c.Locals("developer_key_id", identity.Key.PublicID)
		c.Locals("developer_operation_id", operation.ID)
		err = c.Next()
		handlerErrors := int64(0)
		statusCode := c.Response().StatusCode()
		if err != nil && statusCode < 400 {
			statusCode = fiber.StatusInternalServerError
		}
		if statusCode >= 500 {
			handlerErrors = 1
		}
		recordUsage(identity, operation, "admitted", handlerErrors, usageStatusClass(statusCode), requestStartedAt)
		return err
	}
}

func queryContainsCredential(c *fiber.Ctx) bool {
	found := false
	c.Context().QueryArgs().VisitAll(func(key, value []byte) {
		if containsCredentialMarker(string(key)) || containsCredentialMarker(string(value)) {
			found = true
		}
	})
	return found
}

func containsCredentialMarker(value string) bool {
	for range 3 {
		if strings.Contains(strings.ToLower(value), "trv_live_") {
			return true
		}
		decoded, err := url.QueryUnescape(value)
		if err != nil || decoded == value {
			decoded, err = url.PathUnescape(value)
		}
		if err != nil || decoded == value {
			break
		}
		value = decoded
	}
	return strings.Contains(strings.ToLower(value), "trv_live_")
}

var errCredentialInvalid = errors.New("invalid developer API credential")

func authenticateKey(c *fiber.Ctx, credential string) (*authenticatedKey, error) {
	parts := strings.Split(credential, ".")
	if len(parts) != 2 || len(parts[0]) < len("trv_live_")+8 || len(parts[0]) > 64 || len(parts[1]) < 40 || len(parts[1]) > 64 {
		return nil, errCredentialInvalid
	}
	if _, err := base64.RawURLEncoding.DecodeString(parts[0][len("trv_live_"):]); err != nil {
		return nil, errCredentialInvalid
	}
	if _, err := base64.RawURLEncoding.DecodeString(parts[1]); err != nil {
		return nil, errCredentialInvalid
	}
	var key keyRecord
	err := primaryCollection(keysCollection).FindOne(c.UserContext(), bson.M{"public_id": parts[0][len("trv_live_"):]}).Decode(&key)
	if err != nil {
		return nil, err
	}
	pepper := apiCredentialPepperFor(key.DigestVer)
	if len(pepper) < 32 {
		return nil, fmt.Errorf("developer key pepper version %d is not configured", key.DigestVer)
	}
	mac := hmac.New(sha256.New, pepper)
	_, _ = mac.Write([]byte(credential))
	if !hmac.Equal(mac.Sum(nil), key.Digest) || key.Status != "active" || !key.ExpiresAt.After(time.Now().UTC()) {
		return nil, errCredentialInvalid
	}
	var app appRecord
	if err := primaryCollection(appsCollection).FindOne(c.UserContext(), bson.M{"_id": key.AppID, "account_id": key.AccountID}).Decode(&app); err != nil {
		return nil, err
	}
	var account accountRecord
	if err := primaryCollection(accountsCollection).FindOne(c.UserContext(), bson.M{"_id": key.AccountID}).Decode(&account); err != nil {
		return nil, err
	}
	if err := refreshExpiredPlanOverride(c.UserContext(), &account); err != nil {
		return nil, err
	}
	if app.Status != "active" || account.Status != "active" {
		return nil, errCredentialInvalid
	}
	return &authenticatedKey{Account: account, App: app, Key: key}, nil
}

func contains(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func operationLimit(tier string, operation *operationPolicy) int64 {
	policy, ok := tiers[tier]
	if !ok {
		return 0
	}
	group := policy.Groups[operation.Group]
	limit := group.Burst
	if total := policy.TotalBurst / operation.Cost; total < limit {
		limit = total
	}
	return limit
}

func usageStatusClass(status int) string {
	if status < 100 {
		return "unknown"
	}
	return fmt.Sprintf("%dxx", status/100)
}

func recordUsage(identity *authenticatedKey, operation *operationPolicy, outcome string, handlerErrors int64, statusClass string, requestStartedAt time.Time) {
	now := time.Now().UTC()
	event := usageEvent{
		AccountID: identity.Account.ID, AppID: identity.App.ID, KeyID: identity.Key.PublicID,
		KeyObjectID: identity.Key.ID, OperationID: operation.ID, Outcome: outcome, StatusClass: statusClass,
		Hour: requestStartedAt.Truncate(time.Hour), Requests: 1, HandlerErrors: handlerErrors, RecordedAt: now,
	}
	if outcome == "admitted" {
		event.Units = operation.Cost
		event.LastUsedAt = requestStartedAt
	}
	queueUsage(event)
}
