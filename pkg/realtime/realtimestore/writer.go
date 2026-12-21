package realtimestore

import (
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/redis_client"
)

type storedVehicleLocation struct {
	Location             ctdf.Location    `json:"location"`
	Position             *RailObservation `json:"position,omitempty"`
	Bearing              float64          `json:"bearing"`
	ObservedAt           time.Time        `json:"observedAt"`
	ObservedAtUnixMillis int64            `json:"observedAtUnixMillis,omitempty"`
}

const (
	defaultRealtimeJourneyTTL    = 10 * time.Minute
	realtimeJourneyUpdateLockTTL = 5 * time.Second
	// LINX sends formation/allocation data early in the morning for every train
	// running that day, so it must remain available before each journey appears.
	railAllocationTTL = 24 * time.Hour
)

const locationObservedAtLua = `
local function realtimeOrderingFields(raw)
	local header = string.sub(raw, 1, 4)
	if header == 'TVLC' or header == 'TVRA' then
		local version = string.byte(raw,5)
		if (version ~= 1 and version ~= 2) or #raw < 8 then error('invalid realtime cache envelope') end
		local n = string.byte(raw, 6) * 256 + string.byte(raw, 7)
		local start = 8
		if version == 2 then
			if #raw < 10 then error('invalid extended cache envelope') end
			n = n * 65536 + string.byte(raw,8)*256 + string.byte(raw,9)
			start = 10
		end
		if n < 1 or #raw < start + n then error('truncated realtime cache envelope') end
		local meta = string.sub(raw, start, start - 1 + n)
		if header == 'TVLC' then
			local observed = tonumber(meta)
			if not observed then error('invalid realtime cache ordering') end
			return { binaryObservedAt = observed }
		end
		local observed, received, watermark, orderStart = string.match(meta, '^(-?%d+),(-?%d+),(-?%d+),()')
		if not observed then error('invalid realtime cache ordering') end
		return { binaryObservedAt = tonumber(observed), receivedAtUnixMillis = tonumber(received),
			receivedAtOrder = string.sub(meta, orderStart), providerObservedAtWatermarkUnixMillis = tonumber(watermark) }
	end
	return cjson.decode(raw)
end
local function locationObservedAtMillis(value)
	if type(value) ~= 'table' then return 0 end
	if value.binaryObservedAt ~= nil then return value.binaryObservedAt end
	local numeric = tonumber(value.observedAtUnixMillis)
	if numeric and numeric > 0 then return numeric end
	local observedAt = value.observedAt
 if (not observedAt or observedAt == '0001-01-01T00:00:00Z') and type(value.position) == 'table' then
  observedAt = value.position.observedAt
 end
	if type(observedAt) ~= 'string' then return 0 end
	local year, month, day, hour, minute, second, tail = string.match(observedAt, '^(%d%d%d%d)%-(%d%d)%-(%d%d)T(%d%d):(%d%d):(%d%d)(.*)$')
	if not year then return 0 end
	local offsetSeconds = 0
	if string.sub(tail, -1) == 'Z' then
		tail = string.sub(tail, 1, -2)
	else
		local zone = string.sub(tail, -6)
		local sign, offsetHour, offsetMinute = string.match(zone, '^([+-])(%d%d):(%d%d)$')
		if not sign then return 0 end
		offsetSeconds = (tonumber(offsetHour) * 60 + tonumber(offsetMinute)) * 60
		if sign == '-' then offsetSeconds = -offsetSeconds end
		tail = string.sub(tail, 1, -7)
	end
	local millisecond = 0
	if tail ~= '' then
		local fraction = string.match(tail, '^%.(%d+)$')
		if not fraction then return 0 end
		millisecond = tonumber(string.sub(fraction .. '000', 1, 3))
	end
	local y, m, d = tonumber(year), tonumber(month), tonumber(day)
	if m <= 2 then y = y - 1 end
	local era = math.floor(y / 400)
	local yearOfEra = y - era * 400
	local adjustedMonth = m + (m > 2 and -3 or 9)
	local dayOfYear = math.floor((153 * adjustedMonth + 2) / 5) + d - 1
	local dayOfEra = yearOfEra * 365 + math.floor(yearOfEra / 4) - math.floor(yearOfEra / 100) + dayOfYear
	local days = era * 146097 + dayOfEra - 719468
	local seconds = days * 86400 + tonumber(hour) * 3600 + tonumber(minute) * 60 + tonumber(second) - offsetSeconds
	return seconds * 1000 + millisecond
end
`

// ErrRealtimeJourneyConflict means a realtime journey snapshot was superseded
// before it could be saved.
var ErrRealtimeJourneyConflict = errors.New("realtime journey changed during update")

var saveRealtimeJourneySnapshotScript = redis.NewScript(recordDailyJourneyStatsLua + locationObservedAtLua + `
local current = redis.call('GET', KEYS[1])
if (current or '') ~= ARGV[1] then
	return 0
end

local mappingEnd = #KEYS
if ARGV[5] ~= '' then
	-- Append first. If the stream write fails, leave the journey uncreated.
	redis.call('XADD', KEYS[#KEYS], '*', 'journey', ARGV[4], 'created', ARGV[6], 'registration', ARGV[5])
	mappingEnd = mappingEnd - 1
end
local tracksDailyStats = ARGV[8] ~= ''
if tracksDailyStats then
	mappingEnd = mappingEnd - 2
end

local ttl = ARGV[3]
redis.call('SET', KEYS[1], ARGV[2], 'EX', ttl)
for index = 4, mappingEnd do
	redis.call('SET', KEYS[index], ARGV[4], 'EX', ttl)
end

if ARGV[10] then
	local incoming = realtimeOrderingFields(ARGV[10])
	local incomingObservedAt = locationObservedAtMillis(incoming)
	local existingObservedAt = 0
	local existingRaw = redis.call('GET', KEYS[2])
	if existingRaw then
		local ok, existing = pcall(realtimeOrderingFields, existingRaw)
		if ok and type(existing) == 'table' then
			existingObservedAt = locationObservedAtMillis(existing)
		end
	end
	if existingObservedAt == 0 or incomingObservedAt == 0 or incomingObservedAt >= existingObservedAt then
		redis.call('SET', KEYS[2], ARGV[10], 'EX', ttl)
		-- Keep the overlay even if the geo-index update fails.
		if ARGV[11] then
			redis.pcall('GEOADD', KEYS[3], ARGV[11], ARGV[12], ARGV[4])
		else
			redis.pcall('ZREM', KEYS[3], ARGV[4])
		end
	end
end

if tracksDailyStats and recordDailyJourneyStats(KEYS[mappingEnd + 1], KEYS[mappingEnd + 2], ARGV[7], ARGV[8], ARGV[9]) == 0 then
	return 2
end

return 1
`)

