package vehicletracker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/adjust/rmq/v5"
	"github.com/eko/gocache/lib/v4/cache"
	"github.com/eko/gocache/lib/v4/store"
	redisstore "github.com/eko/gocache/store/redis/v4"
	"github.com/redis/go-redis/v9"
	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/realtime/diagnostics"
	"github.com/travigo/travigo/pkg/realtime/journeyperformance"
	"github.com/travigo/travigo/pkg/realtime/telemetry"
	"github.com/travigo/travigo/pkg/realtime/vehicletracker/identifiers"
	"github.com/travigo/travigo/pkg/redis_client"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

var identificationCache *cache.Cache[string]

const numConsumers = 10
const batchSize = 200
const identificationCacheTTL = 90 * time.Minute
const suppressedSiriMatchTTL = 90 * time.Minute
const siriLocationRetryTTL = 10 * time.Minute
const gtfsJourneyOwnershipTTL = 8 * time.Hour
const maxSubmittedEventAge = 5 * time.Minute
const tflBusFallbackPublishTTL = 25 * time.Second

var touchIdentificationMapping = redis.NewScript(`
local mapping = redis.call("HMGET", KEYS[1], "journey_id", "last_updated", "fixed_expiry")
local journey_id = mapping[1]
if not journey_id then
  return {"", "missing"}
end
if journey_id == "N/A" then
  return {"", "suppressed"}
end

local last_updated = tonumber(mapping[2]) or 0
local incoming_updated = tonumber(ARGV[1])
if incoming_updated <= last_updated then
  return {"", "stale"}
end

redis.call("HSET", KEYS[1], "last_updated", ARGV[1])
if mapping[3] ~= "1" then
  redis.call("PEXPIRE", KEYS[1], ARGV[2])
end
return {journey_id, "updated"}
`)

var writeIdentificationMapping = redis.NewScript(`
-- A lookup that started on a miss must not replace a mapping another worker
-- has since populated, or restart an existing fixed expiry.
if ARGV[4] == "1" and redis.call("EXISTS", KEYS[1]) == 1 then
  return 0
end
redis.call("HSET", KEYS[1], "journey_id", ARGV[1], "last_updated", ARGV[2], "fixed_expiry", ARGV[4])
redis.call("PEXPIRE", KEYS[1], ARGV[3])
return 1
`)

func CreateIdentificationCache() {
	redisStore := redisstore.NewRedis(redis_client.Client, store.WithExpiration(identificationCacheTTL))

	identificationCache = cache.New[string](redisStore)
}
func StartConsumers(ctx context.Context, workers int, cacheBytes int64) {
	processTrackedJourneyCache.maxBytes = cacheBytes
	telemetry.ConfigureConsumers(workers)
	// Create Cache
	CreateIdentificationCache()

	// Run the background consumers
	log.Info().Msg("Starting realtime consumers")
	go journeyperformance.Run(ctx)

	queue, err := redis_client.QueueConnection.OpenQueue("realtime-queue")
	if err != nil {
		panic(err)
	}
	if err := queue.StartConsuming(int64(workers)*batchSize, 1*time.Second); err != nil {
		panic(err)
	}

	vehicleEnrichmentEnabled := startVehicleEnrichment(ctx)
	for i := 0; i < workers; i++ {
		go startRealtimeConsumer(queue, i, vehicleEnrichmentEnabled)
	}
}
func startRealtimeConsumer(queue rmq.Queue, id int, vehicleEnrichmentEnabled bool) {
	log.Info().Msgf("Starting realtime consumer %d", id)

	consumer := NewBatchConsumer(id)
	consumer.vehicleEnrichmentEnabled = vehicleEnrichmentEnabled
	if _, err := queue.AddBatchConsumer(fmt.Sprintf("realtime-queue-%d", id), batchSize, 2*time.Second, consumer); err != nil {
		panic(err)
	}
}

type BatchConsumer struct {
	id          int
	TfLBusQueue rmq.Queue
	*trackedJourneyCache
	vehicleEnrichmentEnabled bool
	locationCacheMu          sync.RWMutex
	locationCache            map[string]*time.Location
}

func NewBatchConsumer(id int) *BatchConsumer {
	tfLBusQueue, err := redis_client.QueueConnection.OpenQueue("tfl-bus-queue")
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to start notify queue")
	}

	return &BatchConsumer{
		id:                  id,
		TfLBusQueue:         tfLBusQueue,
		trackedJourneyCache: processTrackedJourneyCache,
		locationCache:       map[string]*time.Location{},
	}
}

