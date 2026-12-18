package vehicletracker

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/realtime/vehicletracker/identifiers"
	"github.com/travigo/travigo/pkg/redis_client"
)

// Advance the same SIRI watermark as touchIdentificationMapping only for
// owned journeys. Never reserve a delivery the producer still needs to send.
// Misses with no prior GPS evidence can be retried by this observation.
var siriAdmission = redis.NewScript(gtfsOwnershipLua + `
local result = {}
for i=1,#KEYS,2 do
  local mapping = redis.call("HMGET", KEYS[i], "journey_id", "last_updated", "fixed_expiry", "evidence")
  local id = mapping[1]
  local decision = ""
  if id == "N/A" then
    if mapping[4] == "gps" and mapping[2] and redis.call("PTTL", KEYS[i]) > tonumber(ARGV[2]) then
      decision = "miss"
    end
  elseif id and id ~= "" and (not mapping[4] or mapping[4] == "") and
      tonumber(mapping[2]) and
      owns(KEYS[i+1], id, ARGV[i+3]) then
    if tonumber(mapping[2]) < tonumber(ARGV[i+2]) then
      redis.call("HSET", KEYS[i], "last_updated", ARGV[i+2])
      if mapping[3] ~= "1" then redis.call("PEXPIRE", KEYS[i], ARGV[1]) end
    end
    decision = "owned"
  end
  result[#result+1] = decision
end
return result
`)

// SiriAdmission checks one importer batch in one Redis round trip. Unknown
// mappings and dependency failures continue through tracker identification.
func SiriAdmission(events []*VehicleUpdateEvent, publication string) []string {
	decisions := make([]string, len(events))
	if publication == "" || redis_client.Client == nil {
		return decisions
	}
	keys := make([]string, 0, 2*len(events))
	args := []any{identificationCacheTTL.Milliseconds(), maxSubmittedEventAge.Milliseconds()}
	var indices []int
	for i, event := range events {
		if event == nil || event.SourceType != "siri-vm" || event.LocalID == "" || event.RecordedAt.IsZero() || event.RecordedAt.After(time.Now().Add(time.Minute)) {
			continue
		}
		u := event.VehicleLocationUpdate
		if u == nil || u.VehicleIdentifier == "" || identificationEvidence(u) != "gps" || len(u.ActualStopUpdates) > 0 {
			continue
		}
		linked := u.IdentifyingInformation["LinkedDataset"]
		if linked == "" {
			continue
		}
		day := identifiers.SiriServiceDate(u.Timeframe, event.RecordedAt).Format(ctdf.YearMonthDayFormat)
		keys = append(keys, identifiers.MappingKey(event.LocalID+"@"+publication), gtfsJourneyOwnershipKey(linked, u.VehicleIdentifier, day))
		args = append(args, event.RecordedAt.UnixNano(), positionTime(event).Add(-gtfsPositionWindow).UnixMilli())
		indices = append(indices, i)
	}
	if len(indices) == 0 {
		return decisions
	}
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	results, err := siriAdmission.Run(ctx, redis_client.Client, keys, args...).StringSlice()
	if err == nil && len(results) == len(indices) {
		for j, index := range indices {
			decisions[index] = results[j]
		}
	}
	return decisions
}
