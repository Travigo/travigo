package developerapi

import (
	"crypto/hmac"

	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"slices"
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

// CheckCredentials applies to every route, including non-transport endpoints.
func CheckCredentials(c *fiber.Ctx) error {
	if containsCredentialMarker(c.Path()) || queryContainsCredential(c) {
		return problem(c, 400, "credential_in_url", "Developer API keys must be sent in the Authorization header")
	}
	headers := c.Context().Request.Header.PeekAll("Authorization")
	if len(headers) > 1 {
		return invalidCredential(c)
	}
	if len(headers) == 1 {
		c.Set(fiber.HeaderCacheControl, "private, no-store")
	}
	return c.Next()
}

// RejectAppKeys is installed after the transport allowlist and public specification.
func RejectAppKeys(c *fiber.Ctx) error {
	if strings.HasPrefix(Bearer(c), "trv_live_") {
		return invalidCredential(c)
	}
	return c.Next()
}

func Bearer(c *fiber.Ctx) string {
	values := c.Context().Request.Header.PeekAll("Authorization")
	if len(values) != 1 {
		return ""
	}
	parts := strings.Fields(string(values[0]))
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") || len(parts[1]) > 8192 {
		return ""
	}
	return parts[1]
}

func invalidCredential(c *fiber.Ctx) error {
	return problem(c, 401, "invalid_credential", "The bearer credential is invalid")
}

func setRateHeaders(c *fiber.Ctx, limit int64, result admissionResult) {
	c.Set("Travigo-RateLimit-Limit", strconv.FormatInt(limit, 10))
	c.Set("Travigo-RateLimit-Remaining", strconv.FormatInt(result.AvailableRequests, 10))
	if !result.Admitted {
		c.Set(fiber.HeaderRetryAfter, strconv.FormatInt(max(1, result.RetryAfterSeconds), 10))
	}
}

func transport(operation *operationPolicy) fiber.Handler {
	return func(c *fiber.Ctx) error {
		if c.Method() != fiber.MethodGet {
			return invalidCredential(c)
		}
		preparePublicTransportRequest(c, operation)
		if len(c.Context().Request.Header.PeekAll("Authorization")) == 0 {
			return browserTransportRequest(c, operation)
		}
		token := Bearer(c)
		if operation.Scope == "" || !strings.HasPrefix(token, "trv_live_") || len(token) > 256 {
			return invalidCredential(c)
		}
		return keyRequestHandler(c, operation, func() (*authenticatedKey, error) { return authenticateKey(c, token) })
	}
}

func keyRequestHandler(c *fiber.Ctx, operation *operationPolicy, authenticate func() (*authenticatedKey, error)) error {
	requestStartedAt := time.Now().UTC()
	for attempt := 0; ; attempt++ {
		identity, err := authenticate()
		if errors.Is(err, mongo.ErrNoDocuments) || errors.Is(err, errCredentialInvalid) {
			return invalidCredential(c)
		}
		if err != nil {
			return problem(c, 503, "credential_store_unavailable", "Credential verification is temporarily unavailable")
		}
		if !slices.Contains(identity.Key.Scopes, operation.Scope) || !slices.Contains(identity.App.Scopes, operation.Scope) || !slices.Contains(identity.Account.Scopes, operation.Scope) {
			return problem(c, 403, "insufficient_scope", "The key does not grant this operation")
		}
		release, ok := acquireTransportCapacity(operation.Group)
		if !ok {
			recordUsage(identity, operation, "admission_failure", 0, "", requestStartedAt)
			return problem(c, 503, "capacity_unavailable", "The transport service is at its request capacity")
		}
		tier := effectiveTier(identity.Account)
		decision, err := admit(identity.Account.ID.Hex(), tier, identity.Account.QuotaRevision, operation)
		if errors.Is(err, errQuotaPolicyStale) && attempt == 0 {
			release()
			continue
		}
		defer release()
		if err != nil {
			recordUsage(identity, operation, "admission_failure", 0, "", requestStartedAt)
			if errors.Is(err, errQuotaPolicyStale) {
				return problem(c, 503, "quota_policy_changed", "Quota policy changed during this request; retry it")
			}
			return problem(c, 503, "quota_unavailable", "Quota enforcement is temporarily unavailable")
		}
		setRateHeaders(c, operationLimit(tier, operation), decision)
		if !decision.Admitted {
			recordUsage(identity, operation, "throttled", 0, "", requestStartedAt)
			return problem(c, 429, "rate_limit_exceeded", "The account quota for this operation has been reached")
		}
		c.Locals("developer_account_id", identity.Account.ID.Hex())
		c.Locals("developer_app_id", identity.App.ID.Hex())
		c.Locals("developer_key_id", identity.Key.PublicID)
		c.Locals("developer_operation_id", operation.ID)
		err = c.Next()
		handlerErrors := int64(0)
		statusCode := c.Response().StatusCode()
		if err != nil {
			err = c.App().ErrorHandler(c, err)
			statusCode = c.Response().StatusCode()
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

func (signer keySigner) valid(key keyRecord, credential string, now time.Time) bool {
	return key.DigestVer == signer.version && hmac.Equal(signer.digest(credential), key.Digest) && key.Status == "active" && key.ExpiresAt.After(now)
}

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
	signer, err := signerFor(key.DigestVer)
	if err != nil {
		return nil, err
	}
	if !signer.valid(key, credential, time.Now()) {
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
	key := usageDimension{AccountID: identity.Account.ID, AppID: identity.App.ID, KeyID: identity.Key.PublicID, OperationID: operation.ID, Outcome: outcome, StatusClass: statusClass, Hour: requestStartedAt.Truncate(time.Hour)}
	var units int64
	if outcome == "admitted" {
		units = operation.Cost
	}
	usage.add(key, identity.Key.ID, units, handlerErrors, requestStartedAt)
}