func (consumer *BatchConsumer) Consume(batch rmq.Deliveries) {
	started := time.Now()
	telemetry.BatchStarted(consumer.id)
	defer func() { telemetry.Observe(telemetry.Batch, time.Since(started)); telemetry.BatchFinished(consumer.id) }()
	payloads := batch.Payloads()
	telemetry.Add(telemetry.Received, int64(len(payloads)))

	serviceAlertOperations := make([]mongo.WriteModel, 0, len(payloads))

	// Performance Review [Set M] [PR140] [P2] (tracker): A consumer handles up to 200 deliveries
	// serially, including identification, cold-cache hydration, Redis, and telemetry.
	// There is no total per-event work budget: Background contexts and expensive
	// fallback searches can delay the whole batch. Propagate bounded contexts through
	// those stages, distinguish timeouts from genuine no-match results, and consider
	// bounded work lanes keyed by journey before increasing prefetch or concurrency.
	// Measure event age and slow-stage time, not just deliveries per batch.
	for _, payload := range payloads {
		var vehicleUpdateEvent *VehicleUpdateEvent
		if err := json.Unmarshal([]byte(payload), &vehicleUpdateEvent); err != nil || vehicleUpdateEvent == nil {
			// The whole batch is acknowledged below. A malformed payload cannot
			// become processable through retry, so retaining it in rmq's
			// non-expiring rejected list only leaks Redis memory.
			telemetry.Add(telemetry.Malformed, 1)
			log.Warn().Err(err).Msg("Discarding malformed realtime event")
			continue
		}
		if isJourneyUpdateEvent(vehicleUpdateEvent) {
			recordDatasetProcessing(vehicleUpdateEvent, telemetry.DatasetEventReceived)
		}
		telemetry.QueueWaitEvent(vehicleUpdateEvent.SubmittedAt)
		// Legacy queue payloads have no submission time, so discard them with stale
		// events to let pre-upgrade backlog drain promptly.
		if vehicleUpdateEvent.SubmittedAt.IsZero() || time.Since(vehicleUpdateEvent.SubmittedAt) > maxSubmittedEventAge {
			telemetry.Add(telemetry.Stale, 1)
			recordDatasetProcessing(vehicleUpdateEvent, telemetry.DatasetEventStale)
			log.Debug().Time("submitted_at", vehicleUpdateEvent.SubmittedAt).Msg("Discarding stale realtime event")
			continue
		}

		if vehicleUpdateEvent.MessageType == VehicleUpdateEventTypeTrip || vehicleUpdateEvent.MessageType == VehicleUpdateEventTypeLocationOnly {
			hasActualUpdates := vehicleUpdateEvent.MessageType == VehicleUpdateEventTypeTrip &&
				len(vehicleUpdateEvent.VehicleLocationUpdate.ActualStopUpdates) > 0
			actualOnly := vehicleUpdateEvent.MessageType == VehicleUpdateEventTypeTrip &&
				hasActualUpdates &&
				len(vehicleUpdateEvent.VehicleLocationUpdate.StopUpdates) == 0 &&
				vehicleUpdateEvent.VehicleLocationUpdate.Location.Type == "" &&
				!vehicleUpdateEvent.VehicleLocationUpdate.Occupancy.OccupancyAvailable &&
				!hasRailCarriageData(vehicleUpdateEvent.VehicleLocationUpdate) &&
				!vehicleUpdateEvent.VehicleLocationUpdate.ClearVehicleOccupancy &&
				!vehicleUpdateEvent.VehicleLocationUpdate.ClearRailCarriageOccupancy
			if actualOnly {
				journeyID, err := identifyActualJourney(vehicleUpdateEvent)
				if err != nil {
					recordDatasetProcessing(vehicleUpdateEvent, telemetry.DatasetEventUnmatched)
					log.Debug().Err(err).Msg("Could not identify journey for actual stop observations")
				} else if journeyID != "" {
					recordDatasetProcessing(vehicleUpdateEvent, telemetry.DatasetEventMatched)
					if err := consumer.recordActualStopObservations(journeyID, vehicleUpdateEvent); err != nil {
						log.Error().Err(err).Str("journey", journeyID).Msg("Failed to record actual stop observations")
					}
				} else {
					recordDatasetProcessing(vehicleUpdateEvent, telemetry.DatasetEventUnmatched)
				}
				telemetry.HandledEvent(vehicleUpdateEvent.RecordedAt)
				continue
			}

			liveEvent := vehicleUpdateEvent
			if hasActualUpdates {
				journeyID, identifyErr := identifyActualJourney(vehicleUpdateEvent)
				if identifyErr == nil && journeyID != "" {
					if recordErr := consumer.recordActualStopObservations(journeyID, vehicleUpdateEvent); recordErr != nil {
						log.Warn().Err(recordErr).Str("journey", journeyID).Msg("Failed to queue independently matched actual stop observations")
					}
				} else {
					log.Debug().Err(identifyErr).Msg("Skipping actual history without a direct scheduled journey match")
				}
				// Never let the live GPS fallback turn an unmatched provider actual
				// into historical evidence for a guessed journey.
				liveEvent = copyWithoutActualStopUpdates(vehicleUpdateEvent)
			}
			identifiedJourneyID := consumer.identifyVehicle(liveEvent, liveEvent.SourceType, liveEvent.VehicleLocationUpdate.IdentifyingInformation)

			if identifiedJourneyID != "" {
				recordDatasetProcessing(vehicleUpdateEvent, telemetry.DatasetEventMatched)
				updateStarted := time.Now()
				consumer.recordVehicleArrival(identifiedJourneyID, liveEvent)
				if vehicleUpdateEvent.MessageType == VehicleUpdateEventTypeTrip {
					if !hasRealtimeUpdateData(liveEvent.VehicleLocationUpdate) {
						recordDatasetProcessing(vehicleUpdateEvent, telemetry.DatasetEventNoUsableUpdate)
					}
					err := consumer.updateRealtimeJourney(identifiedJourneyID, liveEvent)
					if err != nil {
						telemetry.Add(telemetry.UpdateFailed, 1)
						recordDatasetProcessing(vehicleUpdateEvent, telemetry.DatasetEventUpdateFailed)
						log.Error().Err(err).Str("dataset", realtimeEventDatasetID(vehicleUpdateEvent)).
							Str("local_id", vehicleUpdateEvent.LocalID).Msg("Failed to update realtime journey")
					} else if hasRealtimeUpdateData(liveEvent.VehicleLocationUpdate) {
						recordDatasetProcessing(vehicleUpdateEvent, telemetry.DatasetEventHandlerSucceeded)
					}
				} else if vehicleUpdateEvent.MessageType == VehicleUpdateEventTypeLocationOnly {
					err := consumer.updateRealtimeJourneyLocationOnly(identifiedJourneyID, vehicleUpdateEvent)
					if err != nil {
						telemetry.Add(telemetry.UpdateFailed, 1)
						recordDatasetProcessing(vehicleUpdateEvent, telemetry.DatasetEventUpdateFailed)
						log.Error().Err(err).Msg("Failed to update realtime journey location only")
					} else {
						recordDatasetProcessing(vehicleUpdateEvent, telemetry.DatasetEventHandlerSucceeded)
					}
				}
				switch vehicleUpdateEvent.SourceType {
				case "siri-vm":
					telemetry.Observe(telemetry.SiriTripUpdate, time.Since(updateStarted))
				case "GTFS-RT":
					telemetry.Observe(telemetry.GTFSTripUpdate, time.Since(updateStarted))
				}
			} else {
				recordDatasetProcessing(vehicleUpdateEvent, telemetry.DatasetEventUnmatched)
				log.Debug().Interface("event", vehicleUpdateEvent.VehicleLocationUpdate.IdentifyingInformation).Msg("Couldnt identify journey")
			}
		} else if vehicleUpdateEvent.MessageType == VehicleUpdateEventTypeServiceAlert {
			alertStarted := time.Now()
			telemetry.Add(telemetry.ServiceAlerts, 1)
			telemetry.Add(telemetry.ServiceAlertReferences, int64(len(vehicleUpdateEvent.ServiceAlertUpdate.IdentifyingInformation)))

			references := vehicleUpdateEvent.ServiceAlertUpdate.IdentifyingInformation
			var tripMatches []string
			if vehicleUpdateEvent.SourceType == "GTFS-RT" || vehicleUpdateEvent.SourceType == "siri-lite" {
				for _, ref := range references {
					if ref["TripID"] != "" || ref["VehicleJourneyRef"] != "" || ref["DatedVehicleJourneyRef"] != "" {
						telemetry.Add(telemetry.ServiceAlertJourneyLookups, 1)
					}
				}
				if vehicleUpdateEvent.SourceType == "GTFS-RT" {
					var err error
					tripMatches, err = identifiers.ResolveAlertTrips(references)
					if err != nil {
						// Leave the stored alert intact. The next feed refresh can
						// resolve the failed trips without replacing it with a partial match.
						log.Warn().Err(err).Msg("Failed to resolve service alert trips")
						telemetry.Observe(telemetry.AlertProcessing, time.Since(alertStarted))
						telemetry.HandledEvent(vehicleUpdateEvent.RecordedAt)
						continue
					}
				} else {
					tripMatches = make([]string, len(references))
					for i, identifyingInformation := range references {
						if identifyingInformation["TripID"] == "" && identifyingInformation["VehicleJourneyRef"] == "" && identifyingInformation["DatedVehicleJourneyRef"] == "" {
							continue
						}
						tripMatches[i], _ = (&identifiers.SiriLite{IdentifyingInformation: identifyingInformation}).IdentifyJourney()
					}
				}
			}

			var matchedIdentifiers []string
			for i, identifyingInformation := range references {
				if len(tripMatches) > 0 && tripMatches[i] != "" {
					matchedIdentifiers = append(matchedIdentifiers, tripMatches[i])
				}
				if stopID := consumer.identifyStop(vehicleUpdateEvent.SourceType, identifyingInformation); stopID != "" {
					matchedIdentifiers = append(matchedIdentifiers, stopID)
				}
				if serviceID := consumer.identifyService(vehicleUpdateEvent.SourceType, identifyingInformation); serviceID != "" {
					matchedIdentifiers = append(matchedIdentifiers, serviceID)
				}
			}

			writeModel, _ := consumer.updateServiceAlert(matchedIdentifiers, vehicleUpdateEvent)
			if writeModel != nil {
				serviceAlertOperations = append(serviceAlertOperations, writeModel)
			}
			telemetry.Observe(telemetry.AlertProcessing, time.Since(alertStarted))
		}
		telemetry.HandledEvent(vehicleUpdateEvent.RecordedAt)
	}

	if len(serviceAlertOperations) > 0 {
		serviceAlertsCollection := database.GetCollection("service_alerts")

		startTime := time.Now()
		_, err := serviceAlertsCollection.BulkWrite(context.Background(), serviceAlertOperations, &options.BulkWriteOptions{})
		log.Info().Int("Length", len(serviceAlertOperations)).Str("Time", time.Now().Sub(startTime).String()).Msg("Bulk write service_alerts")

		if err != nil {
			log.Fatal().Err(err).Msg("Failed to bulk write Service Alerts")
		}
	}

	// Performance Review [Set M] [PR141] [P2] (tracker): rmq v5.2.0 Deliveries.Ack loops serially
	// over deliveries, issuing one LREM each. A 200-item batch needs 200 initial Redis
	// calls, plus retries for dependency errors; Ack stops retrying on success,
	// ErrorNotFound or consuming shutdown. The consumer cannot process its next batch
	// while acknowledgement stalls. Profile this separately and evaluate batching with
	// per-delivery outcomes and unchanged retry semantics.
	ackStarted := time.Now()
	ackErrors := batch.Ack()
	telemetry.Observe(telemetry.Ack, time.Since(ackStarted))
	if len(ackErrors) > 0 {
		for _, err := range ackErrors {
			log.Fatal().Err(err).Msg("Failed to consume realtime event")
		}
	}
}

