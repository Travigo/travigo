package realtimestore

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/redis_client"
)

const (
	WorkingFactRetention = 72 * time.Hour
	workingVersionLayout = "2006-01-02T15:04:05.000000000Z"
	maxRunWorkingFacts   = 64
)

// WorkingRun is a provider-neutral, exact dated CTDF journey identity.
type WorkingRun struct{ Ref, Date string }

// WorkingFact is an independent, ordered assertion by one trusted feed
// adapter. SourceID must identify the same pairing/location across updates
// and be stable across feed replays. A partial active fact can identify a
// pending direction without presenting an unverified endpoint.
type WorkingFact struct {
	Provider, SourceID, Location                                       string
	From, To                                                           WorkingRun
	Withdrawn                                                          bool
	ObservedAt, ProjectionFromVersion, ProjectionToVersion, ValidUntil time.Time
}

func (r WorkingRun) validate() bool {
	if r.Ref == "" {
		return r.Date == ""
	}
	d, err := time.Parse(ctdf.YearMonthDayFormat, r.Date)
	return err == nil && d.Format(ctdf.YearMonthDayFormat) == r.Date
}
func (r WorkingRun) key() string {
	if r.Ref == "" {
		return ""
	}
	return "realtime:working:v1:" + r.Date + ":" + r.Ref
}

var saveWorkingFactScript = redis.NewScript(`
local previous = redis.call("HMGET", KEYS[1], "version", "from", "to", "fact")
if previous[1] and previous[1] >= ARGV[1] then return 0 end
local indexes = {KEYS[2], KEYS[3]}
local payload = ARGV[2]
-- A delayed withdrawal can reuse the last proven endpoints of this same
-- provider assertion if one of its short-lived source mappings has expired.
if ARGV[4] == "1" and previous[4] and (indexes[1] == "" or indexes[2] == "") then
  local last = cjson.decode(previous[4])
  local fact = cjson.decode(payload)
  if indexes[1] == "" and previous[2] and previous[2] ~= "" and previous[2] ~= indexes[2] then
    indexes[1] = previous[2]
    fact.From = last.From
  end
  if indexes[2] == "" and previous[3] and previous[3] ~= "" and previous[3] ~= indexes[1] then
    indexes[2] = previous[3]
    fact.To = last.To
  end
  payload = cjson.encode(fact)
end
for i = 2,3 do
  if previous[i] and previous[i] ~= "" then redis.call("HDEL", previous[i], KEYS[1]) end
end
for _, index in ipairs(indexes) do
  if index ~= "" then
    redis.call("HSET", index, KEYS[1], payload)
    redis.call("EXPIRE", index, ARGV[3])
  end
end
redis.call("HSET", KEYS[1], "version", ARGV[1], "from", indexes[1], "to", indexes[2], "fact", payload)
redis.call("EXPIRE", KEYS[1], ARGV[3])
return 1
`)

// SaveWorkingFact atomically maintains the two inverse lookups. Revisions
// within one provider can't overwrite another provider's assertions, and
// replacement of a projected endpoint removes obsolete reverse indexes.
func SaveWorkingFact(ctx context.Context, fact WorkingFact, now time.Time) error {
	if fact.Provider == "" || strings.ContainsRune(fact.Provider, 0) || fact.SourceID == "" || !fact.From.validate() || !fact.To.validate() ||
		(fact.From == fact.To && !(fact.Withdrawn && fact.From.Ref == "")) || fact.ObservedAt.IsZero() ||
		fact.ObservedAt.After(now.Add(5*time.Minute)) || !fact.ValidUntil.After(now) ||
		fact.ValidUntil.After(fact.ObservedAt.Add(WorkingFactRetention)) {
		return errors.New("invalid realtime working fact")
	}
	id := fmt.Sprintf("realtime:working-fact:v1:%x", sha256.Sum256([]byte(fact.Provider+"\x00"+fact.SourceID)))
	flag := "0"
	if fact.Withdrawn {
		flag = "1"
	}
	version := fact.ObservedAt.UTC().Format(workingVersionLayout) + flag
	// Observed source changes always beat mapping changes. Complete joins
	// can also replace pending joins at the same provider event timestamp.
	version += fact.ProjectionFromVersion.UTC().Format(workingVersionLayout) + fact.ProjectionToVersion.UTC().Format(workingVersionLayout)
	raw, err := json.Marshal(fact)
	if err != nil {
		return err
	}
	return saveWorkingFactScript.Run(ctx, redis_client.Client, []string{id, fact.From.key(), fact.To.key()},
		version, string(raw), int(WorkingFactRetention/time.Second), flag).Err()
}

