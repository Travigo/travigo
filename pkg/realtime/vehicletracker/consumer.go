package vehicletracker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/adjust/rmq/v5"
	"github.com/cespare/xxhash/v2"
	"github.com/redis/go-redis/v9"
	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/dataimporter/formats/gtfs/nyct"
	"github.com/travigo/travigo/pkg/realtime/diagnostics"
	"github.com/travigo/travigo/pkg/realtime/journeyperformance"
	"github.com/travigo/travigo/pkg/realtime/telemetry"
	"github.com/travigo/travigo/pkg/realtime/vehicletracker/identifiers"
	"github.com/travigo/travigo/pkg/redis_client"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const numConsumers = 10
const batchSize = 200

// RMQ sleeps after each prefetch pass, even with a backlog. Give partial
// batches two more polls to fill before processing what is available.
const trackerPollInterval = 100 * time.Millisecond
const trackerBatchWait = 250 * time.Millisecond

const identificationCacheTTL = 90 * time.Minute
const suppressedSiriMatchTTL = 90 * time.Minute
const identificationMissTTL = 10 * time.Minute
const gtfsPositionWindow = 2 * time.Minute

// Retain the observation through queue delays. Freshness is measured against
// the SIRI observation, never the time at which a worker dequeued it.
const gtfsJourneyOwnershipTTL = maxSubmittedEventAge + gtfsPositionWindow
const maxSubmittedEventAge = 5 * time.Minute
const tflBusFallbackPublishTTL = 25 * time.Second

const gtfsOwnershipLua = `
local function owns(key, journey, cutoff)
  local owner = redis.call("HMGET", key, "journey", "observed_ms")
  return owner[1] == journey and tonumber(owner[2]) >= tonumber(cutoff)
end
`

var touchIdentificationMapping = redis.NewScript(gtfsOwnershipLua + `
local mapping = redis.call("HMGET", KEYS[1], "journey_id", "last_updated", "fixed_expiry", "evidence", ARGV[4], "service_date")
local journey_id = mapping[1]
if not journey_id then
  return {"", "missing"}
end
if journey_id == "N/A" then
  -- A new stream or first useful evidence can resolve a miss. Ordinary
  -- movement and advancing lists of predicted stops must not restart lookup.
  if not mapping[5] or (ARGV[3] ~= "" and mapping[4] == "" and tonumber(ARGV[1]) > tonumber(mapping[5])) then
    return {"", "missing"}
  end
  return {"", "suppressed"}
end
-- A stop-dependent identity is valid only for that ordered evidence.
-- Never let an inferred GPS match preempt a direct timetable lookup.
if (mapping[4] and mapping[4] ~= "" and mapping[4] ~= ARGV[5]) or
   (mapping[3] == "1" and ARGV[4] == "prediction") then
  return {"", "missing"}
end
local incoming = tonumber(ARGV[1])
if mapping[5] and incoming <= tonumber(mapping[5]) then
  return {"", "stale"}
end
redis.call("HSET", KEYS[1], ARGV[4], ARGV[1])
if incoming > tonumber(mapping[2] or 0) then
  redis.call("HSET", KEYS[1], "last_updated", ARGV[1])
end
if mapping[3] ~= "1" and (not mapping[6] or mapping[6] == "") then
  redis.call("PEXPIRE", KEYS[1], ARGV[2])
end
if KEYS[2] and owns(KEYS[2], journey_id, ARGV[6]) then
  return {"", "owned"}
end
return {journey_id, "updated", mapping[6] or ""}
`)