func isJourneyUpdateEvent(event *VehicleUpdateEvent) bool {
	return event != nil && (event.MessageType == VehicleUpdateEventTypeTrip || event.MessageType == VehicleUpdateEventTypeLocationOnly)
}

func realtimeEventDatasetID(event *VehicleUpdateEvent) string {
	if event == nil || event.DataSource == nil {
		return ""
	}
	return event.DataSource.DatasetID
}

func recordDatasetProcessing(event *VehicleUpdateEvent, outcome telemetry.DatasetProcessingOutcome) {
	if !isJourneyUpdateEvent(event) {
		return
	}
	telemetry.RecordDatasetProcessing(realtimeEventDatasetID(event), outcome)
}

func identifyActualJourney(event *VehicleUpdateEvent) (string, error) {
	if event == nil || event.VehicleLocationUpdate == nil {
		return "", nil
	}
	info := event.VehicleLocationUpdate.IdentifyingInformation
	var journeyID string
	var identifyErr error
	switch event.SourceType {
	case "siri-lite":
		journeyID, identifyErr = (&identifiers.SiriLite{IdentifyingInformation: info}).IdentifyJourney()
	case "GTFS-RT":
		journeyID, identifyErr = (&identifiers.GTFSRT{IdentifyingInformation: info}).IdentifyJourney()
	case "siri-vm":
		currentTime := event.RecordedAt
		if currentTime.IsZero() {
			currentTime = time.Now()
		}
		identifier := identifiers.SiriVM{IdentifyingInformation: info, CurrentTime: currentTime}
		if event.DataSource != nil {
			identifier.SourceDataset = event.DataSource.DatasetID
		}
		journeyID, identifyErr = identifier.IdentifyJourney()
	default:
		identifyErr = fmt.Errorf("actual stop matching is unsupported for source %q", event.SourceType)
	}
	return journeyID, identifyErr
}

