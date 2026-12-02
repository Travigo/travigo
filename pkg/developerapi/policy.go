package developerapi

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/redis_client"
)

const creditsPerToken = 60000

type operationPolicy struct {
	ID       string
	Scope    string
	Group    string
	Cost     int64
	Template string
}

var operations = []operationPolicy{
	{ID: "stops.search", Scope: "stops:read", Group: "lookups", Cost: 1, Template: "/core/stops/search"},
	{ID: "stops.get", Scope: "stops:read", Group: "lookups", Cost: 1, Template: "/core/stops/{id}"},
	{ID: "stops.departures", Scope: "boards:read", Group: "boards", Cost: 2, Template: "/core/stops/{id}/departures"},
	{ID: "stops.arrivals", Scope: "boards:read", Group: "boards", Cost: 2, Template: "/core/stops/{id}/arrivals"},
	{ID: "services.get", Scope: "services:read", Group: "lookups", Cost: 1, Template: "/core/services/{id}"},
	{ID: "operators.get", Scope: "services:read", Group: "lookups", Cost: 1, Template: "/core/operators/{id}"},
	{ID: "journeys.get", Scope: "journeys:read", Group: "lookups", Cost: 1, Template: "/core/journeys/{id}"},
	{ID: "realtime_journeys.get", Scope: "journeys:read", Group: "realtime", Cost: 2, Template: "/core/realtime_journeys/{id}"},
	{ID: "service_alerts.stop", Scope: "alerts:read", Group: "lookups", Cost: 1, Template: "/core/service_alerts/stop/{id}"},
	{ID: "service_alerts.matching", Scope: "alerts:read", Group: "lookups", Cost: 1, Template: "/core/service_alerts/matching/{identifiers}"},
	{ID: "planner.plan", Scope: "planner:read", Group: "planner", Cost: 5, Template: "/core/planner/{origin}/{destination}"},
}

