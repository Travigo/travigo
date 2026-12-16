package darwin

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/realtime/realtimestore"
	"github.com/travigo/travigo/pkg/redis_client"
)

const darwinWorkingRetention = realtimestore.WorkingFactRetention

// An association is a feed fact independent of schedule/forecast arrival.
// Keep one edge in each RID's hash. Either side can be looked up with the
// same TTL, without mutating shared TRUST/Darwin journey snapshots.
type darwinWorkingEdge struct {
	Main, Associated      darwinWorkingEndpoint
	TIPLOC                string
	Removed               bool
	ObservedAt, ExpiresAt time.Time
}

type darwinWorkingEndpoint struct {
	RID              string `xml:"rid,attr"`
	WorkingArrival   string `xml:"wta,attr"`
	WorkingDeparture string `xml:"wtd,attr"`
	WorkingPass      string `xml:"wtp,attr"`
	PublicArrival    string `xml:"pta,attr"`
	PublicDeparture  string `xml:"ptd,attr"`
}

func darwinWorkingKey(rid string) string { return "darwin:workings:" + rid }

// Fixed-width UTC timestamp sorts lexically, preserving nanoseconds without
// Lua numeric precision loss. On equal timestamps a tombstone wins. The
// same assertion can retry projection but cannot extend retention.
var saveDarwinAssociationScript = redis.NewScript(`
local stamp = ARGV[2]
local duplicate = false
for _, key in ipairs(KEYS) do
  local previous = redis.call("HGET", key, ARGV[1])
  if previous then
    local previousStamp = string.sub(previous, 1, string.len(stamp))
    if previousStamp > stamp then return 0 end
    if previousStamp == stamp then duplicate = true end
  end
end
if duplicate then return 2 end
for _, key in ipairs(KEYS) do
  redis.call("HSET", key, ARGV[1], stamp .. ARGV[3])
  redis.call("EXPIRE", key, ARGV[4])
end
return 1
`)

func saveDarwinAssociation(ctx context.Context, edge darwinWorkingEdge, observedAt, now time.Time) error {
	if edge.Main.RID == "" || edge.Associated.RID == "" || edge.Main.RID == edge.Associated.RID ||
		edge.TIPLOC == "" || observedAt.IsZero() || observedAt.After(now.Add(5*time.Minute)) {
		return nil
	}
	edge.ObservedAt = observedAt
	edge.ExpiresAt = observedAt.Add(darwinWorkingRetention)
	if !edge.ExpiresAt.After(now) {
		return nil
	}
	stamp := observedAt.UTC().Format(darwinTimestampLayout) + "0"
	if edge.Removed {
		stamp = stamp[:len(stamp)-1] + "1"
	}
	// Include TIPLOC, not the optional occurrence clocks: the feed identifies
	// a unique NP association between this ordered RID pair at this location.
	identity := darwinEdgeID(edge)
	value, err := json.Marshal(edge)
	if err != nil {
		return err
	}
	result, err := saveDarwinAssociationScript.Run(ctx, redis_client.Client,
		[]string{darwinWorkingKey(edge.Main.RID), darwinWorkingKey(edge.Associated.RID)},
		identity, stamp, string(value), int(darwinWorkingRetention/time.Second)).Int()
	if err != nil || result == 0 {
		return err
	}
	return projectDarwinWorking(ctx, edge, now)
}

func darwinEdgeID(edge darwinWorkingEdge) string {
	return edge.Main.RID + "\x00" + edge.Associated.RID + "\x00" + edge.TIPLOC
}

func darwinRIDIdentityKey(rid string) string { return "darwin:working-rid:" + rid }

const darwinTimestampLayout = "2006-01-02T15:04:05.000000000Z"

var saveDarwinWorkingIdentityScript = redis.NewScript(`
local previous = redis.call("GET", KEYS[1])
local width = string.len(ARGV[1])
if previous and string.sub(previous, 1, width) >= ARGV[1] then return 0 end
redis.call("SET", KEYS[1], ARGV[1] .. ARGV[2], "EX", ARGV[3])
if not previous then return 1 end
local oldPayload = string.sub(previous, width + 1)
local newPayload = ARGV[2]
if oldPayload == newPayload then return 0 end

-- In steady state both writers use the same deterministic encoding and
-- byte comparison is enough. Only during migration/rollback compare the
-- same four string fields across JSON and MessagePack.
local marker = ARGV[4]
local function binary(value)
  return string.sub(value, 1, string.len(marker)) == marker
end
local oldBinary, newBinary = binary(oldPayload), binary(newPayload)
if oldBinary == newBinary then return 1 end
if newBinary then oldPayload, newPayload = newPayload, oldPayload end
local okBinary, tuple = pcall(function()
  return cmsgpack.unpack(string.sub(oldPayload, string.len(marker) + 1))
end)
local okJSON, legacy = pcall(cjson.decode, newPayload)
if okBinary and type(tuple) == "table" and #tuple == 4
    and okJSON and type(legacy) == "table"
    and type(legacy.Ref) == "string" and type(legacy.Date) == "string"
    and type(legacy.RID) == "string" and type(legacy.UID) == "string"
    and tuple[1] == legacy.Ref and tuple[2] == legacy.Date and tuple[3] == legacy.RID and tuple[4] == legacy.UID then
  return 0
end
return 1
`)