var writeIdentificationMapping = redis.NewScript(`
local existing = redis.call("HMGET", KEYS[1], "journey_id", "last_updated", ARGV[6], "fixed_expiry")
if existing[1] and existing[1] ~= "N/A" then
  if ARGV[4] == "1" or ARGV[1] == "N/A" then return 0 end
  if existing[4] ~= "1" and existing[3] and tonumber(existing[3]) >= tonumber(ARGV[2]) then return 0 end
end
local latest = ARGV[2]
if existing[1] ~= ARGV[1] then
  redis.call("DEL", KEYS[1])
elseif existing[2] and tonumber(existing[2]) > tonumber(latest) then
  latest = existing[2]
end
redis.call("HSET", KEYS[1], "journey_id", ARGV[1], "last_updated", latest, "fixed_expiry", ARGV[4], "evidence", ARGV[5], ARGV[6], ARGV[2], "service_date", ARGV[7])
redis.call("PEXPIRE", KEYS[1], ARGV[3])
return 1
`)

func StartConsumers(ctx context.Context, workers int, cacheBytes int64) {
	processTrackedJourneyCache.maxBytes = cacheBytes
	telemetry.ConfigureConsumers(workers)
	identifiers.WatchPublications(ctx)

	// Run the background consumers
	log.Info().Msg("Starting realtime consumers")
	go journeyperformance.Run(ctx)

	queue, err := redis_client.QueueConnection.OpenQueue("realtime-queue")
	if err != nil {
		panic(err)
	}
	if err := queue.StartConsuming(int64(workers)*batchSize, trackerPollInterval); err != nil {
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
	if _, err := queue.AddBatchConsumer(fmt.Sprintf("realtime-queue-%d", id), batchSize, trackerBatchWait, consumer); err != nil {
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
	telemetry.Add(telemetry.Received, int64(len(batch)))

	serviceAlertOperations := make([]mongo.WriteModel, 0, len(batch))

	// Performance Review [Set M] [PR140] [P2] (tracker): A consumer handles up to 200 deliveries
	// serially, including identification, cold-cache hydration, Redis, and telemetry.
	// There is no total per-event work budget: Background contexts and expensive
	// fallback searches can delay the whole batch. Propagate bounded contexts through
	// those stages, distinguish timeouts from genuine no-match results, and consider
	// bounded work lanes keyed by journey before increasing prefetch or concurrency.
	// Measure event age and slow-stage time, not just deliveries per batch.
	for _, delivery := range batch {
		vehicleUpdateEvent, err := DecodeRealtimeQueueEvent([]byte(delivery.Payload()))
		if err != nil || vehicleUpdateEvent == nil {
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
		// Queue events without a submission time cannot safely be retained
		// longer than the normal freshness window.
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
				hasActualUpdates && vehicleUpdateEvent.VehicleLocationUpdate.TripDelaySeconds == nil &&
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
			if liveEvent.MessageType == VehicleUpdateEventTypeTrip && !hasRealtimeUpdateData(liveEvent.VehicleLocationUpdate) {
				recordDatasetProcessing(liveEvent, telemetry.DatasetEventNoUsableUpdate)
				telemetry.HandledEvent(liveEvent.RecordedAt)
				continue
			}
			if version := identifiers.Publication(liveEvent.VehicleLocationUpdate.IdentifyingInformation["LinkedDataset"]); version != "" {
				liveEvent.LocalID += "@" + version
			}
			identifiedJourneyID, outcome := consumer.identifyVehicle(liveEvent, liveEvent.SourceType, liveEvent.VehicleLocationUpdate.IdentifyingInformation)

			recordDatasetProcessing(vehicleUpdateEvent, outcome)
			if identifiedJourneyID != "" {
				if liveEvent.SourceType == "GTFS-RT" {
					bindGTFSStops(liveEvent.VehicleLocationUpdate, identifiedJourneyID)
				}
				updateStarted := time.Now()
				if vehicleUpdateEvent.MessageType == VehicleUpdateEventTypeTrip {
					err := consumer.updateRealtimeJourney(identifiedJourneyID, liveEvent)
					if err != nil {
						telemetry.Add(telemetry.UpdateFailed, 1)
						recordDatasetProcessing(vehicleUpdateEvent, telemetry.DatasetEventUpdateFailed)
						log.Error().Err(err).Str("dataset", realtimeEventDatasetID(vehicleUpdateEvent)).
							Str("local_id", vehicleUpdateEvent.LocalID).Msg("Failed to update realtime journey")
					} else {
						recordDatasetProcessing(vehicleUpdateEvent, telemetry.DatasetEventHandlerSucceeded)
					}
				} else if vehicleUpdateEvent.MessageType == VehicleUpdateEventTypeLocationOnly {
					err := consumer.updateRealtimeJourneyLocationOnly(identifiedJourneyID, liveEvent)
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
			} else if outcome == telemetry.DatasetEventUnmatched {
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
				if serviceID, _ := identifyService(vehicleUpdateEvent.SourceType, identifyingInformation); serviceID != "" {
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

	ackStarted := time.Now()
	ackErrors := redis_client.AckRealtimeDeliveries(batch)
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
		journeyID, identifyErr = identifyGTFS(event, info, nil)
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

func identifyService(sourceType string, info map[string]string) (string, error) {
	switch sourceType {
	case "GTFS-RT":
		return (&identifiers.GTFSRT{IdentifyingInformation: info}).IdentifyService()
	case "siri-sx":
		return (&identifiers.SiriSX{IdentifyingInformation: info}).IdentifyService()
	case "siri-lite":
		return (&identifiers.SiriLite{IdentifyingInformation: info}).IdentifyService()
	default:
		return "", fmt.Errorf("unsupported service source %q", sourceType)
	}
}

func (consumer *BatchConsumer) identifyVehicle(vehicleUpdateEvent *VehicleUpdateEvent, sourceType string, identifyingInformation map[string]string) (string, telemetry.DatasetProcessingOutcome) {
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
	ownershipKey := ""
	var siriDay time.Time
	update := vehicleUpdateEvent.VehicleLocationUpdate
	if sourceType == "siri-vm" {
		// Match the service day used by the identifier, including feeds
		// which send a year-one frame instead of omitting it.
		siriDay = identifiers.SiriServiceDate(update.Timeframe, vehicleUpdateEvent.RecordedAt)
		update.Timeframe = siriDay.Format(ctdf.YearMonthDayFormat)
		if update.VehicleIdentifier != "" {
			ownershipKey = gtfsJourneyOwnershipKey(identifyingInformation["LinkedDataset"], update.VehicleIdentifier, update.Timeframe)
		}
	}
	mapping := admissionFor(vehicleUpdateEvent, identifyingInformation)
	journeyID, status, err := mapping.touch(context.Background(), ownershipKey)
	if mapping.date != "" {
		update.Timeframe = mapping.date
	}
	if err != nil {
		log.Warn().Err(err).Str("local_id", vehicleUpdateEvent.LocalID).Msg("Failed to read realtime identification mapping")
	}
	if status != "" && status != "missing" {
		if status == "owned" {
			telemetry.Add(telemetry.SiriGTFSSuppressedCached, 1)
			consumer.recordSiriIdentificationOutcome(vehicleUpdateEvent, identifyingInformation, false, "suppressed_by_gtfs_same_journey")
			return "", telemetry.DatasetEventSuppressed
		}
		if status == "stale" {
			return "", telemetry.DatasetEventSuperseded
		}
		if status == "suppressed" {
			return "", telemetry.DatasetEventCachedMiss
		}
		consumer.recordSiriIdentificationOutcome(vehicleUpdateEvent, identifyingInformation, true, "cached")
		return journeyID, telemetry.DatasetEventMatched
	}

	{
		var journey string
		var matchedByLocation bool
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
			journey, matchedByLocation, err = identifySiriJourney(journeyIdentifier, siriDay, update.Location)

			// TODO yet another special TfL only thing that shouldn't be here
			if err != nil && identifyingInformation["OperatorRef"] == "gb-noc-TFLO" {
				publishTfLBusFallback(consumer.TfLBusQueue, vehicleUpdateEvent, identifyingInformation)
			}
		} else if sourceType == "GTFS-RT" {
			journey, err = identifyGTFS(vehicleUpdateEvent, identifyingInformation, &mapping)
		} else if sourceType == "siri-lite" {
			journey, err = (&identifiers.SiriLite{IdentifyingInformation: identifyingInformation}).IdentifyJourney()
		} else if sourceType == "siri-sx" {
			return "", telemetry.DatasetEventUnmatched // TODO not now
		} else {
			log.Error().Str("sourcetype", sourceType).Msg("Unknown sourcetype")
			return "", telemetry.DatasetEventUnmatched
		}

		if err != nil || matchedByLocation {
			if err != nil && !identifiers.IsJourneyMiss(err) {
				log.Warn().Err(err).Str("dataset", realtimeEventDatasetID(vehicleUpdateEvent)).Msg("Journey lookup failed without caching")
				return "", telemetry.DatasetEventLookupFailed
			}
			var locationJourneyID string
			if matchedByLocation {
				locationJourneyID = journey
			} else if err != identifiers.ErrInactiveTrip && err != identifiers.ErrBODSDeparture &&
				err != identifiers.ErrSiriArrivalAmbiguous && identifyingInformation[GTFSChange] == "" {
				// GPS considers a wider departure window and cannot enforce a SIRI arrival tie.
				var lookupErr error
				locationJourneyID, lookupErr = consumer.identifyJourneyFromLocation(vehicleUpdateEvent, sourceType, identifyingInformation)
				if lookupErr != nil {
					log.Warn().Err(lookupErr).Str("dataset", realtimeEventDatasetID(vehicleUpdateEvent)).Msg("Location lookup failed without caching")
					return "", telemetry.DatasetEventLookupFailed
				}
			}
			if locationJourneyID != "" {
				// Reassess inferred identities periodically even on a busy feed.
				if mapping.undated {
					mapping.date = update.Timeframe
				}
				mapping.store(context.Background(), locationJourneyID, 2*time.Minute, true, mapping.stops)
				if sourceType == "siri-vm" && consumer.gtfsOwnsJourney(vehicleUpdateEvent, identifyingInformation, locationJourneyID) {
					telemetry.Add(telemetry.SiriGTFSSuppressedFresh, 1)
					consumer.recordSiriIdentificationOutcome(vehicleUpdateEvent, identifyingInformation, false, "suppressed_by_gtfs_same_journey")
					return "", telemetry.DatasetEventSuppressed
				}
				consumer.recordSiriIdentificationOutcome(vehicleUpdateEvent, identifyingInformation, true, "location_matched")
				return locationJourneyID, telemetry.DatasetEventMatched
			}

			ttl := identificationMissTTL
			if sourceType == "GTFS-RT" && !mapping.undated && (err == identifiers.ErrInactiveTrip || (identifiers.IsUnknownTrip(err) && identifyingInformation["RouteID"] == "")) {
				// Only a new timetable can resolve this dated identity. Publication
				// changes the key immediately, even during the longer backoff.
				ttl = identificationCacheTTL
			}
			mapping.store(context.Background(), "N/A", ttl, false, mapping.evidence)

			// Temporary https://github.com/travigo/travigo/issues/43
			// TODO dont just compare the string value here!!
			errorCode := "UNKNOWN"
			switch err.Error() {
			case "Could not find referenced Operator":
				errorCode = "NONREF_OPERATOR"
			case "Could not find related Service":
				errorCode = "NONREF_SERVICE"
			case "Could not find related Journeys", identifiers.ErrBODSDeparture.Error():
				errorCode = "NONREF_JOURNEY"
			case "Could not narrow down to single Journey with departure time. Now zero":
				errorCode = "JOURNEYNARROW_ZERO"
			case "Could not narrow down to single Journey by time. Still many remaining", identifiers.ErrSiriArrivalAmbiguous.Error():
				errorCode = "JOURNEYNARROW_MANY"
			case identifiers.ErrAmbiguousTrip.Error():
				errorCode = "AMBIGUOUS_TRIP"
			case identifiers.ErrInactiveTrip.Error():
				errorCode = "INACTIVE_TRIP"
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

			return "", telemetry.DatasetEventUnmatched
		}
		journeyID = journey
		if sourceType == "siri-vm" && consumer.gtfsOwnsJourney(vehicleUpdateEvent, identifyingInformation, journeyID) {
			// Reuse the match while continuing to check current GTFS ownership.
			mapping.store(context.Background(), journeyID, suppressedSiriMatchTTL, true, "")
			telemetry.Add(telemetry.SiriGTFSSuppressedFresh, 1)
			consumer.recordSiriIdentificationOutcome(vehicleUpdateEvent, identifyingInformation, false, "suppressed_by_gtfs_same_journey")
			return "", telemetry.DatasetEventSuppressed
		}

		ttl := identificationCacheTTL
		if mapping.undated {
			ttl = 5 * time.Minute
		}
		mapping.store(context.Background(), journeyID, ttl, false, mapping.requiredStops)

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

	return journeyID, telemetry.DatasetEventMatched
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
	identity := fmt.Sprintf("%s\x00%s\x00%s\x00%s", line, plate, departure, identifyingInformation["VehicleJourneyRef"])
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
		"VehicleJourneyRef":        identifyingInformation["VehicleJourneyRef"],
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
	return fmt.Sprintf("realtime-gtfs-position:v2:%s:%s:%s", linkedDataset, vehicleID, timeframe)
}

func positionTime(event *VehicleUpdateEvent) time.Time {
	if at := event.VehicleLocationUpdate.PositionRecordedAt; at != nil && !at.IsZero() {
		return *at
	}
	return event.RecordedAt
}

var claimGTFSPosition = redis.NewScript(`
local previous = redis.call("HGET", KEYS[1], "observed_ms")
if previous and tonumber(previous) >= tonumber(ARGV[2]) then return 0 end
redis.call("HSET", KEYS[1], "journey", ARGV[1], "observed_ms", ARGV[2])
redis.call("PEXPIRE", KEYS[1], ARGV[3])
return 1
`)

var checkGTFSPosition = redis.NewScript(gtfsOwnershipLua + `
return owns(KEYS[1], ARGV[1], ARGV[2]) and 1 or 0
`)

func storeGTFSJourneyOwnership(ctx context.Context, event *VehicleUpdateEvent, information map[string]string, journeyID string) {
	if event == nil || event.VehicleLocationUpdate == nil || journeyID == "" {
		return
	}
	vehicleID := event.VehicleLocationUpdate.VehicleIdentifier
	if vehicleID == "" {
		return
	}
	key := gtfsJourneyOwnershipKey(information["LinkedDataset"], vehicleID, event.VehicleLocationUpdate.Timeframe)
	observed := positionTime(event)
	if observed.IsZero() || observed.After(time.Now().Add(time.Minute)) || event.VehicleLocationUpdate.Location.Type != "Point" || len(event.VehicleLocationUpdate.Location.Coordinates) < 2 {
		return
	}
	if err := claimGTFSPosition.Run(ctx, redis_client.Client, []string{key}, journeyID, observed.UnixMilli(), gtfsJourneyOwnershipTTL.Milliseconds()).Err(); err != nil {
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
	owned, err := checkGTFSPosition.Run(context.Background(), redis_client.Client, []string{key}, journeyID, positionTime(event).Add(-gtfsPositionWindow).UnixMilli()).Int()
	if err != nil && err != redis.Nil {
		log.Warn().Err(err).Str("vehicle_id", vehicleID).Msg("Failed to read GTFS journey ownership")
		return false
	}
	return owned == 1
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

type identificationAdmission struct {
	id, stream           string
	evidence             string // change detector for cached misses
	stops, requiredStops string // ordered stop fingerprint, enforced only for ambiguous trips
	date                 string
	at, positionAt       time.Time
	undated              bool
}

func observationStream(event *VehicleUpdateEvent) string {
	if event.SourceType != "GTFS-RT" {
		return "last_updated"
	}
	u := event.VehicleLocationUpdate
	if u.TripDelaySeconds != nil || u.IdentifyingInformation[GTFSChange] != "" {
		return "prediction"
	}
	for _, stop := range u.StopUpdates {
		if stopUpdateHasTimePrediction(stop) {
			return "prediction"
		}
	}
	return "position"
}

func admissionFor(event *VehicleUpdateEvent, info map[string]string) identificationAdmission {
	u := event.VehicleLocationUpdate
	m := identificationAdmission{id: event.LocalID, at: event.RecordedAt, positionAt: positionTime(event), stream: observationStream(event), evidence: identificationEvidence(u)}
	if event.SourceType == "GTFS-RT" {
		m.undated = info["TripStartDate"] == "" && info["LinkedDataset"] != nyct.SubwayDataset
		m.id = identifiers.GTFSMappingID(m.id, info["RouteID"], info["DirectionID"], m.undated)
		if len(u.StopUpdates) > 0 || u.AtStop != nil {
			h := xxhash.New()
			for _, stop := range u.StopUpdates {
				if stop.StopID != "" {
					h.WriteString(stop.StopID)
					h.WriteString("\x00")
				}
			}
			if u.AtStop != nil {
				h.WriteString(u.AtStop.StopID)
			}
			m.stops = strconv.FormatUint(h.Sum64(), 16)
		}
	}
	return m
}

func (m *identificationAdmission) touch(ctx context.Context, ownershipKey string) (string, string, error) {
	keys := []string{identifiers.MappingKey(m.id)}
	if ownershipKey != "" {
		keys = append(keys, ownershipKey)
	}
	at := m.positionAt
	if at.IsZero() {
		at = m.at
	}
	result, err := touchIdentificationMapping.Run(ctx, redis_client.Client, keys, m.at.UnixNano(), identificationCacheTTL.Milliseconds(), m.evidence, m.stream, m.stops, at.Add(-gtfsPositionWindow).UnixMilli()).StringSlice()
	if err != nil || len(result) < 2 {
		return "", "", err
	}
	if len(result) == 3 {
		m.date = result[2]
	}
	return result[0], result[1], nil
}

func identificationEvidence(u *VehicleLocationUpdate) string {
	if u.Location.Type == "Point" && len(u.Location.Coordinates) >= 2 {
		return "gps"
	}
	if len(u.StopUpdates) > 0 || u.AtStop != nil {
		return "stops"
	}
	return ""
}

func gtfsStopIDs(u *VehicleLocationUpdate) []string {
	var ids []string
	for _, stop := range u.StopUpdates {
		if stop.StopID != "" {
			ids = append(ids, stop.StopID)
		}
	}
	if len(ids) == 0 && u.AtStop != nil && u.AtStop.StopID != "" {
		return []string{u.AtStop.StopID}
	}
	return ids
}

func identifyGTFS(event *VehicleUpdateEvent, info map[string]string, m *identificationAdmission) (string, error) {
	u := event.VehicleLocationUpdate
	r := identifiers.GTFSRT{IdentifyingInformation: info, StopIDs: gtfsStopIDs(u), ObservedAt: event.RecordedAt}
	id, err := r.IdentifyJourney()
	if err == nil {
		if !r.ServiceDate.IsZero() {
			u.Timeframe = r.ServiceDate.Format(ctdf.YearMonthDayFormat)
		}
		if m != nil {
			if m.undated || !r.ServiceDate.IsZero() {
				m.date = u.Timeframe
			}
			if r.StopDependent {
				m.requiredStops = m.stops
			}
		}
	}
	return id, err
}

func (m identificationAdmission) store(ctx context.Context, journeyID string, ttl time.Duration, fixedExpiry bool, evidence string) {
	err := writeIdentificationMapping.Run(ctx, redis_client.Client, []string{identifiers.MappingKey(m.id)},
		journeyID, m.at.UnixNano(), ttl.Milliseconds(), fixedExpiry, evidence, m.stream, m.date,
	).Err()
	if err != nil {
		log.Warn().Err(err).Str("local_id", m.id).Msg("Failed to store realtime identification mapping")
	}
}