func copyWithoutActualStopUpdates(event *VehicleUpdateEvent) *VehicleUpdateEvent {
	copyEvent := *event
	if event.VehicleLocationUpdate != nil {
		update := *event.VehicleLocationUpdate
		update.ActualStopUpdates = nil
		copyEvent.VehicleLocationUpdate = &update
	}
	return &copyEvent
}

func (consumer *BatchConsumer) recordActualStopObservations(journeyID string, event *VehicleUpdateEvent) error {
	if event == nil || event.VehicleLocationUpdate == nil || len(event.VehicleLocationUpdate.ActualStopUpdates) == 0 {
		return nil
	}
	currentTime := event.RecordedAt
	if currentTime.IsZero() {
		currentTime = time.Now()
	}
	serviceDate, err := time.Parse(ctdf.YearMonthDayFormat, event.VehicleLocationUpdate.Timeframe)
	if err != nil {
		return fmt.Errorf("invalid realtime timeframe %q: %w", event.VehicleLocationUpdate.Timeframe, err)
	}
	cachedJourney, err := consumer.getCachedTrackedJourney(journeyID, currentTime)
	if err != nil {
		return err
	}
	if cachedJourney.Journey == nil {
		return fmt.Errorf("journey %s could not be loaded", journeyID)
	}
	if cachedJourney.Journey.Availability != nil && !cachedJourney.Journey.Availability.MatchDate(serviceDate) {
		return nil
	}
	actualJourney := &ctdf.RealtimeJourney{
		PrimaryIdentifier: journeyID,
		Journey:           cachedJourney.Journey,
		Service:           cachedJourney.Journey.Service,
		JourneyRunDate:    serviceDate,
	}
	return queueActualStopObservations(context.Background(), actualJourney, cachedJourney.StopOccurrences,
		event.VehicleLocationUpdate.ActualStopUpdates, event, currentTime)
}