var saveRailAllocationIfNewerScript = redis.NewScript(locationObservedAtLua + `
local incoming = realtimeOrderingFields(ARGV[1])
local incomingObservedAt = locationObservedAtMillis(incoming)
local incomingReceivedAt = tonumber(incoming.receivedAtUnixMillis) or 0
local incomingReceivedOrder = tostring(incoming.receivedAtOrder or '')
local incomingProviderWatermark = tonumber(ARGV[3]) or 0
local existingObservedAt = 0
local existingReceivedAt = 0
local existingReceivedOrder = ''
local existingProviderWatermark = 0
local existingRaw = redis.call('GET', KEYS[1])
if existingRaw then
	local ok, existing = pcall(realtimeOrderingFields, existingRaw)
	if ok and type(existing) == 'table' then
		existingObservedAt = locationObservedAtMillis(existing)
		existingReceivedAt = tonumber(existing.receivedAtUnixMillis) or 0
		existingReceivedOrder = tostring(existing.receivedAtOrder or '')
		existingProviderWatermark = tonumber(existing.providerObservedAtWatermarkUnixMillis) or 0
	end
	local storedWatermark = tonumber(redis.call('GET', KEYS[2])) or 0
	if storedWatermark > existingProviderWatermark then existingProviderWatermark = storedWatermark end
end

local function receiptIsNewer()
	if incomingReceivedAt > existingReceivedAt then return true end
	if incomingReceivedAt < existingReceivedAt then return false end
	return incomingReceivedOrder > existingReceivedOrder
end

if existingObservedAt > existingProviderWatermark then existingProviderWatermark = existingObservedAt end
if incomingObservedAt > incomingProviderWatermark then incomingProviderWatermark = incomingObservedAt end
local shouldWrite = true
if existingRaw then
	if incomingObservedAt > 0 and existingProviderWatermark > 0 and incomingObservedAt < existingProviderWatermark then
		shouldWrite = false
	elseif incomingObservedAt <= existingProviderWatermark or existingProviderWatermark == 0 then
		shouldWrite = receiptIsNewer()
	end
end
local providerWatermark = math.max(existingProviderWatermark, incomingProviderWatermark)
if providerWatermark > 0 then
	redis.call('SET', KEYS[2], tostring(providerWatermark), 'EX', ARGV[2])
end
if not shouldWrite then return 0 end
redis.call('SET', KEYS[1], ARGV[1], 'EX', ARGV[2])
return 1
`)

var releaseRealtimeJourneyUpdateLockScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
	return redis.call('DEL', KEYS[1])
