package developerapi

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/redis_client"
)

const creditsPerToken = 60000

type operationPolicy struct {
	ID    string
	Scope string
	Group string
	Cost  int64
}

var operations = []operationPolicy{
	{ID: "stops.search", Scope: "stops:read", Group: "lookups", Cost: 1},
	{ID: "stops.get", Scope: "stops:read", Group: "lookups", Cost: 1},
	{ID: "stops.departures", Scope: "boards:read", Group: "boards", Cost: 2},
	{ID: "stops.arrivals", Scope: "boards:read", Group: "boards", Cost: 2},
	{ID: "services.get", Scope: "services:read", Group: "lookups", Cost: 1},
	{ID: "operators.get", Scope: "services:read", Group: "lookups", Cost: 1},
	{ID: "journeys.get", Scope: "journeys:read", Group: "lookups", Cost: 1},
	{ID: "realtime_journeys.get", Scope: "journeys:read", Group: "realtime", Cost: 2},
	{ID: "service_alerts.stop", Scope: "alerts:read", Group: "lookups", Cost: 1},
	{ID: "service_alerts.matching", Scope: "alerts:read", Group: "lookups", Cost: 1},
	{ID: "planner.plan", Scope: "planner:read", Group: "planner", Cost: 5},

	// Operations without a scope are available only as public browser reads.
	{ID: "stops.list", Group: "lookups", Cost: 1},
	{ID: "stops.detailed", Group: "lookups", Cost: 1},
	{ID: "stops.osm", Group: "lookups", Cost: 1},
	{ID: "stop_groups.get", Group: "lookups", Cost: 1},
	{ID: "operators.list", Group: "lookups", Cost: 1},
	{ID: "operators.services", Group: "lookups", Cost: 1},
	{ID: "operator_groups.get", Group: "lookups", Cost: 1},
	{ID: "journeys.door_side", Group: "lookups", Cost: 1},
	{ID: "realtime_journeys.list", Group: "realtime", Cost: 1},
}

type groupPolicy struct {
	Rate  int64 `json:"requests_per_minute"`
	Burst int64 `json:"burst"`
}

type tierPolicy struct {
	TotalRate  int64
	TotalBurst int64
	AppCap     int64
	KeysPerApp int64
	Groups     map[string]groupPolicy
}

var tiers = map[string]tierPolicy{
	"free": {
		TotalRate: 120, TotalBurst: 12, AppCap: 3, KeysPerApp: 3,
		Groups: map[string]groupPolicy{
			"lookups": {Rate: 90, Burst: 9}, "boards": {Rate: 24, Burst: 3},
			"realtime": {Rate: 30, Burst: 3}, "planner": {Rate: 6, Burst: 1},
		},
	},
	"pro": {
		TotalRate: 1200, TotalBurst: 120, AppCap: 10, KeysPerApp: 10,
		Groups: map[string]groupPolicy{
			"lookups": {Rate: 900, Burst: 90}, "boards": {Rate: 240, Burst: 24},
			"realtime": {Rate: 300, Burst: 30}, "planner": {Rate: 60, Burst: 6},
		},
	},
	"partner": {
		TotalRate: 6000, TotalBurst: 600, AppCap: 50, KeysPerApp: 50,
		Groups: map[string]groupPolicy{
			"lookups": {Rate: 4500, Burst: 450}, "boards": {Rate: 1200, Burst: 120},
			"realtime": {Rate: 1500, Burst: 150}, "planner": {Rate: 300, Burst: 30},
		},
	},
}

var freeScopes = []string{"stops:read", "services:read", "boards:read", "journeys:read", "alerts:read", "planner:read"}

// Get binds admission to the exact route chosen by Fiber. An empty scope
// designates a browser-only operation.
func Get(router fiber.Router, path, id string, handler fiber.Handler) {
	for _, op := range operations {
		if op.ID == id {
			if op.Scope == "" {
				id = "browser." + id
			}
			router.Get(path, transport(&op), handler).Name(id)
			return
		}
	}
	panic("unknown transport operation: " + id)
}