// WorkingFactForRun describes an edge from the queried run's point of view.
type WorkingFactForRun struct {
	Next, Withdrawn bool
	Other           WorkingRun
	Location        string
	ValidUntil      time.Time
}

// WorkingFactsForRun returns fresh canonical edges; no source-specific run
// mapping or additional provider reads are needed. Conflicting active and
// withdrawn claims for the same dated edge and location produce neither
// assertion; distinct providers have no arbitrary priority. A single
// unresolved assertion blocks only the corresponding live direction.
func WorkingFactsForRun(ctx context.Context, run WorkingRun, now time.Time) ([]WorkingFactForRun, error) {
	if run.Ref == "" || !run.validate() {
		return nil, nil
	}
	values, err := redis_client.Client.HVals(ctx, run.key()).Result()
	if err != nil || len(values) > maxRunWorkingFacts {
		return nil, err
	}
	type key struct {
		next     bool
		other    WorkingRun
		location string
	}
	type claims struct{ linked, withdrawn time.Time }
	grouped := make(map[key]claims, len(values))
	for _, value := range values {
		var fact WorkingFact
		if json.Unmarshal([]byte(value), &fact) != nil || !fact.ValidUntil.After(now) {
			continue
		}
		k := key{other: fact.From, location: fact.Location}
		switch run {
		case fact.From:
			k.next, k.other = true, fact.To
		case fact.To:
		default:
			continue
		}
		if k.other.Ref == "" && fact.Withdrawn {
			continue
		}
		claim := grouped[k]
		if fact.Withdrawn {
			if fact.ValidUntil.After(claim.withdrawn) {
				claim.withdrawn = fact.ValidUntil
			}
		} else if fact.ValidUntil.After(claim.linked) {
			claim.linked = fact.ValidUntil
		}
		grouped[k] = claim
	}
	result := make([]WorkingFactForRun, 0, len(grouped))
	for k, claim := range grouped {
		if !claim.linked.IsZero() && !claim.withdrawn.IsZero() {
			// Disagreeing providers leave the timetable intact and block a
			// speculative live selection in this direction.
			result = append(result, WorkingFactForRun{Next: k.next, ValidUntil: claim.linked})
			continue
		}
		fact := WorkingFactForRun{Next: k.next, Other: k.other, Location: k.location, ValidUntil: claim.linked}
		if claim.linked.IsZero() {
			fact.Withdrawn = true
			fact.ValidUntil = claim.withdrawn
		}
		result = append(result, fact)
	}
	slices.SortFunc(result, func(a, b WorkingFactForRun) int {
		if a.Next != b.Next {
			if a.Next {
				return 1
			}
			return -1
		}
		if n := cmp.Compare(a.Other.Date, b.Other.Date); n != 0 {
			return n
		}
		if n := cmp.Compare(a.Other.Ref, b.Other.Ref); n != 0 {
			return n
		}
		return cmp.Compare(a.Location, b.Location)
	})
	return result, nil
}

// FindStoredJourneyBySourceID is for feed writers matching their own ID.
// It reads the mapped run without applying overlays or fetching static data.
func FindStoredJourneyBySourceID(ctx context.Context, namespace, id string) (*ctdf.RealtimeJourney, error) {
	mapped, err := GetRealtimeJourneyMappingFromRedis(ctx, namespace, id)
	if err == redis.Nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	run, err := findStoredByIdentifier(ctx, mapped, false)
	if err == redis.Nil {
		return nil, nil
	}
	return run, err
}