end
return 0
`)

func realtimeJourneyDetailsKey(identifier string) string {
	return fmt.Sprintf("realtime-journey:details/%s", identifier)
}

func realtimeJourneyRailDetailedKey(detailType string, identifier string) string {
	return fmt.Sprintf("realtime-journey:raildetailed:%s/%s", detailType, identifier)
}

func realtimeJourneyRailAllocationWatermarkKey(identifier string) string {
	return realtimeJourneyRailDetailedKey("allocation-watermark", identifier)
}

func realtimeJourneyLocationKey(identifier string) string {
	return fmt.Sprintf("realtime-journey:location/%s", identifier)
}

func realtimeJourneyLocationGeoIndexKey() string {
	return "realtime-journey:location:index"
}

func realtimeJourneyLocationDescriptionKey(identifier string) string {
	return fmt.Sprintf("realtime-journey:locationdescription/%s", identifier)
}

func realtimeJourneyMappingKey(mappingType string, identifier string) string {
	return fmt.Sprintf("realtime-journey:mapping:%s:%s", mappingType, identifier)
}

func tflDepartureBoardStopKey(stopID string) string {
	return fmt.Sprintf("realtime-journeys:tfl-stop:%s", stopID)
}

func tflDepartureBoardIndexedStopsKey(identifier string) string {
	return fmt.Sprintf("realtime-journey:tfl-indexed-stops/%s", identifier)
}

func SaveRealtimeJourney(ctx context.Context, realtimeJourney *ctdf.RealtimeJourney) error {
	if realtimeJourney == nil {
		return errors.New("realtime journey is required")
	}

	previousRealtimeJourney, previousRealtimeJourneyKnown := previousRealtimeJourneyForEvents(ctx, realtimeJourney.PrimaryIdentifier)

	storedRealtimeJourney := storedRealtimeJourneyFromCTDF(realtimeJourney)
	realtimeJourneyJSON, err := encodeFullDetails(storedRealtimeJourney)
	if err != nil {
		return err
	}

	timeoutDuration := realtimeJourneyExpiration(realtimeJourney.TimeoutDurationMinutes)
	observation := journeyStatsObservation(realtimeJourney, time.Now())
	var dailyStatsResult *redis.Cmd

	_, err = redis_client.Client.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		key := realtimeJourneyDetailsKey(realtimeJourney.PrimaryIdentifier)
		if observation.run == "" {
			pipe.Set(ctx, key, realtimeJourneyJSON, timeoutDuration)
		} else {
			keys := append([]string{key}, observation.keys()...)
			dailyStatsResult = saveRealtimeJourneyWithDailyStatsScript.Eval(ctx, pipe, keys,
				realtimeJourneyJSON, int64(timeoutDuration/time.Second), observation.expires, observation.run, observation.service)
		}
		queueRealtimeJourneyMappings(ctx, pipe, realtimeJourney, timeoutDuration)
		return nil
	})
	if err != nil {
		return err
	}
	if dailyStatsResult != nil && dailyStatsResult.Val() == int64(0) {
		log.Warn().Str("journey", realtimeJourney.PrimaryIdentifier).Msg("Realtime journey saved but daily stats update failed")
	}

	publishRealtimeJourneyEvents(previousRealtimeJourney, realtimeJourney, previousRealtimeJourneyKnown)

	return nil
}

// RealtimeJourneySnapshot is the tracker update's read version. Journey is a
// mutable working copy; the original Redis value and decoded details remain
// private so saving can compare-and-set and publish events against the exact
// previous state without another GET or decode.
type RealtimeJourneySnapshot struct {
	Journey *ctdf.RealtimeJourney

	identifier string
	raw        []byte
	previous   *ctdf.RealtimeJourney
	location   []byte
	point      *[2]float64
}

// SetLocation records the tracker's location overlay to commit atomically with
// the journey. GPS-only callers should continue to use UpdateLocation.
func (snapshot *RealtimeJourneySnapshot) SetLocation(location ctdf.Location, bearing float64, observedAt time.Time) error {
	if snapshot == nil {
		return errors.New("realtime journey snapshot is required")
	}
	if observedAt.IsZero() {
		observedAt = time.Now()
	}
	value, err := marshalCacheLocation(storedVehicleLocation{
		Location:             location,
		Bearing:              bearing,
		ObservedAt:           observedAt,
		ObservedAtUnixMillis: observedAt.UnixMilli(),
	})
	if err != nil {
		return err
	}

	snapshot.location = value
	snapshot.point = nil
	if location.Type == "Point" && len(location.Coordinates) >= 2 {
		snapshot.point = &[2]float64{location.Coordinates[0], location.Coordinates[1]}
	}
	return nil
}

// SaveRealtimeJourneySnapshot atomically saves the tracker snapshot only if
// the persisted details still match the value returned by FindForTrackerUpdate.
// A location overlay set with SetLocation is committed in the same script.
func SaveRealtimeJourneySnapshot(ctx context.Context, snapshot *RealtimeJourneySnapshot) error {
	return SaveVehicleTrackerSnapshot(ctx, snapshot, nil)
}

// SaveVehicleTrackerSnapshot uses the prepared representation of the scheduled
// journey selected by the tracker. Live fields and overlays are still encoded
// and committed with the original compare-and-set.
func SaveVehicleTrackerSnapshot(ctx context.Context, snapshot *RealtimeJourneySnapshot, schedule *TrackerSchedule) error {
	if snapshot == nil || snapshot.Journey == nil {
		return errors.New("realtime journey snapshot is required")
	}
	if snapshot.identifier == "" || snapshot.Journey.PrimaryIdentifier != snapshot.identifier {
		return errors.New("realtime journey snapshot identifier does not match journey")
	}

	realtimeJourneyData, err := encodeTrackerDetails(snapshot, schedule)
	if err != nil {
		return err
	}
	timeoutDuration := realtimeJourneyExpiration(snapshot.Journey.TimeoutDurationMinutes)
	if remaining := time.Until(snapshot.Journey.DatedCancellationDeadline()); remaining > timeoutDuration {
		// Keep the dated state (and its ordering watermark) beyond normal
		// forecast freshness. The read path strips stale forecasts.
		timeoutDuration = remaining.Round(time.Second)
	}

	keys := []string{
		realtimeJourneyDetailsKey(snapshot.identifier),
		realtimeJourneyLocationKey(snapshot.identifier),
		realtimeJourneyLocationGeoIndexKey(),
	}
	if snapshot.Journey.Journey != nil && snapshot.Journey.Journey.PrimaryIdentifier != "" {
		keys = append(keys, realtimeJourneyMappingKey("travigo-journeyid", snapshot.Journey.Journey.PrimaryIdentifier))
	}
	for mappingType, identifier := range snapshot.Journey.OtherIdentifiers {
		keys = append(keys, realtimeJourneyMappingKey(mappingType, identifier))
	}
	observation := journeyStatsObservation(snapshot.Journey, time.Now())
	if observation.run != "" {
		keys = append(keys, observation.keys()...)
	}
	registration, createdAt := "", ""
	if len(snapshot.raw) == 0 && snapshot.Journey.VehicleRegistration != "" {
		keys = append(keys, VehicleEnrichmentStream)
		registration = snapshot.Journey.VehicleRegistration
		createdAt = snapshot.Journey.CreationDateTime.Format(time.RFC3339Nano)
	}
	args := []interface{}{snapshot.raw, realtimeJourneyData, int64(timeoutDuration / time.Second), snapshot.identifier, registration, createdAt,
		observation.expires, observation.run, observation.service}
	if snapshot.location != nil {
		args = append(args, snapshot.location)
		if snapshot.point != nil {
			args = append(args, snapshot.point[0], snapshot.point[1])
		}
	}
	result, err := saveRealtimeJourneySnapshotScript.Run(ctx, redis_client.Client, keys, args...).Int()
	if err != nil {
		return err
	}
	if result == 0 {
		return ErrRealtimeJourneyConflict
	}
	if result == 2 {
		log.Warn().Str("journey", snapshot.identifier).Msg("Realtime journey saved but daily stats update failed")
	}
	publishRealtimeJourneyEvents(snapshot.previous, snapshot.Journey, true)
	return nil
}

func encodeFullDetails(stored *storedRealtimeJourney) ([]byte, error) {
	if timetable, err := encodeMsgpTimetable(stored.Journey); err == nil {
		without := *stored
		without.Journey = nil
		if data, err := encodeMsgpDetails(&without, timetable); err == nil {
			return data, nil
		}
	}
	return json.Marshal(stored)
}

func encodeTrackerDetails(snapshot *RealtimeJourneySnapshot, schedule *TrackerSchedule) ([]byte, error) {
	// A later writer can emit inline rail during a rolling upgrade. Preserve the rail and timetable
	// while writing this revision's original JSON-compatible representation.
	if bytes.HasPrefix(snapshot.raw, []byte(msgpRailDetailsHeader)) || (snapshot.previous != nil && !isMsgpDetails(snapshot.raw) && !reflect.ValueOf(&snapshot.previous.DetailedRailInformation).Elem().IsZero()) {
		stored := storedRealtimeJourneyFromCTDF(snapshot.Journey)
		rail := snapshot.Journey.DetailedRailInformation
		stored.DetailedRail = &rail
		return encodeFullDetails(stored)
	}
	journey := snapshot.Journey.Journey
	if schedule == nil || journey == nil || journey.PrimaryIdentifier != schedule.timetable.PrimaryIdentifier ||
		journey.PrimaryIdentifier == snapshot.identifier || !journey.ModificationDateTime.Equal(schedule.timetable.ModificationDateTime) {
		return encodeFullDetails(storedRealtimeJourneyFromCTDF(snapshot.Journey))
	}

	stored := storedRealtimeJourneyWithoutSchedule(snapshot.Journey)
	if len(schedule.encodedMsgp) != 0 {
		if data, err := encodeMsgpDetails(stored, schedule.encodedMsgp); err == nil {
			return data, nil
		} else {
			// A binary encoding failure must not lose an otherwise valid update.
			log.Debug().Err(err).Msg("Using JSON for unsupported tracker details")
		}
	}
	encoded, err := schedule.jsonTimetable()
	if err != nil {
		return nil, err
	}
	return json.Marshal(storedTrackerSnapshot{
		storedRealtimeJourney: stored,
		Timetable:             encoded,
	})
}

// SaveRealtimeJourneyMerged retries a full-record update from a snapshot
// returned by FindForMergeUpdate, merging the caller's changes onto the latest
// stored version. Disjoint field
// changes are preserved; when both snapshots change the same field, the
// incoming update wins.
func SaveRealtimeJourneyMerged(ctx context.Context, snapshot *RealtimeJourneySnapshot) error {
	if snapshot == nil || snapshot.Journey == nil {
		return errors.New("realtime journey snapshot is required")
	}

	unlock, err := lockRealtimeJourneyUpdate(ctx, snapshot.identifier)
	if err != nil {
		return err
	}
	defer unlock()

	base := snapshot.previous
	if base == nil {
		return SaveRealtimeJourneySnapshot(ctx, snapshot)
	}

	updated := snapshot.Journey
	current, err := FindForTrackerUpdate(ctx, snapshot.identifier)
	if err != nil {
		return err
	}
	if current.Journey == nil {
		return ErrRealtimeJourneyConflict
	}
	for attempt := 0; attempt < 8; attempt++ {
		candidate := *current
		candidate.Journey = mergeRealtimeJourney(reflect.ValueOf(base), reflect.ValueOf(updated), reflect.ValueOf(current.Journey)).Interface().(*ctdf.RealtimeJourney)
		if err := SaveRealtimeJourneySnapshot(ctx, &candidate); !errors.Is(err, ErrRealtimeJourneyConflict) {
			if err == nil {
				*snapshot.Journey = *candidate.Journey
			}
			return err
		}
		latest, err := FindForTrackerUpdate(ctx, snapshot.identifier)
		if err != nil {
			return err
		}
		if latest.Journey == nil {
			return ErrRealtimeJourneyConflict
		}
		current = latest
	}
	return ErrRealtimeJourneyConflict
}

func lockRealtimeJourneyUpdate(ctx context.Context, identifier string) (func(), error) {
	var tokenBytes [16]byte
	if _, err := cryptorand.Read(tokenBytes[:]); err != nil {
		return nil, err
	}
	token := hex.EncodeToString(tokenBytes[:])
	key := fmt.Sprintf("realtime-journey:update-lock/%s", identifier)

	for {
		locked, err := redis_client.Client.SetNX(ctx, key, token, realtimeJourneyUpdateLockTTL).Result()
		if err != nil {
			return nil, err
		}
		if locked {
			return func() {
				_ = releaseRealtimeJourneyUpdateLockScript.Run(context.Background(), redis_client.Client, []string{key}, token).Err()
			}, nil
		}

		timer := time.NewTimer(10 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func mergeRealtimeJourney(base, updated, current reflect.Value) reflect.Value {
	if !base.IsValid() || !updated.IsValid() || !current.IsValid() || base.Type() != updated.Type() || base.Type() != current.Type() {
		return updated
	}
	if reflect.DeepEqual(updated.Interface(), base.Interface()) {
		return current
	}
	if reflect.DeepEqual(current.Interface(), base.Interface()) {
		return updated
	}
	switch updated.Kind() {
	case reflect.Pointer:
		if base.IsNil() || updated.IsNil() || current.IsNil() {
			return updated
		}
		merged := reflect.New(updated.Type().Elem())
		merged.Elem().Set(mergeRealtimeJourney(base.Elem(), updated.Elem(), current.Elem()))
		return merged
	case reflect.Struct:
		hasExportedField := false
		for i := 0; i < updated.NumField(); i++ {
			if updated.Type().Field(i).PkgPath == "" {
				hasExportedField = true
				break
			}
		}
		if !hasExportedField {
			return updated
		}
		merged := reflect.New(updated.Type()).Elem()
		merged.Set(current)
		for i := 0; i < updated.NumField(); i++ {
			if updated.Type().Field(i).PkgPath != "" {
				continue
			}
			merged.Field(i).Set(mergeRealtimeJourney(base.Field(i), updated.Field(i), current.Field(i)))
		}
		return merged
	case reflect.Map:
		if updated.IsNil() {
			return updated
		}
		merged := reflect.MakeMapWithSize(updated.Type(), current.Len()+updated.Len())
		if !current.IsNil() {
			iter := current.MapRange()
			for iter.Next() {
				merged.SetMapIndex(iter.Key(), iter.Value())
			}
		}
		keys := map[any]struct{}{}
		if !base.IsNil() {
			iter := base.MapRange()
			for iter.Next() {
				keys[iter.Key().Interface()] = struct{}{}
			}
		}
		iter := updated.MapRange()
		for iter.Next() {
			keys[iter.Key().Interface()] = struct{}{}
		}
		for keyValue := range keys {
			key := reflect.ValueOf(keyValue)
			baseValue, updatedValue, currentValue := base.MapIndex(key), updated.MapIndex(key), current.MapIndex(key)
			if !updatedValue.IsValid() {
				if baseValue.IsValid() {
					merged.SetMapIndex(key, reflect.Value{})
				}
				continue
			}
			if !baseValue.IsValid() || !currentValue.IsValid() {
				merged.SetMapIndex(key, updatedValue)
				continue
			}
			merged.SetMapIndex(key, mergeRealtimeJourney(baseValue, updatedValue, currentValue))
		}
		return merged
	default:
		return updated
	}
}

func cloneRealtimeJourney(journey *ctdf.RealtimeJourney) *ctdf.RealtimeJourney {
	if journey == nil {
		return nil
	}
	encoded, err := json.Marshal(journey)
	if err != nil {
		return journey
	}
	var clone ctdf.RealtimeJourney
	if err := json.Unmarshal(encoded, &clone); err != nil {
		return journey
	}
	clone.VehicleRefs = maps.Clone(journey.VehicleRefs)
	clone.VehicleRefObservedAt = maps.Clone(journey.VehicleRefObservedAt)
	if journey.Journey != nil && clone.Journey != nil {
		callCount := min(len(journey.Journey.Calls), len(clone.Journey.Calls))
		for index := 0; index < callCount; index++ {
			clone.Journey.Calls[index].FormationID = journey.Journey.Calls[index].FormationID
			clone.Journey.Calls[index].GTFSStopSequence = journey.Journey.Calls[index].GTFSStopSequence
			clone.Journey.Calls[index].HasGTFSStopSequence = journey.Journey.Calls[index].HasGTFSStopSequence
		}
	}
	clone.DarwinFormationLoadingObservedAt = journey.DarwinFormationLoadingObservedAt
	clone.DarwinFormationLoadingLocationByFID = maps.Clone(journey.DarwinFormationLoadingLocationByFID)
	clone.DarwinFormationLoadingSummaryFID = journey.DarwinFormationLoadingSummaryFID
	clone.DarwinFormationLoadingClearPending = journey.DarwinFormationLoadingClearPending
	clone.Occupancy = journey.Occupancy
	for key, previousStop := range journey.Stops {
		clonedStop := clone.Stops[key]
		if previousStop == nil || previousStop.Occupancy == nil || clonedStop == nil || clonedStop.Occupancy == nil {
			continue
		}
		occupancy := *previousStop.Occupancy
		clonedStop.Occupancy = &occupancy
	}
	return &clone
}

func SaveRealtimeJourneyMappings(ctx context.Context, realtimeJourney *ctdf.RealtimeJourney) error {
	if realtimeJourney == nil {
		return errors.New("realtime journey is required")
	}

	timeoutDuration := realtimeJourneyExpiration(realtimeJourney.TimeoutDurationMinutes)
	_, err := redis_client.Client.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		queueRealtimeJourneyMappings(ctx, pipe, realtimeJourney, timeoutDuration)
		return nil
	})
	return err
}

func queueRealtimeJourneyMappings(ctx context.Context, pipe redis.Pipeliner, realtimeJourney *ctdf.RealtimeJourney, timeoutDuration time.Duration) {
	if realtimeJourney.Journey != nil && realtimeJourney.Journey.PrimaryIdentifier != "" {
		pipe.Set(ctx, realtimeJourneyMappingKey("travigo-journeyid", realtimeJourney.Journey.PrimaryIdentifier), realtimeJourney.PrimaryIdentifier, timeoutDuration)
	}

	for mappingType, identifier := range realtimeJourney.OtherIdentifiers {
		pipe.Set(ctx, realtimeJourneyMappingKey(mappingType, identifier), realtimeJourney.PrimaryIdentifier, timeoutDuration)
	}
}

func UpdateRailDetailedAllocation(ctx context.Context, identifier string, detailedRailInformation ctdf.JourneyDetailedRail) error {
	receivedAt := time.Now().UTC()
	_, err := UpdateRailDetailedAllocationAt(ctx, identifier, detailedRailInformation, time.Time{}, time.Time{}, receivedAt, fmt.Sprintf("%020d", receivedAt.UnixNano()))
	return err
}

// UpdateRailDetailedAllocationAt stores an allocation only when its provider
// timestamp watermark or receipt order permits it. The comparison and write
// are atomic so un-timestamped updates cannot erase the last provider-time
// watermark and delayed retries cannot replace newer formations.
func UpdateRailDetailedAllocationAt(ctx context.Context, identifier string, detailedRailInformation ctdf.JourneyDetailedRail, observedAt, providerObservedAtWatermark, receivedAt time.Time, receivedAtOrder string) (bool, error) {
	if receivedAt.IsZero() {
		return false, errors.New("rail allocation receipt time is required")
	}

	detailedRailInformation.Trains = slices.Clone(detailedRailInformation.Trains)
	detailedRailInformation.Formations = nil
	for i := range detailedRailInformation.Trains {
		train := &detailedRailInformation.Trains[i]
		train.Carriages = slices.Clone(train.Carriages)
		for j := range train.Carriages {
			train.Carriages[j].Occupancy = -1
		}
	}
	detailedRailInformation.Trains = NormalizeRailTrainAllocations(detailedRailInformation.Trains)

	receivedAt = receivedAt.UTC()
	if receivedAtOrder == "" {
		receivedAtOrder = fmt.Sprintf("%020d", receivedAt.UnixNano())
	}
	allocation := storedRailAllocation{
		JourneyDetailedRail:  detailedRailInformation,
		Enriched:             true,
		ReceivedAtUnixMillis: receivedAt.UnixMilli(),
		ReceivedAtOrder:      receivedAtOrder,
	}
	if !observedAt.IsZero() {
		observedAt = observedAt.UTC()
		allocation.ObservedAt = &observedAt
		allocation.ObservedAtUnixMillis = observedAt.UnixMilli()
	}
	providerObservedAtWatermarkUnixMillis := int64(0)
	if !providerObservedAtWatermark.IsZero() {
		providerObservedAtWatermarkUnixMillis = providerObservedAtWatermark.UTC().UnixMilli()
	}
	detailedRailInformationJSON, err := marshalCacheAllocation(allocation)
	if err != nil {
		return false, err
	}

	updated, err := saveRailAllocationIfNewerScript.Run(
		ctx,
		redis_client.Client,
		[]string{
			realtimeJourneyRailDetailedKey("allocation", identifier),
			realtimeJourneyRailAllocationWatermarkKey(identifier),
		},
		detailedRailInformationJSON,
		int(railAllocationTTL.Seconds()),
		providerObservedAtWatermarkUnixMillis,
	).Int()
	if err != nil {
		return false, err
	}
	return updated == 1, nil
}

func UpdateRailDetailedLoading(ctx context.Context, identifier string, detailedRailInformation ctdf.JourneyDetailedRail) error {
	if identifier == "" {
		return nil
	}
	loadingInformation := ctdf.JourneyDetailedRail{}
	for _, train := range detailedRailInformation.Trains {
		loadingTrain := ctdf.RailTrain{
			ID:       train.ID,
			Position: train.Position,
		}

		for _, carriage := range train.Carriages {
			if carriage.Occupancy < 0 && carriage.OccupancyDataSourceID == "" {
				continue
			}

			loadingTrain.Carriages = append(loadingTrain.Carriages, ctdf.RailCarriage{
				ID:                    carriage.ID,
				Label:                 carriage.Label,
				VehicleID:             carriage.VehicleID,
				VehicleRole:           carriage.VehicleRole,
				VehiclePosition:       carriage.VehiclePosition,
				Occupancy:             carriage.Occupancy,
				OccupancyStatus:       carriage.OccupancyStatus,
				OccupancyObservedAt:   carriage.OccupancyObservedAt,
				OccupancyDataSourceID: carriage.OccupancyDataSourceID,
				OccupancyVehicleID:    carriage.OccupancyVehicleID,
			})
		}

		if len(loadingTrain.Carriages) > 0 {
			loadingInformation.Trains = append(loadingInformation.Trains, loadingTrain)
		}
	}

	if len(loadingInformation.Trains) == 0 {
		return nil
	}

	key := realtimeJourneyRailDetailedKey("loading", identifier)
	for attempt := 0; attempt < 5; attempt++ {
		err := redis_client.Client.Watch(ctx, func(tx *redis.Tx) error {
			merged := loadingInformation
			if raw, err := tx.Get(ctx, key).Bytes(); err == nil {
				var current ctdf.JourneyDetailedRail
				if err := unmarshalLoading(raw, &current); err != nil {
					return err
				}
				merged = mergeRailDetailedLoading(current, loadingInformation)
			} else if !errors.Is(err, redis.Nil) {
				return err
			}
			encoded, err := marshalLoading(merged)
			if err != nil {
				return err
			}
			_, err = tx.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
				pipe.Set(ctx, key, encoded, realtimeJourneyTTL(ctx, identifier))
				return nil
			})
			return err
		}, key)
		if !errors.Is(err, redis.TxFailedErr) {
			return err
		}
	}
	return redis.TxFailedErr
}

// ClearRailDetailedLoadingFormation removes one train's loading overlay while
// preserving any other formation occupancies on the journey.
func ClearRailDetailedLoadingFormation(ctx context.Context, identifier, formationID string) (bool, error) {
	if identifier == "" || strings.TrimSpace(formationID) == "" {
		return false, nil
	}
	formationID = strings.TrimSpace(formationID)
	key := realtimeJourneyRailDetailedKey("loading", identifier)
	ttl := realtimeJourneyTTL(ctx, identifier)
	for attempt := 0; attempt < 5; attempt++ {
		changed := false
		err := redis_client.Client.Watch(ctx, func(tx *redis.Tx) error {
			raw, err := tx.Get(ctx, key).Bytes()
			if errors.Is(err, redis.Nil) {
				return nil
			}
			if err != nil {
				return err
			}
			var loading ctdf.JourneyDetailedRail
			if err := unmarshalLoading(raw, &loading); err != nil {
				return err
			}
			trains := make([]ctdf.RailTrain, 0, len(loading.Trains))
			for _, train := range loading.Trains {
				if strings.TrimSpace(train.ID) == formationID {
					changed = true
					continue
				}
				trains = append(trains, train)
			}
			if !changed {
				return nil
			}
			if len(trains) == 0 {
				_, err = tx.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
					pipe.Del(ctx, key)
					return nil
				})
				return err
			}
			loading.Trains = trains
			updated, err := marshalLoading(loading)
			if err != nil {
				return err
			}
			_, err = tx.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
				pipe.Set(ctx, key, updated, ttl)
				return nil
			})
			return err
		}, key)
		if !errors.Is(err, redis.TxFailedErr) {
			return changed && err == nil, err
		}
	}
	return false, redis.TxFailedErr
}

// ClearRailDetailedLoading removes the carriage loading overlay when the
// realtime run's formation is no longer valid.
func ClearRailDetailedLoading(ctx context.Context, identifier string) error {
	if identifier == "" {
		return nil
	}
	return redis_client.Client.Del(ctx, realtimeJourneyRailDetailedKey("loading", identifier)).Err()
}

// ClearRailDetailedLoadingSource removes one provider's occupancy while
// retaining carriage data reported by other providers.
func ClearRailDetailedLoadingSource(ctx context.Context, identifier, sourceID string) error {
	_, err := clearRailDetailedLoadingSource(ctx, identifier, "", sourceID, time.Time{})
	return err
}

// ClearRailDetailedLoadingSourceAt ignores a clear older than the currently
// stored observation, so an out-of-order event cannot erase newer occupancy.
func ClearRailDetailedLoadingSourceAt(ctx context.Context, identifier, sourceID string, observedAt time.Time) error {
	_, err := clearRailDetailedLoadingSource(ctx, identifier, "", sourceID, observedAt)
	return err
}

// ClearRailDetailedLoadingFormationSource removes one provider's loading for a
// single formation while retaining all other providers and formations.
func ClearRailDetailedLoadingFormationSource(ctx context.Context, identifier, formationID, sourceID string) (bool, error) {
	return clearRailDetailedLoadingSource(ctx, identifier, formationID, sourceID, time.Time{})
}

// ClearRailDetailedLoadingFormationSourceAt preserves newer loading for the
// same formation when an older update arrives later.
func ClearRailDetailedLoadingFormationSourceAt(ctx context.Context, identifier, formationID, sourceID string, observedAt time.Time) (bool, error) {
	return clearRailDetailedLoadingSource(ctx, identifier, formationID, sourceID, observedAt)
}

func clearRailDetailedLoadingSource(ctx context.Context, identifier, formationID, sourceID string, observedAt time.Time) (bool, error) {
	if identifier == "" || sourceID == "" {
		return false, nil
	}
	key := realtimeJourneyRailDetailedKey("loading", identifier)
	formationID = strings.TrimSpace(formationID)
	for attempt := 0; attempt < 5; attempt++ {
		changed := false
		err := redis_client.Client.Watch(ctx, func(tx *redis.Tx) error {
			raw, err := tx.Get(ctx, key).Bytes()
			if errors.Is(err, redis.Nil) {
				return nil
			}
			if err != nil {
				return err
			}
			var loading ctdf.JourneyDetailedRail
			if err := unmarshalLoading(raw, &loading); err != nil {
				return err
			}
			trains := make([]ctdf.RailTrain, 0, len(loading.Trains))
			for _, train := range loading.Trains {
				if formationID != "" && strings.TrimSpace(train.ID) != formationID {
					trains = append(trains, train)
					continue
				}
				carriages := make([]ctdf.RailCarriage, 0, len(train.Carriages))
				for _, carriage := range train.Carriages {
					staleEnough := observedAt.IsZero() || carriage.OccupancyObservedAt.IsZero() || !carriage.OccupancyObservedAt.After(observedAt)
					if carriage.OccupancyDataSourceID == sourceID && staleEnough {
						changed = true
						continue
					}
					carriages = append(carriages, carriage)
				}
				if len(carriages) > 0 {
					train.Carriages = carriages
					trains = append(trains, train)
				}
			}
			if !changed {
				return nil
			}
			loading.Trains = trains
			_, err = tx.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
				if len(trains) == 0 {
					pipe.Del(ctx, key)
				} else {
					encoded, marshalErr := marshalLoading(loading)
					if marshalErr != nil {
						return marshalErr
					}
					pipe.Set(ctx, key, encoded, realtimeJourneyTTL(ctx, identifier))
				}
				return nil
			})
			return err
		}, key)
		if errors.Is(err, redis.TxFailedErr) {
			continue
		}
		return changed && err == nil, err
	}
	return false, redis.TxFailedErr
}

func IndexTFLDepartureBoardJourney(ctx context.Context, realtimeJourney *ctdf.RealtimeJourney) error {
	if realtimeJourney == nil {
		return errors.New("realtime journey is required")
	}

	indexedStopsKey := tflDepartureBoardIndexedStopsKey(realtimeJourney.PrimaryIdentifier)
	previousStopIDs, err := redis_client.Client.SMembers(ctx, indexedStopsKey).Result()
	if err != nil {
		return err
	}
	cleanupBefore := strconv.FormatInt(time.Now().Add(-30*time.Second).Unix(), 10)
	currentStopIDs := make([]interface{}, 0, len(realtimeJourney.Stops))
	type indexedStop struct {
		identifier string
		arrival    time.Time
	}
	indexedStops := make([]indexedStop, 0, len(realtimeJourney.Stops))
	earliestIndexedStops := make(map[string]time.Time, len(realtimeJourney.Stops))

	for _, stop := range realtimeJourney.Stops {
		if stop == nil || stop.TimeType != ctdf.RealtimeJourneyStopTimeEstimatedFuture || stop.ArrivalTime.IsZero() {
			continue
		}

		if arrival, ok := earliestIndexedStops[stop.StopRef]; !ok || stop.ArrivalTime.Before(arrival) {
			earliestIndexedStops[stop.StopRef] = stop.ArrivalTime
		}
	}
	for stopRef, arrival := range earliestIndexedStops {
		indexedStops = append(indexedStops, indexedStop{identifier: stopRef, arrival: arrival})
		currentStopIDs = append(currentStopIDs, stopRef)
	}

	// Performance Review [Set K] [PR129] [P2]: Each refresh removes/recreates all memberships and
	// repeats sorted-set cleanup per journey. ZADD already updates existing scores:
	// remove only departed memberships, update current scores, and consolidate stale
	// cleanup per stop/polling cycle. Preserve expiry and earliest-arrival handling
	// for repeated stops; measure Redis command volume at busy stations.
	_, err = redis_client.Client.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		for _, stopID := range previousStopIDs {
			pipe.ZRem(ctx, tflDepartureBoardStopKey(stopID), realtimeJourney.PrimaryIdentifier)
		}
		if len(previousStopIDs) > 0 {
			pipe.Del(ctx, indexedStopsKey)
		}

		for _, stop := range indexedStops {
			key := tflDepartureBoardStopKey(stop.identifier)
			pipe.ZRemRangeByScore(ctx, key, "-inf", cleanupBefore)
			pipe.ZAdd(ctx, key, redis.Z{
				Score:  float64(stop.arrival.Unix()),
				Member: realtimeJourney.PrimaryIdentifier,
			})
			pipe.Expire(ctx, key, time.Hour)
		}

		if len(currentStopIDs) > 0 {
			pipe.SAdd(ctx, indexedStopsKey, currentStopIDs...)
			pipe.Expire(ctx, indexedStopsKey, time.Hour)
		}
		return nil
	})
	return err
}

func UpdateLocationDescription(ctx context.Context, identifier string, description string) error {
	return redis_client.Client.Set(ctx, realtimeJourneyLocationDescriptionKey(identifier), description, realtimeJourneyTTL(ctx, identifier)).Err()
}

var updateLocationScript = redis.NewScript(locationObservedAtLua + `
local incoming = realtimeOrderingFields(ARGV[1])
local incomingObservedAt = locationObservedAtMillis(incoming)
local existingRaw = redis.call('GET', KEYS[1])
if existingRaw then
	local ok, existing = pcall(realtimeOrderingFields, existingRaw)
	if ok and type(existing) == 'table' then
		local existingObservedAt = locationObservedAtMillis(existing)
		if existingObservedAt > 0 and incomingObservedAt > 0 and incomingObservedAt < existingObservedAt then
			return 0
		end
	end