type darwinWorkingIdentity struct {
	realtimestore.WorkingRun
	RID, UID string
}

// A new or corrected dated identity completes associations received before
// the corresponding schedule/status. Repeated forecasts don't call this.
func saveDarwinWorkingIdentity(ctx context.Context, rid, uid, date, ref string, observedAt, now time.Time) error {
	if rid == "" || uid == "" || ref == "" || observedAt.IsZero() || observedAt.After(now.Add(5*time.Minute)) {
		return nil
	}
	if _, err := time.Parse(ctdf.YearMonthDayFormat, date); err != nil {
		return nil
	}
	ttl := observedAt.Add(darwinWorkingRetention).Sub(now)
	if ttl < time.Second {
		return nil
	}
	identity := darwinWorkingIdentity{realtimestore.WorkingRun{Ref: ref, Date: date}, rid, uid}
	raw, err := encodeDarwinIdentityPayload(identity, true)
	if err != nil {
		return err
	}
	changed, err := saveDarwinWorkingIdentityScript.Run(ctx, redis_client.Client, []string{darwinRIDIdentityKey(rid)},
		observedAt.UTC().Format(darwinTimestampLayout), raw, int(ttl/time.Second), darwinIdentityHeader).Int()
	if err != nil || changed == 0 {
		return err
	}
	edges, err := darwinWorkingAssociations(ctx, rid, now)
	if err != nil {
		return err
	}
	for _, edge := range edges {
		if err := projectDarwinWorking(ctx, edge, now); err != nil {
			return err
		}
	}
	return nil
}

type resolvedDarwinEndpoint struct {
	run     realtimestore.WorkingRun
	version time.Time
}

func decodeDarwinWorkingIdentity(value, rid string) resolvedDarwinEndpoint {
	if len(value) <= len(darwinTimestampLayout) {
		return resolvedDarwinEndpoint{}
	}
	identity, err := decodeDarwinIdentityPayload(value[len(darwinTimestampLayout):])
	if err != nil || identity.RID != rid || identity.Ref == "" || identity.Date == "" || identity.UID == "" {
		return resolvedDarwinEndpoint{}
	}
	at, _ := time.Parse(darwinTimestampLayout, value[:len(darwinTimestampLayout)])
	return resolvedDarwinEndpoint{identity.WorkingRun, at}
}

func projectDarwinWorking(ctx context.Context, edge darwinWorkingEdge, now time.Time) error {
	// Provider-local timestamp, UID, and SSD are all proven on ingestion.
	rids := []string{edge.Main.RID, edge.Associated.RID}
	values, err := redis_client.Client.MGet(ctx, darwinRIDIdentityKey(rids[0]), darwinRIDIdentityKey(rids[1])).Result()
	if err != nil {
		return err
	}
	endpoints := make([]resolvedDarwinEndpoint, len(rids))
	for i, rid := range rids {
		if raw, ok := values[i].(string); ok {
			endpoints[i] = decodeDarwinWorkingIdentity(raw, rid)
		}
		if endpoints[i].run.Ref != "" {
			continue
		}
		// Older already-tracked services may not have compact identities yet.
		run, err := realtimestore.FindStoredJourneyBySourceID(ctx, "nationalrailrid", rid)
		if err != nil {
			return err
		}
		if run == nil || run.Journey == nil || run.JourneyRunDate.IsZero() || run.OtherIdentifiers["nationalrailrid"] != rid {
			continue
		}
		date := run.JourneyRunDate.Format(ctdf.YearMonthDayFormat)
		if !strings.HasPrefix(run.PrimaryIdentifier, "gb-nationalrailrealtime-"+date+":") {
			continue
		}
		// A saved schedule/status identity is authoritative over this bootstrap.
		endpoints[i] = resolvedDarwinEndpoint{realtimestore.WorkingRun{Ref: run.Journey.PrimaryIdentifier, Date: date}, time.Unix(1, 0)}
	}
	from, to := endpoints[0], endpoints[1]
	if from.run == to.run && !(edge.Removed && from.run.Ref == "") {
		return nil
	}
	return realtimestore.SaveWorkingFact(ctx, realtimestore.WorkingFact{
		Provider: "gb-nationalrail-darwin", SourceID: darwinEdgeID(edge), Location: edge.TIPLOC, From: from.run, To: to.run,
		Withdrawn: edge.Removed, ObservedAt: edge.ObservedAt, ProjectionFromVersion: from.version, ProjectionToVersion: to.version, ValidUntil: edge.ExpiresAt,
	}, now)
}

func darwinWorkingAssociations(ctx context.Context, rid string, now time.Time) ([]darwinWorkingEdge, error) {
	entries, err := redis_client.Client.HVals(ctx, darwinWorkingKey(rid)).Result()
	if err != nil {
		return nil, err
	}
	var edges []darwinWorkingEdge
	const stampLen = len("2006-01-02T15:04:05.000000000Z0")
	for _, entry := range entries {
		var edge darwinWorkingEdge
		if len(entry) <= stampLen || json.Unmarshal([]byte(entry[stampLen:]), &edge) != nil ||
			!edge.ExpiresAt.After(now) || (edge.Main.RID != rid && edge.Associated.RID != rid) {
			continue
		}
		edges = append(edges, edge)
	}
	return edges, nil
}