func (consumer *BatchConsumer) identifyStop(sourceType string, identifyingInformation map[string]string) string {
	if sourceType == "GTFS-RT" {
		stopIdentifier := identifiers.GTFSRT{
			IdentifyingInformation: identifyingInformation,
		}
		stop, err := stopIdentifier.IdentifyStop()

		if err != nil {
			return ""
		}

		return stop
	} else if sourceType == "siri-sx" {
		stopIdentifier := identifiers.SiriSX{
			IdentifyingInformation: identifyingInformation,
		}
		stop, err := stopIdentifier.IdentifyStop()

		if err != nil {
			return ""
		}

		return stop
	} else if sourceType == "siri-lite" {
		stop, err := (&identifiers.SiriLite{IdentifyingInformation: identifyingInformation}).IdentifyStop()
		if err != nil {
			return ""
		}
		return stop
	} else {
		log.Error().Str("sourcetype", sourceType).Msg("Unknown sourcetype")
		return ""
	}
}

func (consumer *BatchConsumer) identifyService(sourceType string, identifyingInformation map[string]string) string {
	if sourceType == "GTFS-RT" {
		serviceIdentifier := identifiers.GTFSRT{
			IdentifyingInformation: identifyingInformation,
		}
		service, err := serviceIdentifier.IdentifyService()

		if err != nil {
			return ""
		}

		return service
	} else if sourceType == "siri-sx" {
		serviceIdentifier := identifiers.SiriSX{
			IdentifyingInformation: identifyingInformation,
		}
		service, err := serviceIdentifier.IdentifyService()

		if err != nil {
			return ""
		}

		return service
	} else if sourceType == "siri-lite" {
		service, err := (&identifiers.SiriLite{IdentifyingInformation: identifyingInformation}).IdentifyService()
		if err != nil {
			return ""
		}
		return service
	} else {
		log.Error().Str("sourcetype", sourceType).Msg("Unknown sourcetype")
		return ""
	}
}

