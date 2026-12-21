package vehicletracker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/travigo/travigo/pkg/realtime/internal/cachewire"
	"math"
	"time"
	"unicode/utf8"

	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/realtime/vehicletracker/internal/historywire"
	"github.com/travigo/travigo/pkg/redis_client"
)

const vehicleHistoryTTL = 15 * time.Minute

const vehicleHistoryMagic = "TVVH"
const vehicleHistoryVersion = vehicleHistoryMagic + "\x01"
const maxVehicleHistoryWireBytes = 1 << 20

var saveVehicleHistory = redis.NewScript(`
local current = redis.call('GET', KEYS[1])
if ARGV[4] then
	if current ~= ARGV[4] then
		return false
	end
elseif current then
	local timestamp
	if string.sub(current, 1, 4) == 'TVVH' then
		if string.byte(current, 5) ~= 1 then return false end
		local sep = string.find(current, '\n', 6, true)
		if not sep then return current end
		timestamp = string.sub(current, 6, sep - 1)
	else
		local ok, history = pcall(cjson.decode, current)
		timestamp = ok and type(history) == 'table' and history.recorded_at
	end
	if type(timestamp) == 'string' then
		if not string.match(timestamp, '^%d%d%d%d%-%d%d%-%d%dT%d%d:%d%d:%d%d[%.%d]*Z$') then
			return current
		end
		-- Go's UTC timestamps sort by time once the trailing Z is removed.
		if string.sub(timestamp, 1, -2) >= string.sub(ARGV[2], 1, -2) then
			return false
		end
	end
end
redis.call('SET', KEYS[1], ARGV[1], 'EX', ARGV[3])
return false
`)

type vehicleJourneyHistory struct {
	Block      string    `json:"block,omitempty"`
	JourneyID  string    `json:"journey_id"`
	Progress   float64   `json:"progress"`
	RecordedAt time.Time `json:"recorded_at"`
}

func vehicleHistoryKey(event *VehicleUpdateEvent) string {
	if event == nil || event.VehicleLocationUpdate == nil {
		return ""
	}
	vehicleID := event.VehicleLocationUpdate.VehicleIdentifier
	datasetID := event.VehicleLocationUpdate.IdentifyingInformation["LinkedDataset"]
	if vehicleID == "" || datasetID == "" {
		return ""
	}
	return fmt.Sprintf("realtime-vehicle-history:%s:%s", datasetID, vehicleID)
}

func loadVehicleJourneyHistory(ctx context.Context, event *VehicleUpdateEvent) *vehicleJourneyHistory {
	key := vehicleHistoryKey(event)
	if key == "" {
		return nil
	}
	value, err := redis_client.Client.Get(ctx, key).Bytes()
	if err != nil {
		return nil
	}
	var history vehicleJourneyHistory
	if decodeVehicleHistory(value, &history) != nil || history.JourneyID == "" {
		return nil
	}
	return &history
}

func storeVehicleJourneyHistory(ctx context.Context, key string, recordedAt time.Time, journeyID string, progress float64, block string) {
	storeVehicleJourneyHistoryWithFormat(ctx, key, recordedAt, journeyID, progress, block, true)
}

func storeVehicleJourneyHistoryWithFormat(ctx context.Context, key string, recordedAt time.Time, journeyID string, progress float64, block string, binary bool) {
	if journeyID == "" {
		return
	}
	recordedAt = recordedAt.UTC()
	history := vehicleJourneyHistory{JourneyID: journeyID, Progress: progress, RecordedAt: recordedAt}
	history.Block = block
	value, err := encodeVehicleHistory(history, binary)
	if err != nil {
		return
	}
	args := []interface{}{value, recordedAt.Format(time.RFC3339Nano), int64(vehicleHistoryTTL / time.Second)}
	legacy, err := saveVehicleHistory.Run(ctx, redis_client.Client, []string{key}, args...).Text()
	if err != nil {
		return
	}

	// Older writers could store an offset instead of UTC. Parse it in Go and
	// conditionally replace the same value so a concurrent write still wins.
	var previous vehicleJourneyHistory
	if decodeVehicleHistory([]byte(legacy), &previous) == nil && !recordedAt.After(previous.RecordedAt) {
		return
	}
	_ = saveVehicleHistory.Run(ctx, redis_client.Client, []string{key}, append(args, legacy)...).Err()
}

func encodeVehicleHistory(h vehicleJourneyHistory, binary bool) ([]byte, error) {
	if !binary || !utf8.ValidString(h.Block) || !utf8.ValidString(h.JourneyID) ||
		h.RecordedAt.Year() < 0 || h.RecordedAt.Year() > 9999 || math.IsNaN(h.Progress) || math.IsInf(h.Progress, 0) {
		return json.Marshal(h)
	}
	v := historywire.History{Block: h.Block, JourneyID: h.JourneyID, Progress: h.Progress}
	if len(h.Block)+len(h.JourneyID) > maxVehicleHistoryWireBytes-128 {
		return json.Marshal(h)
	}
	prefix := append(make([]byte, 0, len(vehicleHistoryVersion)+32+v.Msgsize()), vehicleHistoryVersion...)
	prefix = h.RecordedAt.UTC().AppendFormat(prefix, time.RFC3339Nano)
	prefix = append(prefix, '\n')
	return v.MarshalMsg(prefix)
}

func decodeVehicleHistory(raw []byte, h *vehicleJourneyHistory) error {
	if !bytes.HasPrefix(raw, []byte(vehicleHistoryMagic)) {
		return json.Unmarshal(raw, h)
	}
	if len(raw) > cachewire.MaxPayloadBytes || !bytes.HasPrefix(raw, []byte(vehicleHistoryVersion)) {
		return fmt.Errorf("unsupported vehicle history format")
	}
	ts, body, ok := bytes.Cut(raw[len(vehicleHistoryVersion):], []byte{'\n'})
	if !ok || len(ts) > 30 {
		return fmt.Errorf("invalid vehicle history timestamp")
	}
	at, err := time.Parse(time.RFC3339Nano, string(ts))
	if err != nil {
		return err
	}
	var v historywire.History
	rest, err := v.UnmarshalMsg(body)
	if err != nil {
		return err
	}
	if len(rest) != 0 || !utf8.ValidString(v.Block) || !utf8.ValidString(v.JourneyID) || math.IsNaN(v.Progress) || math.IsInf(v.Progress, 0) {
		return fmt.Errorf("invalid vehicle history payload")
	}
	*h = vehicleJourneyHistory{Block: v.Block, JourneyID: v.JourneyID, Progress: v.Progress, RecordedAt: at}
	return nil
}

func scoreLocationCandidate(distance, progress float64, journeyID string, history *vehicleJourneyHistory) float64 {
	score := distance
	if history == nil || history.JourneyID != journeyID {
		return score
	}
	score -= 50
	if progress+0.05 < history.Progress {
		score += 200
	}
	return score
}