// browserOnlyOperations keep existing first-party WebUI reads available while
// ensuring those wider UI routes are never accepted with developer app keys.
var browserOnlyOperations = []operationPolicy{
	{ID: "stops.list", Group: "lookups", Cost: 1, Template: "/core/stops"},
	{ID: "stops.detailed", Group: "lookups", Cost: 1, Template: "/core/stops/{id}/detailed"},
	{ID: "stops.osm", Group: "lookups", Cost: 1, Template: "/core/stops/{id}/osm"},
	{ID: "stop_groups.get", Group: "lookups", Cost: 1, Template: "/core/stop_groups/{id}"},
	{ID: "operators.list", Group: "lookups", Cost: 1, Template: "/core/operators"},
	{ID: "operators.services", Group: "lookups", Cost: 1, Template: "/core/operators/{id}/services"},
	{ID: "operator_groups.get", Group: "lookups", Cost: 1, Template: "/core/operator_groups/{id}"},
	{ID: "journeys.door_side", Group: "lookups", Cost: 1, Template: "/core/journeys/{id}/stops/{stop_id}/door-side"},
	{ID: "realtime_journeys.list", Group: "realtime", Cost: 1, Template: "/core/realtime_journeys"},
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

func matchOperation(method, path string) *operationPolicy {
	if method != fiber.MethodGet {
		return nil
	}
	segments := splitPath(path)
	for i := range operations {
		policy := &operations[i]
		if matchTemplate(segments, policy.Template) {
			return policy
		}
	}
	return nil
}

func matchBrowserOperation(method, path string) *operationPolicy {
	if operation := matchOperation(method, path); operation != nil {
		return operation
	}
	if method != fiber.MethodGet {
		return nil
	}
	segments := splitPath(path)
	for i := range browserOnlyOperations {
		policy := &browserOnlyOperations[i]
		if matchTemplate(segments, policy.Template) {
			return policy
		}
	}
	return nil
}

func splitPath(path string) []string {
	var result []string
	for _, part := range splitNonEmpty(path, '/') {
		result = append(result, part)
	}
	return result
}

func splitNonEmpty(value string, separator byte) []string {
	var result []string
	start := 0
	for i := 0; i <= len(value); i++ {
		if i == len(value) || value[i] == separator {
			if start < i {
				result = append(result, value[start:i])
			}
			start = i + 1
		}
	}
	return result
}

func matchTemplate(path []string, template string) bool {
	parts := splitPath(template)
	if len(path) != len(parts) {
		return false
	}
	for i, part := range parts {
		if len(part) >= 2 && part[0] == '{' && part[len(part)-1] == '}' {
			if path[i] == "" {
				return false
			}
			continue
		}
		if !strings.EqualFold(path[i], part) {
			return false
		}
	}
	return true
}

func pathParameter(path, template, parameter string) (string, bool) {
	pathParts := splitPath(path)
	templateParts := splitPath(template)
	if len(pathParts) != len(templateParts) {
		return "", false
	}
	for index, part := range templateParts {
		if len(part) >= 2 && part[0] == '{' && part[len(part)-1] == '}' && part[1:len(part)-1] == parameter {
			return pathParts[index], true
		}
	}
	return "", false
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
local result = {admitted, waitMs}
for i = 1, bucketCount do
  if admitted == 1 then balances[i] = balances[i] - costs[i] end
  local ttl = math.ceil(capacities[i] / perMs[i]) + 60000
  redis.call('HSET', KEYS[i], 'balance', balances[i], 'updated', now, 'policy_revision', tonumber(ARGV[3 + ((i - 1) * 4) + 3]))
  redis.call('PEXPIRE', KEYS[i], ttl)
  table.insert(result, math.floor(balances[i] / credits))
end
return result
`)

var quotaSnapshotScript = redis.NewScript(`
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local credits = tonumber(ARGV[1])
local result = {}
for i = 1, tonumber(ARGV[2]) do
  local argument = 3 + ((i - 1) * 3)
  local rate = tonumber(ARGV[argument])
  local burst = tonumber(ARGV[argument + 1])
  local revision = tonumber(ARGV[argument + 2])
  local capacity = burst * credits
  local values = redis.call('HMGET', KEYS[i], 'balance', 'updated', 'policy_revision')
  local balance = tonumber(values[1])
  local updated = tonumber(values[2])
  local storedRevision = tonumber(values[3]) or 0
  if storedRevision > revision then return {-1} end
  if balance == nil then balance = capacity end
  if updated == nil then updated = now end
  if storedRevision < revision then
    balance = math.min(balance, capacity)
    updated = now
  end
  local elapsed = math.max(0, math.min(now - updated, math.ceil(capacity * 60000 / (rate * credits))))
  balance = math.min(capacity, balance + elapsed * rate * credits / 60000)
  table.insert(result, math.floor(balance / credits))
end
return result
`)

type admissionResult struct {
	Admitted          bool
	Fallback          bool
	RetryAfterSeconds int64
	TotalRemaining    int64
	GroupRemaining    int64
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
	policy, ok := tiers[tier]
	if !ok {
		return admissionResult{}, fmt.Errorf("unknown developer tier %q", tier)
	}
	group, ok := policy.Groups[operation.Group]
	if !ok || group.Rate <= 0 || group.Burst <= 0 || policy.TotalRate <= 0 || policy.TotalBurst < operation.Cost {
		return admissionResult{}, fmt.Errorf("operation %s has no valid quota policy", operation.ID)
	}
	if redis_client.AdmissionClient == nil {
		return admissionResult{}, fmt.Errorf("quota store unavailable")
	}
	principal := "{" + accountID + "}"
	return admitBuckets(operation, []quotaBucket{
		{Key: "travigo:developer:quota:" + principal + ":total", Rate: policy.TotalRate, Burst: policy.TotalBurst, Cost: operation.Cost, Revision: revision},
		{Key: "travigo:developer:quota:" + principal + ":" + operation.Group, Rate: group.Rate, Burst: group.Burst, Cost: 1, Revision: revision},
	})
}

func readQuotaSnapshot(accountID, tier string, revision int64) (fiber.Map, error) {
	policy, ok := tiers[tier]
	if !ok {
		return nil, fmt.Errorf("unknown developer tier %q", tier)
	}
	if redis_client.AdmissionClient == nil {
		return nil, fmt.Errorf("quota store unavailable")
	}
	principal := "{" + accountID + "}"
	keys := []string{"travigo:developer:quota:" + principal + ":total"}
	args := []any{creditsPerToken, 1 + len(policy.Groups), policy.TotalRate, policy.TotalBurst, revision}
	groupNames := make([]string, 0, len(policy.Groups))
	for name, group := range policy.Groups {
		keys = append(keys, "travigo:developer:quota:"+principal+":"+name)
		args = append(args, group.Rate, group.Burst, revision)
		groupNames = append(groupNames, name)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	value, err := quotaSnapshotScript.Run(ctx, redis_client.AdmissionClient, keys, args...).Result()
	if err != nil {
		return nil, err
	}
	values, ok := value.([]interface{})
	if !ok || len(values) == 0 {
		return nil, fmt.Errorf("unexpected quota snapshot response")
	}
	total, err := redisInt(values[0])
	if err != nil {
		return nil, err
	}
	if total == -1 {
		return nil, errQuotaPolicyStale
	}
	groups := make(map[string]fiber.Map, len(groupNames))
	for i, name := range groupNames {
		remaining, err := redisInt(values[i+1])
		if err != nil {
			return nil, err
		}
		group := policy.Groups[name]
		groups[name] = fiber.Map{"limit": group.Burst, "remaining": remaining}
	}
	return fiber.Map{
		"total_units_limit":     policy.TotalBurst,
		"total_units_remaining": total,
		"groups":                groups,
	}, nil
}

func admitBuckets(operation *operationPolicy, buckets []quotaBucket) (admissionResult, error) {
	if len(buckets) < 2 {
		return admissionResult{}, fmt.Errorf("quota admission requires at least two buckets")
	}
	keys := make([]string, len(buckets))
	args := []any{creditsPerToken, len(buckets)}
	for i, bucket := range buckets {
		if bucket.Rate <= 0 || bucket.Burst <= 0 || bucket.Cost <= 0 || bucket.Burst < bucket.Cost {
			return admissionResult{}, fmt.Errorf("invalid quota bucket for %s", operation.ID)
		}
		keys[i] = bucket.Key
		if bucket.Revision < 1 {
			bucket.Revision = 1
		}
		args = append(args, bucket.Rate, bucket.Burst, bucket.Cost, bucket.Revision)
	}
	if redis_client.AdmissionClient == nil {
		return admissionResult{}, fmt.Errorf("quota store unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	values, err := admissionScript.Run(ctx, redis_client.AdmissionClient, keys, args...).Result()
	if err != nil {
		return admissionResult{}, err
	}
	result, ok := values.([]interface{})
	if !ok || (len(result) != len(buckets)+2 && len(result) != 2) {
		return admissionResult{}, fmt.Errorf("unexpected quota response")
	}
	admitted, err := redisInt(result[0])
	if err != nil {
		return admissionResult{}, err
	}
	if admitted == -1 {
		return admissionResult{}, errQuotaPolicyStale
	}
	waitMS, err := redisInt(result[1])
	if err != nil {
		return admissionResult{}, err
	}
	remaining := make([]int64, len(buckets))
	availableRequests := int64(math.MaxInt64)
	for i, bucket := range buckets {
		remaining[i], err = redisInt(result[i+2])
		if err != nil {
			return admissionResult{}, err
		}
		if available := remaining[i] / bucket.Cost; available < availableRequests {
			availableRequests = available
		}
	}
	totalRemaining, groupRemaining := remaining[0], remaining[1]
	if len(remaining) > 2 {
		totalRemaining, groupRemaining = remaining[len(remaining)-2], remaining[len(remaining)-1]
	}
	return admissionResult{
		Admitted: admitted == 1, RetryAfterSeconds: int64(math.Ceil(float64(waitMS) / 1000)),
		TotalRemaining: totalRemaining, GroupRemaining: groupRemaining, AvailableRequests: availableRequests,
	}, nil
}
