package realtimestore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/redis_client"
)

// VehicleEnrichmentStream records enrichment jobs alongside their journey creation.
const VehicleEnrichmentStream = "realtime-journey:vehicle-enrichment"

type vehicleEnrichmentState struct {
	CreationDateTime    time.Time       `json:"cdt"`
	VehicleRegistration string          `json:"vrn"`
	DetailedBus         json.RawMessage `json:"bus"`
}

func (journey vehicleEnrichmentState) needsEnrichment(createdAt time.Time, registration string) bool {
	return journey.CreationDateTime.Equal(createdAt) && journey.VehicleRegistration == registration && len(journey.DetailedBus) == 0
}

// VehicleEnrichmentPending checks that the queued job still applies to the live journey.
func VehicleEnrichmentPending(ctx context.Context, identifier string, createdAt time.Time, registration string) (bool, error) {
	raw, err := redis_client.Client.Get(ctx, realtimeJourneyDetailsKey(identifier)).Bytes()
	if errors.Is(err, redis.Nil) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if isMsgpDetails(raw) {
		stored, _, err := decodeMsgpDetails(raw)
		if err != nil {
			return false, err
		}
		return storedNeedsEnrichment(stored, createdAt, registration), nil
	}

	var journey vehicleEnrichmentState
	if err := json.Unmarshal(raw, &journey); err != nil {
		return false, err
	}
	return journey.needsEnrichment(createdAt, registration), nil
}

func storedNeedsEnrichment(stored *storedRealtimeJourney, createdAt time.Time, registration string) bool {
	return stored.CreationDateTime.Equal(createdAt) && stored.VehicleRegistration == registration && stored.DetailedBus == nil
}

var saveBusDetailsScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[1] then
	return 0
end
redis.call('SET', KEYS[1], ARGV[2], 'KEEPTTL')
return 1
`)

// UpdateBusDetails attaches enrichment from the creation event to the same
// tracked run, preserving intervening prediction updates and the Redis expiry.
func UpdateBusDetails(ctx context.Context, identifier string, createdAt time.Time, details ctdf.JourneyDetailedBus) error {
	key := realtimeJourneyDetailsKey(identifier)
	for range 4 {
		raw, err := redis_client.Client.Get(ctx, key).Bytes()
		if errors.Is(err, redis.Nil) {
			return nil
		}
		if err != nil {
			return err
		}

		updated, err := enrichStoredJourney(raw, createdAt, details)
		if err != nil || updated == nil {
			return err
		}

		applied, err := saveBusDetailsScript.Run(ctx, redis_client.Client, []string{key}, raw, updated).Bool()
		if err != nil || applied {
			return err
		}
	}
	return ErrRealtimeJourneyConflict
}

func enrichStoredJourney(raw []byte, createdAt time.Time, details ctdf.JourneyDetailedBus) ([]byte, error) {
	if isMsgpDetails(raw) {
		stored, timetable, err := decodeMsgpDetails(raw)
		if err != nil {
			return nil, err
		}
		if !storedNeedsEnrichment(stored, createdAt, details.RegistrationNumber) {
			return nil, nil
		}
		stored.DetailedBus = &details
		// Keep the wire format and exact timetable bytes of the existing
		// snapshot. This patch neither creates a key nor renews its TTL.
		return encodeMsgpDetails(stored, timetable)
	}

	var journey vehicleEnrichmentState
	if err := json.Unmarshal(raw, &journey); err != nil {
		return nil, err
	}
	if !journey.needsEnrichment(createdAt, details.RegistrationNumber) {
		return nil, nil
	}

	// Upgrade historic compact JSON on the first actual patch. The raw bytes
	// remain the CAS token and the script retains the original TTL.
	var stored storedRealtimeJourney
	decoder := json.NewDecoder(bytes.NewReader(raw))
	// Never drop an unknown extension when upgrading a historical record.
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&stored); err != nil {
		return nil, err
	}
	if stored.PrimaryIdentifier == "" {
		return nil, fmt.Errorf("missing compact snapshot identifier")
	}
	stored.DetailedBus = &details
	return encodeFullDetails(&stored)
}