var admissionScript = redis.NewScript(`
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local credits = tonumber(ARGV[1])
local bucketCount = tonumber(ARGV[2])
local function refill(key, rate, burst, revision)
  local capacity = burst * credits
  local values = redis.call('HMGET', key, 'balance', 'updated', 'policy_revision')
  local balance = tonumber(values[1])
  local updated = tonumber(values[2])
  local storedRevision = tonumber(values[3]) or 0
  if storedRevision > revision then return nil end
  if balance == nil then balance = capacity end
  if updated == nil then updated = now end
  if storedRevision < revision then
    balance = math.min(balance, capacity)
    updated = now
  end
  local elapsed = math.max(0, math.min(now - updated, math.ceil(capacity * 60000 / (rate * credits))))
  balance = math.min(capacity, balance + elapsed * rate * credits / 60000)
  return balance, capacity, rate * credits / 60000
end
local balances = {}
local capacities = {}
local perMs = {}
local costs = {}
local waitMs = 0
for i = 1, bucketCount do
  local argument = 3 + ((i - 1) * 4)
  local revision = tonumber(ARGV[argument + 3])
  local balance, capacity, ratePerMs = refill(KEYS[i], tonumber(ARGV[argument]), tonumber(ARGV[argument + 1]), revision)
  if balance == nil then return {-1, 0} end
  local cost = tonumber(ARGV[argument + 2]) * credits
  balances[i] = balance
  capacities[i] = capacity
  perMs[i] = ratePerMs
  costs[i] = cost
  if balance < cost then waitMs = math.max(waitMs, math.ceil((cost - balance) / ratePerMs)) end
end
local admitted = waitMs == 0 and 1 or 0
local snapshot = costs[1] == 0
local result = {admitted, waitMs}
for i = 1, bucketCount do
  if not snapshot then
    if admitted == 1 then balances[i] = balances[i] - costs[i] end
    local ttl = math.ceil(capacities[i] / perMs[i]) + 60000
    redis.call('HSET', KEYS[i], 'balance', balances[i], 'updated', now, 'policy_revision', tonumber(ARGV[3 + ((i - 1) * 4) + 3]))
    redis.call('PEXPIRE', KEYS[i], ttl)
  end
  table.insert(result, math.floor(balances[i] / credits))
end
return result
`)

type admissionResult struct {
	Admitted          bool
	Fallback          bool
	RetryAfterSeconds int64
	AvailableRequests int64
}

type quotaBucket struct {
	Key      string
	Rate     int64
	Burst    int64
	Cost     int64
	Revision int64
}

var errQuotaPolicyStale = errors.New("quota policy changed during admission")

func admit(accountID, tier string, revision int64, operation *operationPolicy) (admissionResult, error) {
	return admitTier("travigo:developer:quota:", accountID, tier, revision, operation)
}

// AdmitPreview charges only the leader of a cache miss. Keep crawler traffic
// separate from browser quotas but share the transport concurrency limits.
func AdmitPreview(c *fiber.Ctx, operationID string) (func(), error) {
	ip, err := trustedClientIP(c)
	if err != nil {
		return nil, fiber.ErrServiceUnavailable
	}
	for _, op := range operations {
		if op.ID != operationID {
			continue
		}
		decision, _, err := runQuota(c.UserContext(), []quotaBucket{
			{Key: "travigo:{preview}:total", Rate: 360, Burst: 36, Cost: op.Cost},
			{Key: "travigo:{preview}:ip:" + browserIPPrincipal(ip), Rate: 120, Burst: 12, Cost: op.Cost},
		}, false)
		if err != nil {
			return nil, fiber.ErrServiceUnavailable
		}
		if !decision.Admitted {
			return nil, fiber.ErrTooManyRequests
		}
		release, ok := acquireTransportCapacity(op.Group)
		if !ok {
			return nil, fiber.ErrServiceUnavailable
		}
		return release, nil
	}
	return nil, fiber.ErrNotFound
}

// AdmitMCP shares the free tier's costs and limits, with independent user buckets.
// Call release after the transport handler returns on successful admission.
func AdmitMCP(userHash, operationID string) (release func(), retryAfterSeconds int64, err error) {
	if userHash == "" {
		return nil, 0, errors.New("missing MCP identity")
	}
	// Account tools share the MCP lookup bucket. Keep them out of the
	// developer key operation list and public OpenAPI contract.
	switch operationID {
	case "saved_list", "commutes_list", "notifications_list", "saved_create", "commutes_create", "notifications_create",
		"saved_update", "commutes_update", "notifications_update", "saved_delete", "commutes_delete", "notifications_delete":
		return admitMCPOperation(userHash, operationPolicy{ID: operationID, Group: "lookups", Cost: 1})
	}
	for _, op := range operations {
		if op.ID != operationID || op.Scope == "" {
			continue
		}
		return admitMCPOperation(userHash, op)
	}
	return nil, 0, errors.New("invalid MCP operation")
}