func (consumer *BatchConsumer) identifyVehicle(vehicleUpdateEvent *VehicleUpdateEvent, sourceType string, identifyingInformation map[string]string) string {
	started := time.Now()
	defer func() {
		elapsed := time.Since(started)
		telemetry.Observe(telemetry.Identification, elapsed)
		switch sourceType {
		case "siri-vm":
			telemetry.Observe(telemetry.SiriTripIdentification, elapsed)
		case "GTFS-RT":
			telemetry.Observe(telemetry.GTFSTripIdentification, elapsed)
		}
	}()
	currentTime := time.Now()
	yearNumber, weekNumber := currentTime.ISOWeek()
	identifyEventsIndexName := fmt.Sprintf("realtime-identify-events-%d-%d", yearNumber, weekNumber)

	operatorRef := identifyingInformation["OperatorRef"]

	// Performance Review [Set L] [PR142] [P1] (tracker): This Lua check orders admission, not commits.
	// Two workers can accept older then newer observations but save them in reverse
	// order; different LocalIDs can also resolve to the same journey. SaveRealtimeJourney
	// has no source-version check to reject the older snapshot. Before adding parallelism,
	// serialize by canonical journey/run or use a commit version check spanning state,
	// location, history and emitted events. Keep independent location/prediction streams
	// distinct where their timestamps differ.
	journeyID, mappingFound, err := touchExistingIdentificationMapping(context.Background(), vehicleUpdateEvent.LocalID, vehicleUpdateEvent.RecordedAt)
	if err != nil {
		log.Warn().Err(err).Str("local_id", vehicleUpdateEvent.LocalID).Msg("Failed to read realtime identification mapping")
	}
	if mappingFound {
		if sourceType == "siri-vm" && journeyID != "" && consumer.gtfsOwnsJourney(vehicleUpdateEvent, identifyingInformation, journeyID) {
			telemetry.Add(telemetry.SiriGTFSSuppressedCached, 1)
			consumer.recordSiriIdentificationOutcome(vehicleUpdateEvent, identifyingInformation, false, "suppressed_by_gtfs_same_journey")
			return ""
		}
		consumer.recordSiriIdentificationOutcome(vehicleUpdateEvent, identifyingInformation, journeyID != "" && journeyID != "N/A", "cached")
		return journeyID
	}

	{
		var journey string
		var err error

		// TODO use an interface here to reduce duplication
		if sourceType == "siri-vm" {
			// perform the actual sirivm
			journeyIdentifier := identifiers.SiriVM{
				IdentifyingInformation: identifyingInformation,
				CurrentTime:            vehicleUpdateEvent.RecordedAt,
			}
			if vehicleUpdateEvent.DataSource != nil {
				journeyIdentifier.SourceDataset = vehicleUpdateEvent.DataSource.DatasetID
			}
			journey, err = journeyIdentifier.IdentifyJourney()

			// TODO yet another special TfL only thing that shouldn't be here
			if err != nil && identifyingInformation["OperatorRef"] == "gb-noc-TFLO" {
				publishTfLBusFallback(consumer.TfLBusQueue, vehicleUpdateEvent, identifyingInformation)
			}
		} else if sourceType == "GTFS-RT" {
			journeyIdentifier := identifiers.GTFSRT{
				IdentifyingInformation: identifyingInformation,
			}
			journey, err = journeyIdentifier.IdentifyJourney()
		} else if sourceType == "siri-lite" {
			journey, err = (&identifiers.SiriLite{IdentifyingInformation: identifyingInformation}).IdentifyJourney()
		} else if sourceType == "siri-sx" {
			return "" // TODO not now
		} else {
			log.Error().Str("sourcetype", sourceType).Msg("Unknown sourcetype")
			return ""
		}

		if err != nil {
			if locationJourneyID := consumer.identifyJourneyFromLocation(vehicleUpdateEvent, sourceType, identifyingInformation); locationJourneyID != "" {
				storeIdentificationMapping(context.Background(), vehicleUpdateEvent.LocalID, locationJourneyID, vehicleUpdateEvent.RecordedAt, identificationCacheTTL)
				consumer.recordSiriIdentificationOutcome(vehicleUpdateEvent, identifyingInformation, true, "location_matched")
				return locationJourneyID
			}

			// The Redis miss marker limits retries for this vehicle run. SIRI
			// uses a shorter window so GPS can recover as the vehicle moves.
			ttl := identificationCacheTTL
			if sourceType == "siri-vm" {
				ttl = siriLocationRetryTTL
			}
			storeIdentificationMapping(context.Background(), vehicleUpdateEvent.LocalID, "N/A", vehicleUpdateEvent.RecordedAt, ttl)

			// Set cross dataset ID
			if vehicleUpdateEvent.VehicleLocationUpdate != nil && vehicleUpdateEvent.VehicleLocationUpdate.VehicleIdentifier != "" {
				identificationCache.Set(context.Background(), fmt.Sprintf("failedvehicleid/%s/%s", identifyingInformation["LinkedDataset"], vehicleUpdateEvent.VehicleLocationUpdate.VehicleIdentifier), sourceType)
			}

			// Temporary https://github.com/travigo/travigo/issues/43
			// TODO dont just compare the string value here!!
			errorCode := "UNKNOWN"
			switch err.Error() {
			case "Could not find referenced Operator":
				errorCode = "NONREF_OPERATOR"
			case "Could not find related Service":
				errorCode = "NONREF_SERVICE"
			case "Could not find related Journeys":
				errorCode = "NONREF_JOURNEY"
			case "Could not narrow down to single Journey with departure time. Now zero":
				errorCode = "JOURNEYNARROW_ZERO"
			case "Could not narrow down to single Journey by time. Still many remaining":
				errorCode = "JOURNEYNARROW_MANY"
			case "Could not find referenced trip":
				errorCode = "NONREF_TRIP"
			}

			// Record the failed identification event
			diagnostics.Identification(identifyEventsIndexName, false, func() any {
				return RealtimeIdentifyFailureElasticEvent{
					Timestamp: time.Now(),

					Success:    false,
					FailReason: errorCode,
					Outcome:    "unmatched",

					Operator: operatorRef,
					Service:  identifyingInformation["PublishedLineName"],
					Trip:     identifyingInformation["TripID"],

					ServiceNameRef:                 identifyingInformation["ServiceNameRef"],
					VehicleJourneyRef:              identifyingInformation["VehicleJourneyRef"],
					DatedVehicleJourneyRef:         identifyingInformation["DatedVehicleJourneyRef"],
					TicketMachineJourneyCode:       identifyingInformation["TicketMachineJourneyCode"],
					BlockRef:                       identifyingInformation["BlockRef"],
					OriginRef:                      identifyingInformation["OriginRef"],
					DestinationRef:                 identifyingInformation["DestinationRef"],
					DirectionRef:                   identifyingInformation["DirectionRef"],
					OriginAimedDepartureTime:       identifyingInformation["OriginAimedDepartureTime"],
					OriginAimedDepartureTimeStatus: siriAimedDepartureTimeStatus(identifyingInformation["OriginAimedDepartureTime"]),
					FramedVehicleJourneyDate:       identifyingInformation["FramedVehicleJourneyDate"],

					Datasource: fmt.Sprintf("%s-%s", vehicleUpdateEvent.DataSource.ProviderID, vehicleUpdateEvent.DataSource.DatasetID),

					SourceType: sourceType,
				}
			})

			return ""
		}
		journeyID = journey
		if sourceType == "siri-vm" && consumer.gtfsOwnsJourney(vehicleUpdateEvent, identifyingInformation, journeyID) {
			// Reuse the match while continuing to check current GTFS ownership.
			storeIdentificationMappingWithFixedExpiry(context.Background(), vehicleUpdateEvent.LocalID, journeyID, vehicleUpdateEvent.RecordedAt, suppressedSiriMatchTTL)
			telemetry.Add(telemetry.SiriGTFSSuppressedFresh, 1)
			consumer.recordSiriIdentificationOutcome(vehicleUpdateEvent, identifyingInformation, false, "suppressed_by_gtfs_same_journey")
			return ""
		}

		storeIdentificationMapping(context.Background(), vehicleUpdateEvent.LocalID, journeyID, vehicleUpdateEvent.RecordedAt, identificationCacheTTL)

		if sourceType == "GTFS-RT" {
			storeGTFSJourneyOwnership(context.Background(), vehicleUpdateEvent, identifyingInformation, journeyID)
		}

		// Record the successful identification event
		diagnostics.Identification(identifyEventsIndexName, true, func() any {
			return RealtimeIdentifyFailureElasticEvent{
				Timestamp: currentTime,

				Success: true,
				Outcome: "matched",

				Operator: operatorRef,
				Service:  identifyingInformation["PublishedLineName"],
				Trip:     identifyingInformation["TripID"],

				ServiceNameRef:                 identifyingInformation["ServiceNameRef"],
				VehicleJourneyRef:              identifyingInformation["VehicleJourneyRef"],
				DatedVehicleJourneyRef:         identifyingInformation["DatedVehicleJourneyRef"],
				TicketMachineJourneyCode:       identifyingInformation["TicketMachineJourneyCode"],
				BlockRef:                       identifyingInformation["BlockRef"],
				OriginRef:                      identifyingInformation["OriginRef"],
				DestinationRef:                 identifyingInformation["DestinationRef"],
				DirectionRef:                   identifyingInformation["DirectionRef"],
				OriginAimedDepartureTime:       identifyingInformation["OriginAimedDepartureTime"],
				OriginAimedDepartureTimeStatus: siriAimedDepartureTimeStatus(identifyingInformation["OriginAimedDepartureTime"]),
				FramedVehicleJourneyDate:       identifyingInformation["FramedVehicleJourneyDate"],

				Datasource: fmt.Sprintf("%s-%s", vehicleUpdateEvent.DataSource.ProviderID, vehicleUpdateEvent.DataSource.DatasetID),

				SourceType: sourceType,
			}
		})
	}

	return journeyID
}

