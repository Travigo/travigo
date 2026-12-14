package developerapi

import (
	"encoding/json"
	"io"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gofiber/fiber/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"github.com/travigo/travigo/pkg/redis_client"
)

func TestOpenAPIPolicy(t *testing.T) {
	var spec struct {
		Paths map[string]map[string]struct {
			ID    string `json:"operationId"`
			Scope string `json:"x-required-scope"`
			Group string `json:"x-quota-group"`
			Cost  int64  `json:"x-cost-units"`
		}
	}
	require.NoError(t, json.Unmarshal(openAPIDocument, &spec))
	documented := map[string]operationPolicy{}
	for _, path := range spec.Paths {
		op := path["get"]
		require.NotContains(t, documented, op.ID)
		documented[op.ID] = operationPolicy{ID: op.ID, Scope: op.Scope, Group: op.Group, Cost: op.Cost}
	}
	for _, op := range operations {
		require.Positive(t, op.Cost)
		require.Contains(t, capacities(), op.Group)
		if op.Scope == "" {
			require.NotContains(t, documented, op.ID)
			continue
		}
		require.Contains(t, freeScopes, op.Scope)
		require.Equal(t, op, documented[op.ID])
		delete(documented, op.ID)
		for tier, plan := range tiers {
			require.Positive(t, plan.Groups[op.Group].Rate, tier)
			require.Positive(t, operationLimit(tier, &op), tier)
		}
	}
	require.Empty(t, documented)
}

func quotaRedis(t *testing.T) *miniredis.Miniredis {
	server := miniredis.RunT(t)
	server.SetTime(time.Unix(1700000000, 0))
	previous := redis_client.AdmissionClient
	client := redis.NewClient(&redis.Options{Addr: server.Addr(), MaxRetries: -1})
	redis_client.AdmissionClient = client
	t.Cleanup(func() { client.Close(); redis_client.AdmissionClient = previous })
	return server
}

func TestAtomicQuotaAndReadOnlySnapshot(t *testing.T) {
	server := quotaRedis(t)
	op := &operationPolicy{Group: "planner", Cost: 5}
	_, err := readQuotaSnapshot("account", "free", 2)
	require.NoError(t, err)
	require.Empty(t, server.Keys())
	first, err := admit("account", "free", 2, op)
	require.NoError(t, err)
	require.True(t, first.Admitted)
	denied, err := admit("account", "free", 2, op)
	require.NoError(t, err)
	require.False(t, denied.Admitted)
	require.EqualValues(t, 10, denied.RetryAfterSeconds)
	snapshot, err := readQuotaSnapshot("account", "free", 2)
	require.NoError(t, err)
	require.EqualValues(t, 7, snapshot["total_units_remaining"])
	require.Len(t, server.Keys(), 2)
	_, err = admit("account", "free", 1, op)
	require.ErrorIs(t, err, errQuotaPolicyStale)
	_, err = readQuotaSnapshot("account", "free", 1)
	require.ErrorIs(t, err, errQuotaPolicyStale)
	server.SetTime(time.Unix(1700000010, 0))
	next, err := admit("account", "free", 2, op)
	require.NoError(t, err)
	require.True(t, next.Admitted)
}

func TestAdmissionRefreshRechecksScope(t *testing.T) {
	quotaRedis(t)
	op := &operationPolicy{ID: "stops.get", Scope: "stops:read", Group: "lookups", Cost: 1}
	scopes := []string{op.Scope}
	id := &authenticatedKey{Account: accountRecord{Tier: "free", Scopes: scopes, QuotaRevision: 1}, App: appRecord{Scopes: scopes}, Key: keyRecord{Scopes: scopes}}
	_, err := admit(id.Account.ID.Hex(), "free", 2, op)
	require.NoError(t, err)
	calls := 0
	app := fiber.New()
	app.Get("/", func(c *fiber.Ctx) error {
		return keyRequestHandler(c, op, func() (*authenticatedKey, error) {
			calls++
			if calls == 2 {
				id.App.Scopes = nil
				id.Account.QuotaRevision = 2
			}
			return id, nil
		})
	}, func(c *fiber.Ctx) error { return c.SendStatus(204) })
	res, err := app.Test(httptest.NewRequest("GET", "/", nil))
	require.NoError(t, err)
	defer res.Body.Close()
	require.Equal(t, 403, res.StatusCode)
	require.Equal(t, 2, calls)
}

func TestBrowserRateLimitsAndPlannerCeilings(t *testing.T) {
	quotaRedis(t)
	app := fiber.New()
	Get(app, "/plan", "planner.plan", func(c *fiber.Ctx) error {
		return c.SendString(c.Query("max_search_seconds") + ":" + c.Query("isllm") + ":" + c.Query("force_refresh"))
	})
	for i := range 3 {
		r := httptest.NewRequest("GET", "/plan?max_search_seconds=99&isllm=true&force_refresh=true", nil)
		r.Header.Set("X-Travigo-Session-ID", "tab")
		res, err := app.Test(r)
		require.NoError(t, err)
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		require.NoError(t, err)
		if i < 2 {
			require.Equal(t, 200, res.StatusCode)
			require.Equal(t, "5::", string(body))
		} else {
			require.Equal(t, 429, res.StatusCode)
			require.Equal(t, "2", res.Header.Get("Retry-After"))
			require.Equal(t, "0", res.Header.Get("Travigo-RateLimit-Remaining"))
		}
	}
}

func TestMCPAdmission(t *testing.T) {
	store := quotaRedis(t)
	for _, op := range []string{"stops.list", "unknown"} {
		_, _, err := AdmitMCP("alice", op)
		require.Error(t, err)
	}
	_, _, err := AdmitMCP("", "planner.plan")
	require.Error(t, err)
	for _, user := range []string{"alice", "bob"} {
		release, delay, err := AdmitMCP(user, "planner.plan")
		require.NoError(t, err)
		require.Zero(t, delay)
		release()
		_, delay, err = AdmitMCP(user, "planner.plan")
		require.NoError(t, err)
		require.Positive(t, delay)
		require.True(t, store.Exists("travigo:mcp:quota:{"+user+"}:planner"))
	}
}