end

redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
if ARGV[3] == '1' then
	redis.pcall('GEOADD', KEYS[2], ARGV[4], ARGV[5], ARGV[6])
else
	redis.pcall('ZREM', KEYS[2], ARGV[6])
end
return 1
`)

func UpdateLocation(ctx context.Context, identifier string, location ctdf.Location, bearing float64, observedAt ...time.Time) error {
	return updateLocation(ctx, identifier, location, bearing, realtimeJourneyTTL(ctx, identifier), observedAt...)
}

func UpdateLocationForRealtimeJourney(ctx context.Context, realtimeJourney *ctdf.RealtimeJourney, location ctdf.Location, bearing float64, observedAt ...time.Time) error {
	if realtimeJourney == nil {
		return errors.New("realtime journey is required")
	}

	return updateLocation(ctx, realtimeJourney.PrimaryIdentifier, location, bearing, realtimeJourneyExpiration(realtimeJourney.TimeoutDurationMinutes), observedAt...)
}

func updateLocation(ctx context.Context, identifier string, location ctdf.Location, bearing float64, timeoutDuration time.Duration, observedAt ...time.Time) error {
	updatedAt := time.Now()
	if len(observedAt) > 0 && !observedAt[0].IsZero() {
		updatedAt = observedAt[0]
	}
	locationJSON, err := marshalCacheLocation(storedVehicleLocation{
		Location:             location,
		Bearing:              bearing,
		ObservedAt:           updatedAt,
		ObservedAtUnixMillis: updatedAt.UnixMilli(),
	})
	if err != nil {
		return err
	}

	point := location.Type == "Point" && len(location.Coordinates) >= 2
	longitude, latitude := float64(0), float64(0)
	pointFlag := "0"
	if point {
		longitude, latitude = location.Coordinates[0], location.Coordinates[1]
		pointFlag = "1"
	}
	_, err = updateLocationScript.Run(ctx, redis_client.Client,
		[]string{realtimeJourneyLocationKey(identifier), realtimeJourneyLocationGeoIndexKey()},
		locationJSON, timeoutDuration.Milliseconds(), pointFlag, longitude, latitude, identifier,
	).Result()
	return err
}

func realtimeJourneyTTL(ctx context.Context, identifier string) time.Duration {
	// Keep configured duration, not remaining TTL: each new location
	// observation renews its own overlay on the same policy.
	raw, err := redis_client.Client.Get(ctx, realtimeJourneyDetailsKey(identifier)).Bytes()
	if err != nil {
		return defaultRealtimeJourneyTTL
	}
	if isMsgpDetails(raw) {
		minutes, err := decodeMsgpDetailsTimeout(raw)
		if err != nil {
			return defaultRealtimeJourneyTTL
		}
		return realtimeJourneyExpiration(minutes)
	}

	var stored struct {
		TimeoutDurationMinutes int `json:"to"`
	}
	if err := json.Unmarshal(raw, &stored); err == nil && stored.TimeoutDurationMinutes > 0 {
		return realtimeJourneyExpiration(stored.TimeoutDurationMinutes)
	}

	var legacy struct {
		TimeoutDurationMinutes int
	}
	if err := json.Unmarshal(raw, &legacy); err == nil && legacy.TimeoutDurationMinutes > 0 {
		return realtimeJourneyExpiration(legacy.TimeoutDurationMinutes)
	}

	return defaultRealtimeJourneyTTL
}

func realtimeJourneyExpiration(timeoutDurationMinutes int) time.Duration {
	if timeoutDurationMinutes <= 0 {
		return defaultRealtimeJourneyTTL
	}
	return time.Duration(timeoutDurationMinutes) * time.Minute
}

func DeleteRealtimeJourneyDetails(ctx context.Context, identifier string) error {
	return redis_client.Client.Del(ctx, realtimeJourneyDetailsKey(identifier)).Err()
}