func publishTfLBusFallback(queue rmq.Queue, event *VehicleUpdateEvent, identifyingInformation map[string]string) {
	if event.VehicleLocationUpdate == nil {
		return
	}
	plate := event.VehicleLocationUpdate.VehicleIdentifier
	line := identifyingInformation["PublishedLineName"]
	if plate == "" || line == "" {
		return
	}

	departure := identifyingInformation["OriginAimedDepartureTime"]
	identity := fmt.Sprintf("%s\x00%s\x00%s", line, plate, departure)
	if departure == "" {
		identity = event.LocalID
	}
	if identity == "" {
		return
	}
	digest := sha256.Sum256([]byte(identity))
	deduplicationKey := "tfl-bus-fallback:" + hex.EncodeToString(digest[:])
	ctx := context.Background()
	claimed, err := redis_client.Client.SetNX(ctx, deduplicationKey, "1", tflBusFallbackPublishTTL).Result()
	if err != nil {
		log.Warn().Err(err).Msg("Failed to claim TfL bus fallback publish")
		return
	}
	if !claimed {
		return
	}

	fallbackEvent := map[string]any{
		"LocalID":                  event.LocalID,
		"SubmittedAt":              time.Now().UTC(),
		"Line":                     line,
		"DirectionRef":             identifyingInformation["DirectionRef"],
		"NumberPlate":              plate,
		"OriginRef":                identifyingInformation["OriginRef"],
		"DestinationRef":           identifyingInformation["DestinationRef"],
		"OriginAimedDepartureTime": identifyingInformation["OriginAimedDepartureTime"],
	}
	payload, err := json.Marshal(fallbackEvent)
	if err == nil {
		err = queue.PublishBytes(payload)
	}
	if err != nil {
		_ = redis_client.Client.Del(ctx, deduplicationKey).Err()
		log.Warn().Err(err).Str("line", line).Str("vehicle", plate).Msg("Failed to publish TfL bus fallback event")
	}
}

func gtfsJourneyOwnershipKey(linkedDataset, vehicleID, timeframe string) string {
	return fmt.Sprintf("realtime-gtfs-journey:%s:%s:%s", linkedDataset, vehicleID, timeframe)
}