func admitMCPOperation(userHash string, op operationPolicy) (func(), int64, error) {
	result, err := admitTier("travigo:mcp:quota:", userHash, "free", 1, &op)
	if err != nil {
		return nil, 0, err
	}
	if !result.Admitted {
		return nil, max(1, result.RetryAfterSeconds), nil
	}
	release, ok := acquireTransportCapacity(op.Group)
	if !ok {
		return nil, 0, errors.New("MCP transport at capacity")
	}
	return release, 0, nil
}

func admitTier(namespace, accountID, tier string, revision int64, operation *operationPolicy) (admissionResult, error) {
	policy, ok := tiers[tier]
	if !ok {
		return admissionResult{}, fmt.Errorf("unknown developer tier %q", tier)
	}
	group, ok := policy.Groups[operation.Group]
	if !ok || group.Rate <= 0 || group.Burst <= 0 || policy.TotalRate <= 0 || policy.TotalBurst < operation.Cost {
		return admissionResult{}, fmt.Errorf("operation %s has no valid quota policy", operation.ID)
	}
	principal := "{" + accountID + "}"
	return admitBuckets([]quotaBucket{
		{Key: namespace + principal + ":total", Rate: policy.TotalRate, Burst: policy.TotalBurst, Cost: operation.Cost, Revision: revision},
		{Key: namespace + principal + ":" + operation.Group, Rate: group.Rate, Burst: group.Burst, Cost: 1, Revision: revision},
	})
}

func readQuotaSnapshot(accountID, tier string, revision int64) (fiber.Map, error) {
	policy, ok := tiers[tier]
	if !ok {
		return nil, fmt.Errorf("unknown developer tier %q", tier)
	}
	principal := "travigo:developer:quota:{" + accountID + "}:"
	buckets := []quotaBucket{{Key: principal + "total", Rate: policy.TotalRate, Burst: policy.TotalBurst, Revision: revision}}
	var groupNames []string
	for name, group := range policy.Groups {
		buckets = append(buckets, quotaBucket{Key: principal + name, Rate: group.Rate, Burst: group.Burst, Revision: revision})
		groupNames = append(groupNames, name)
	}
	_, balances, err := runQuota(context.Background(), buckets, true)
	if err != nil {
		return nil, err
	}
	total := balances[0]
	groups := make(map[string]fiber.Map, len(groupNames))
	for i, name := range groupNames {
		remaining := balances[i+1]
		group := policy.Groups[name]
		groups[name] = fiber.Map{"limit": group.Burst, "remaining": remaining}
	}
	return fiber.Map{
		"total_units_limit":     policy.TotalBurst,
		"total_units_remaining": total,
		"groups":                groups,
	}, nil
}

func admitBuckets(buckets []quotaBucket) (admissionResult, error) {
	result, _, err := runQuota(context.Background(), buckets, false)
	return result, err
}

// Snapshots pass zero costs so the same Lua refill logic runs without writes.
func runQuota(ctx context.Context, buckets []quotaBucket, snapshot bool) (admissionResult, []int64, error) {
	if len(buckets) == 0 || redis_client.AdmissionClient == nil {
		return admissionResult{}, nil, errors.New("quota store unavailable")
	}
	keys := make([]string, len(buckets))
	args := []any{creditsPerToken, len(buckets)}
	for i, b := range buckets {
		if b.Rate <= 0 || b.Burst <= 0 || b.Cost > b.Burst || (snapshot && b.Cost != 0) || (!snapshot && b.Cost < 1) {
			return admissionResult{}, nil, errors.New("invalid quota bucket")
		}
		keys[i] = b.Key
		args = append(args, b.Rate, b.Burst, b.Cost, max(b.Revision, 1))
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	values, err := admissionScript.Run(ctx, redis_client.AdmissionClient, keys, args...).Int64Slice()
	if err != nil {
		return admissionResult{}, nil, err
	}
	if len(values) > 0 && values[0] == -1 {
		return admissionResult{}, nil, errQuotaPolicyStale
	}
	if len(values) != len(buckets)+2 {
		return admissionResult{}, nil, errors.New("unexpected quota response")
	}
	result := admissionResult{Admitted: values[0] == 1, RetryAfterSeconds: (values[1] + 999) / 1000}
	if !snapshot {
		result.AvailableRequests = math.MaxInt64
		for i, b := range buckets {
			result.AvailableRequests = min(result.AvailableRequests, values[i+2]/b.Cost)
		}
	}
	return result, values[2:], nil
}