func storeGTFSJourneyOwnership(ctx context.Context, event *VehicleUpdateEvent, information map[string]string, journeyID string) {
	if event == nil || event.VehicleLocationUpdate == nil || journeyID == "" {
		return
	}
	vehicleID := event.VehicleLocationUpdate.VehicleIdentifier
	if vehicleID == "" {
		return
	}
	key := gtfsJourneyOwnershipKey(information["LinkedDataset"], vehicleID, event.VehicleLocationUpdate.Timeframe)
	if err := redis_client.Client.Set(ctx, key, journeyID, gtfsJourneyOwnershipTTL).Err(); err != nil {
		log.Warn().Err(err).Str("vehicle_id", vehicleID).Str("journey_id", journeyID).Msg("Failed to store GTFS journey ownership")
	}
}

func (consumer *BatchConsumer) gtfsOwnsJourney(event *VehicleUpdateEvent, information map[string]string, journeyID string) bool {
	if event == nil || event.VehicleLocationUpdate == nil || journeyID == "" {
		return false
	}
	vehicleID := event.VehicleLocationUpdate.VehicleIdentifier
	if vehicleID == "" {
		return false
	}
	key := gtfsJourneyOwnershipKey(information["LinkedDataset"], vehicleID, event.VehicleLocationUpdate.Timeframe)
	gtfsJourneyID, err := redis_client.Client.Get(context.Background(), key).Result()
	if err != nil && err != redis.Nil {
		log.Warn().Err(err).Str("vehicle_id", vehicleID).Msg("Failed to read GTFS journey ownership")
		return false
	}
	return gtfsJourneyID == journeyID
}

func realtimeIdentificationMappingKey(localID string) string {
	return fmt.Sprintf("realtime-identification:%s", localID)
}

func (consumer *BatchConsumer) recordSiriIdentificationOutcome(event *VehicleUpdateEvent, information map[string]string, success bool, outcome string) {

	if event == nil || event.SourceType != "siri-vm" {
		return
	}
	year, week := event.RecordedAt.ISOWeek()
	index := fmt.Sprintf("realtime-identify-events-%d-%d", year, week)
	diagnostics.Identification(index, success, func() any {
		return RealtimeIdentifyFailureElasticEvent{
			Timestamp: event.RecordedAt, Success: success, Outcome: outcome,
			Operator: information["OperatorRef"], Service: information["PublishedLineName"], Trip: information["VehicleJourneyRef"],
			ServiceNameRef: information["ServiceNameRef"], VehicleJourneyRef: information["VehicleJourneyRef"], BlockRef: information["BlockRef"],
			DatedVehicleJourneyRef: information["DatedVehicleJourneyRef"], TicketMachineJourneyCode: information["TicketMachineJourneyCode"],
			OriginRef: information["OriginRef"], DestinationRef: information["DestinationRef"], DirectionRef: information["DirectionRef"],
			OriginAimedDepartureTime: information["OriginAimedDepartureTime"], OriginAimedDepartureTimeStatus: siriAimedDepartureTimeStatus(information["OriginAimedDepartureTime"]),
			FramedVehicleJourneyDate: information["FramedVehicleJourneyDate"],
			SourceType:               event.SourceType,
			Datasource:               fmt.Sprintf("%s-%s", event.DataSource.ProviderID, event.DataSource.DatasetID),
		}
	})
}

func touchExistingIdentificationMapping(ctx context.Context, localID string, recordedAt time.Time) (string, bool, error) {
	result, err := touchIdentificationMapping.Run(
		ctx,
		redis_client.Client,
		[]string{realtimeIdentificationMappingKey(localID)},
		recordedAt.UnixNano(),
		identificationCacheTTL.Milliseconds(),
	).StringSlice()
	if err != nil {
		return "", false, err
	}
	if len(result) != 2 {
		return "", false, nil
	}

	return result[0], result[1] != "missing", nil
}

func storeIdentificationMapping(ctx context.Context, localID string, journeyID string, recordedAt time.Time, ttl time.Duration) {
	storeIdentificationMappingWithExpiry(ctx, localID, journeyID, recordedAt, ttl, false)
}

func storeIdentificationMappingWithFixedExpiry(ctx context.Context, localID string, journeyID string, recordedAt time.Time, ttl time.Duration) {
	storeIdentificationMappingWithExpiry(ctx, localID, journeyID, recordedAt, ttl, true)
}

func storeIdentificationMappingWithExpiry(ctx context.Context, localID string, journeyID string, recordedAt time.Time, ttl time.Duration, fixedExpiry bool) {
	err := writeIdentificationMapping.Run(ctx, redis_client.Client, []string{realtimeIdentificationMappingKey(localID)},
		journeyID, recordedAt.UnixNano(), ttl.Milliseconds(), fixedExpiry,
	).Err()
	if err != nil {
		log.Warn().Err(err).Str("local_id", localID).Msg("Failed to store realtime identification mapping")
	}
}
