package gtfs

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/MobilityData/gtfs-realtime-bindings/golang/gtfs"
	"github.com/adjust/rmq/v5"
	"github.com/eko/gocache/lib/v4/cache"
	"github.com/eko/gocache/lib/v4/store"
	redisstore "github.com/eko/gocache/store/redis/v4"
	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"github.com/travigo/travigo/pkg/dataimporter/formats/gtfs/nyct"
	"github.com/travigo/travigo/pkg/realtime/vehicledataprovider/dvlaves"
	"github.com/travigo/travigo/pkg/realtime/vehicletracker"
	"github.com/travigo/travigo/pkg/redis_client"
	"google.golang.org/protobuf/proto"
)

type Realtime struct {
	reader io.Reader
	queue  rmq.Queue

	redisCache *cache.Cache[string]
}

func (r *Realtime) SetupRealtimeQueue(queue rmq.Queue) {
	r.queue = queue

	redisStore := redisstore.NewRedis(redis_client.Client, store.WithExpiration(90*time.Minute))

	r.redisCache = cache.New[string](redisStore)
}

func (r *Realtime) ParseFile(reader io.Reader) error {
	r.reader = reader

	return nil
}

func (r *Realtime) Import(dataset datasets.DataSet, datasource *ctdf.DataSourceReference) (datasets.DataImportReport, error) {
	if !(dataset.SupportedObjects.RealtimeJourneys || dataset.SupportedObjects.ServiceAlerts) {
		return datasets.DataImportReport{}, errors.New("This format requires realtime journeys or service alerts to be enabled")
	}

	locationEventType := vehicletracker.VehicleUpdateEventTypeTrip
	if dataset.CustomConfig["locationonly"] == "true" {
		locationEventType = vehicletracker.VehicleUpdateEventTypeLocationOnly
	}

	body, err := io.ReadAll(r.reader)
	if err != nil {
		log.Error().Str("body", string(body)).Msg("Failed to read realtime feed")
		return datasets.DataImportReport{}, err
	}

	feed := gtfs.FeedMessage{}
	err = proto.Unmarshal(body, &feed)
	if err != nil {
		log.Error().Str("body", string(body)).Msg("Failed to unmarshal realtime feed")
		return datasets.DataImportReport{}, err
	}

	var registrationPositions map[realtimeRegistrationRun]*gtfs.VehicleDescriptor
	if dataset.VehicleDataProvider == dvlaves.ProviderID {
		registrationPositions = indexRegistrationPositions(feed.Entity, time.Now())
	}

	withTripID := 0
	withLocation := 0
	withTripUpdate := 0
	serviceAlertCount := 0
	submitted, unchanged, malformed := 0, 0, 0

	for _, entity := range feed.Entity {
		vehiclePosition := entity.GetVehicle()
		tripUpdate := entity.GetTripUpdate()

		trip := vehiclePosition.GetTrip()
		var recordedAtTime time.Time

		hasObservationTime := false
		if tripUpdate != nil && tripUpdate.Timestamp != nil {
			recordedAtTime = time.Unix(int64(*tripUpdate.Timestamp), 0)
			hasObservationTime = true
		} else if vehiclePosition != nil && vehiclePosition.Timestamp != nil {
			recordedAtTime = time.Unix(int64(*vehiclePosition.Timestamp), 0)
			hasObservationTime = true
		}
		if hasObservationTime {

			recordedAtDifference := time.Now().UTC().Sub(recordedAtTime)

			// Skip any records that haven't been updated in over 20 minutes
			if recordedAtDifference.Minutes() > 20 {
				continue
			}

		} else {
			// Preserve the existing timestamp for submissions with no vehicle timestamp.
			// Compare their content across polls independently of this synthetic time.
			recordedAtTime = time.Now()
		}
		if tripUpdate != nil {
			trip = tripUpdate.GetTrip()
		}

		tripID := trip.GetTripId()

		if entity.Alert != nil {
			var alertType ctdf.ServiceAlertType

			switch entity.Alert.GetEffect() {
			case gtfs.Alert_NO_SERVICE:
				alertType = ctdf.ServiceAlertTypeServiceSuspended
			case gtfs.Alert_REDUCED_SERVICE:
				alertType = ctdf.ServiceAlertTypeServicePartSuspended
			case gtfs.Alert_SIGNIFICANT_DELAYS:
				alertType = ctdf.ServiceAlertTypeSevereDelays
			case gtfs.Alert_DETOUR:
				alertType = ctdf.ServiceAlertTypeWarning // TODO new type?
			case gtfs.Alert_ADDITIONAL_SERVICE:
				alertType = ctdf.ServiceAlertTypeInformation
			case gtfs.Alert_MODIFIED_SERVICE:
				alertType = ctdf.ServiceAlertTypeWarning
			case gtfs.Alert_OTHER_EFFECT:
				alertType = ctdf.ServiceAlertTypeInformation
			case gtfs.Alert_UNKNOWN_EFFECT:
				alertType = ctdf.ServiceAlertTypeInformation
			case gtfs.Alert_STOP_MOVED:
				alertType = ctdf.ServiceAlertTypeWarning
			case gtfs.Alert_NO_EFFECT:
				alertType = ctdf.ServiceAlertTypeInformation
			case gtfs.Alert_ACCESSIBILITY_ISSUE:
				alertType = ctdf.ServiceAlertTypeAccessibilityIssue
			default:
				alertType = ctdf.ServiceAlertTypeInformation
			}

			// Create one per active period & informed entity
			var identifyingInformation []map[string]string

			for _, informedEntity := range entity.Alert.InformedEntity {
				trip := informedEntity.GetTrip()
				tripID := trip.GetTripId()
				routeID := informedEntity.GetRouteId()
				stopID := informedEntity.GetStopId()
				agencyID := informedEntity.GetAgencyId()

				identifyingInformation = append(identifyingInformation, map[string]string{
					"TripID":        tripID,
					"TripStartDate": trip.GetStartDate(),
					"TripStartTime": trip.GetStartTime(),
					"RouteID":       routeID,
					"StopID":        stopID,
					"AgencyID":      agencyID,
					"LinkedDataset": dataset.LinkedDataset,
				})
			}

			for _, activePeriod := range entity.Alert.ActivePeriod {
				validFromTimestamp := activePeriod.GetStart()
				validToTimestamp := activePeriod.GetEnd()

				validFrom := time.Unix(int64(validFromTimestamp), 0)
				validTo := time.Unix(int64(validToTimestamp), 0)

				title := firstAlertTranslation(entity.Alert.HeaderText)
				description := firstAlertTranslation(entity.Alert.DescriptionText)

				hash := sha256.New()
				// The previous enum-pointer switch sent every effect through the
				// Information case. Keep that historical identity component so fixing
				// alert types updates existing records instead of duplicating them.
				hash.Write([]byte(ctdf.ServiceAlertTypeInformation))
				hash.Write([]byte(title))
				hash.Write([]byte(description))
				localIDhash := fmt.Sprintf("%x", hash.Sum(nil))

				updateEvent := vehicletracker.VehicleUpdateEvent{
					MessageType: vehicletracker.VehicleUpdateEventTypeServiceAlert,
					LocalID:     fmt.Sprintf("%s-servicealert-%d-%d-%s", dataset.Identifier, validFromTimestamp, validToTimestamp, localIDhash),

					ServiceAlertUpdate: &vehicletracker.ServiceAlertUpdate{
						Type:        alertType,
						Title:       title,
						Description: description,
						ValidFrom:   validFrom,
						ValidUntil:  validTo,

						IdentifyingInformation: identifyingInformation,
					},

					SourceType: "GTFS-RT",
					DataSource: datasource,
					RecordedAt: recordedAtTime,
				}

				updateEvent.SubmittedAt = time.Now()
				updateEventJSON, err := json.Marshal(updateEvent)
				if err != nil {
					return datasets.DataImportReport{}, fmt.Errorf("encode GTFS-RT alert: %w", err)
				}
				if err := r.queue.PublishBytes(updateEventJSON); err != nil {
					return datasets.DataImportReport{}, fmt.Errorf("publish GTFS-RT alert: %w", err)
				}
				serviceAlertCount += 1
			}
		}

		if tripID != "" {
			withTripID += 1
			tripStartTime := trip.GetStartTime()

			var timeFrameDateTime time.Time

			if trip.StartDate == nil {
				timeFrameDateTime = time.Now()
			} else {
				timeFrameDateTime, err = time.Parse("20060102", *trip.StartDate)
				if err != nil {
					log.Error().Err(err).Msg("Failed to parse start date")
				}
			}

			timeframe := timeFrameDateTime.Format("2006-01-02")

			localID := realtimeTripLocalID(dataset.Identifier, dataset.LinkedDataset, timeframe, tripID)
			if tripStartTime != "" {
				localID += "-" + tripStartTime
			}

			locationEvent := vehicletracker.VehicleUpdateEvent{
				MessageType: locationEventType,
				LocalID:     localID,
				SourceType:  "GTFS-RT",
				VehicleLocationUpdate: &vehicletracker.VehicleLocationUpdate{
					Timeframe: timeframe,

					IdentifyingInformation: map[string]string{
						"TripID":        tripID,
						"TripStartDate": trip.GetStartDate(),
						"TripStartTime": tripStartTime,
						"RouteID":       trip.GetRouteId(),
						"LinkedDataset": dataset.LinkedDataset,
					},
				},
				DataSource: datasource,
				RecordedAt: recordedAtTime,
			}

			if vehiclePosition != nil {
				if vehiclePosition.OccupancyPercentage == nil && vehiclePosition.OccupancyStatus != nil &&
					vehiclePosition.GetOccupancyStatus() == gtfs.VehiclePosition_NO_DATA_AVAILABLE {
					locationEvent.VehicleLocationUpdate.ClearVehicleOccupancy = true
				}
				if vehiclePosition.OccupancyPercentage != nil {
					locationEvent.VehicleLocationUpdate.Occupancy.OccupancyAvailable = true
					locationEvent.VehicleLocationUpdate.Occupancy.ActualValues = true

					locationEvent.VehicleLocationUpdate.Occupancy.TotalPercentageOccupancy = int(vehiclePosition.GetOccupancyPercentage())
				}

				if vehiclePosition.OccupancyStatus != nil && vehiclePosition.GetOccupancyStatus() != gtfs.VehiclePosition_NO_DATA_AVAILABLE {
					if percentage, available := vehiclePositionOccupancyPercentage(vehiclePosition.GetOccupancyStatus()); available {
						if vehiclePosition.OccupancyPercentage == nil {
							locationEvent.VehicleLocationUpdate.Occupancy.TotalPercentageOccupancy = percentage
							locationEvent.VehicleLocationUpdate.Occupancy.ActualValues = false
						}
						locationEvent.VehicleLocationUpdate.Occupancy.OccupancyAvailable = true
					}
				}

				locationEvent.VehicleLocationUpdate.DetailedRailInformation = vehiclePositionDetailedRailInformation(vehiclePosition)
				if len(vehiclePosition.GetMultiCarriageDetails()) > 0 && locationEvent.VehicleLocationUpdate.DetailedRailInformation == nil {
					locationEvent.VehicleLocationUpdate.ClearRailCarriageOccupancy = true
				}
				if stopOccupancy, available := vehiclePositionStopOccupancy(vehiclePosition); available &&
					(vehiclePosition.GetStopId() != "" || vehiclePosition.CurrentStopSequence != nil) {
					stopID := ""
					if vehiclePosition.GetStopId() != "" {
						stopID = gtfsRealtimeStopRef(dataset.LinkedDataset, vehiclePosition.GetStopId())
					}
					stopUpdate := vehicletracker.VehicleLocationEventStopUpdate{
						StopID:    stopID,
						Occupancy: stopOccupancy,
					}
					if vehiclePosition.CurrentStopSequence != nil {
						stopUpdate.StopSequence = vehiclePosition.GetCurrentStopSequence()
						stopUpdate.HasStopSequence = true
					}
					locationEvent.VehicleLocationUpdate.StopUpdates = append(locationEvent.VehicleLocationUpdate.StopUpdates, stopUpdate)
				} else if vehiclePosition.OccupancyPercentage == nil && vehiclePosition.OccupancyStatus != nil &&
					vehiclePosition.GetOccupancyStatus() == gtfs.VehiclePosition_NO_DATA_AVAILABLE &&
					(vehiclePosition.GetStopId() != "" || vehiclePosition.CurrentStopSequence != nil) {
					clearTiming := "Arrival"
					if vehiclePosition.GetCurrentStatus() == gtfs.VehiclePosition_STOPPED_AT {
						clearTiming = "AtStop"
					}
					stopUpdate := vehicletracker.VehicleLocationEventStopUpdate{
						ClearOccupancy:       true,
						ClearOccupancyTiming: clearTiming,
					}
					if vehiclePosition.GetStopId() != "" {
						stopUpdate.StopID = gtfsRealtimeStopRef(dataset.LinkedDataset, vehiclePosition.GetStopId())
					}
					if vehiclePosition.CurrentStopSequence != nil {
						stopUpdate.StopSequence = vehiclePosition.GetCurrentStopSequence()
						stopUpdate.HasStopSequence = true
					}
					locationEvent.VehicleLocationUpdate.StopUpdates = append(locationEvent.VehicleLocationUpdate.StopUpdates, stopUpdate)
				}

				// Diagnostic dumps disabled; restore only with bounded recording (PR033).
				// if vehiclePosition.CongestionLevel != nil {
				// Performance Review [Set B] [PR033] [P2] (realtime): These two diagnostic branches
				// synchronously insert the entire vehicle record on every poll, twice
				// when both fields exist, even if unchanged. Sample or deduplicate
				// diagnostics by source version, combine payloads, batch writes with
				// bounded buffering, and set explicit retention for datadump.
				// pretty.Println(vehiclePosition.CongestionLevel)
				// 	collection := database.GetCollection("datadump")
				// 	collection.InsertOne(context.Background(), bson.M{
				// 		"type":             "gtfsrt-congestionlevel",
				// 		"creationdatetime": time.Now(),
				// 		"document":         vehiclePosition,
				// 	})
				// }

				// if len(vehiclePosition.MultiCarriageDetails) > 0 {
				// pretty.Println(vehiclePosition.MultiCarriageDetails)
				// 	collection := database.GetCollection("datadump")
				// 	collection.InsertOne(context.Background(), bson.M{
				// 		"type":             "gtfsrt-multicarriagedetails",
				// 		"creationdatetime": time.Now(),
				// 		"document":         vehiclePosition,
				// 	})
				// }

				if vehiclePosition.GetTimestamp() > 0 && trip.GetScheduleRelationship() == gtfs.TripDescriptor_SCHEDULED && (vehiclePosition.GetTrip().GetTripId() == "" || vehiclePosition.GetTrip().GetTripId() == trip.GetTripId()) {
					at := time.Unix(int64(vehiclePosition.GetTimestamp()), 0).UTC()
					update := locationEvent.VehicleLocationUpdate
					update.PositionRecordedAt = &at
					if vehiclePosition.GetCurrentStatus() == gtfs.VehiclePosition_STOPPED_AT {
						stop := &vehicletracker.VehicleLocationEventStopUpdate{}
						if id := vehiclePosition.GetStopId(); id != "" {
							stop.StopID = gtfsRealtimeStopRef(dataset.LinkedDataset, id)
						}
						if vehiclePosition.CurrentStopSequence != nil {
							stop.StopSequence = vehiclePosition.GetCurrentStopSequence()
							stop.HasStopSequence = true
						}
						update.AtStop = stop
					}
				}
				if vehiclePosition.Position != nil && vehiclePosition.Position.Longitude != nil && vehiclePosition.Position.Latitude != nil {
					locationEvent.VehicleLocationUpdate.Location = ctdf.Location{
						Type: "Point",
						Coordinates: []float64{
							float64(vehiclePosition.Position.GetLongitude()),
							float64(vehiclePosition.Position.GetLatitude()),
						},
					}
					locationEvent.VehicleLocationUpdate.Bearing = float64(vehiclePosition.Position.GetBearing())
					withLocation += 1
				}
				locationEvent.VehicleLocationUpdate.VehicleIdentifier = vehiclePosition.Vehicle.GetId()
			}

			deduplicate := trip.GetScheduleRelationship() == gtfs.TripDescriptor_SCHEDULED
			if tripUpdate != nil {
				if trip.GetScheduleRelationship() == gtfs.TripDescriptor_SCHEDULED && len(tripUpdate.GetStopTimeUpdate()) == 0 {
					locationEvent.VehicleLocationUpdate.TripDelaySeconds = tripUpdate.Delay
				}
				for _, stopTimeUpdate := range tripUpdate.GetStopTimeUpdate() {
					deduplicate = deduplicate && stopTimeUpdate.GetScheduleRelationship() == gtfs.TripUpdate_StopTimeUpdate_SCHEDULED
					stopID := ""
					if stopTimeUpdate.GetStopId() != "" {
						stopID = gtfsRealtimeStopRef(dataset.LinkedDataset, stopTimeUpdate.GetStopId())
					}
					if stopID == "" && stopTimeUpdate.StopSequence == nil {
						continue
					}
					stopUpdate := vehicletracker.VehicleLocationEventStopUpdate{
						StopID:          stopID,
						ArrivalTime:     time.Unix(stopTimeUpdate.GetArrival().GetTime(), 0),
						DepartureTime:   time.Unix(stopTimeUpdate.GetDeparture().GetTime(), 0),
						ExcludeForecast: trip.GetScheduleRelationship() != gtfs.TripDescriptor_SCHEDULED || stopTimeUpdate.GetScheduleRelationship() != gtfs.TripUpdate_StopTimeUpdate_SCHEDULED,
						ArrivalOffset:   int(stopTimeUpdate.GetArrival().GetDelay()),
						DepartureOffset: int(stopTimeUpdate.GetDeparture().GetDelay()),
					}
					if stopTimeUpdate.Arrival != nil && stopTimeUpdate.Arrival.Delay != nil {
						stopUpdate.HasArrivalOffset = true
					}
					if stopTimeUpdate.Departure != nil && stopTimeUpdate.Departure.Delay != nil {
						stopUpdate.HasDepartureOffset = true
					}
					if stopTimeUpdate.StopSequence != nil {
						stopUpdate.StopSequence = stopTimeUpdate.GetStopSequence()
						stopUpdate.HasStopSequence = true
					}
					if status, available := departureOccupancyStatus(stopTimeUpdate); available {
						if status == gtfs.VehiclePosition_NO_DATA_AVAILABLE.String() {
							stopUpdate.ClearOccupancy = true
							stopUpdate.ClearOccupancyTiming = "AfterDeparture"
						} else {
							stopUpdate.Occupancy = &ctdf.RealtimeJourneyStopOccupancy{
								Status:         status,
								PercentageType: "Estimated",
								Timing:         "AfterDeparture",
							}
						}
					}
					if !isGTFSRealtimePredictionTime(stopUpdate.ArrivalTime) && !isGTFSRealtimePredictionTime(stopUpdate.DepartureTime) &&
						!stopUpdate.HasArrivalOffset && !stopUpdate.HasDepartureOffset && stopUpdate.Occupancy == nil && !stopUpdate.ClearOccupancy {
						continue
					}
					locationEvent.VehicleLocationUpdate.StopUpdates = append(locationEvent.VehicleLocationUpdate.StopUpdates, stopUpdate)
				}

				if vehicleID := tripUpdate.Vehicle.GetId(); vehicleID != "" {
					locationEvent.VehicleLocationUpdate.VehicleIdentifier = vehicleID
				}

				withTripUpdate += 1
			}

			if dataset.VehicleDataProvider == dvlaves.ProviderID {
				update := locationEvent.VehicleLocationUpdate
				update.VehicleDataProvider = dataset.VehicleDataProvider
				positionVehicle := vehiclePosition.GetVehicle()
				if vehiclePosition == nil {
					positionVehicle = registrationPositions[registrationRun(trip)]
				} else if positionTrip := vehiclePosition.GetTrip(); positionTrip.GetTripId() != "" &&
					registrationRun(positionTrip) != registrationRun(trip) {
					positionVehicle = nil
				}
				update.VehicleRegistration = bodsVehicleRegistration(tripUpdate.GetVehicle(), positionVehicle)
			}
			// Keep trip lifecycle messages on the normal publish path.
			published, err := recentGTFSObservations.publish(r.queue, dataset.Identifier, &locationEvent,
				hasObservationTime, deduplicate, time.Now())
			if errors.Is(err, errGTFSObservationEncoding) {
				if malformed == 0 {
					log.Warn().Err(err).Str("dataset", dataset.Identifier).Str("entity", entity.GetId()).Msg("Skipping malformed GTFS-RT observation")
				}
				malformed++
				continue
			}
			if err != nil {
				return datasets.DataImportReport{}, fmt.Errorf("publish GTFS-RT observation: %w", err)
			}
			if published {
				submitted++
			} else {
				unchanged++
			}

		} else {
			if entity.Vehicle != nil && entity.Vehicle.Vehicle != nil && entity.Vehicle.Vehicle.GetId() != "" {
				vehicleID := entity.Vehicle.Vehicle.GetId()

				// Set cross dataset ID
				if vehicleID != "" {
					r.redisCache.Set(context.Background(), fmt.Sprintf("failedvehicleid/%s/%s", dataset.LinkedDataset, vehicleID), "GTFS-RT")
				}
			}
		}
	}

	log.Info().
		Str("dataset", dataset.Identifier).
		Int("withtrip", withTripID).
		Int("withlocation", withLocation).
		Int("withtripupdate", withTripUpdate).
		Int("submitted", submitted).
		Int("unchanged_observations", unchanged).
		Int("malformed_observations", malformed).
		Int("servicealert", serviceAlertCount).
		Int("total", len(feed.Entity)).
		Msg("Submitted vehicle updates")

	return datasets.DataImportReport{}, nil
}

func isGTFSRealtimePredictionTime(value time.Time) bool {
	return !value.IsZero() && value.Year() != 1970
}

func firstAlertTranslation(value *gtfs.TranslatedString) string {
	for _, translation := range value.GetTranslation() {
		if text := translation.GetText(); text != "" {
			return text
		}
	}
	return ""
}

func realtimeTripLocalID(dataset, linkedDataset, timeframe, tripID string) string {
	if linkedDataset == nyct.SubwayDataset {
		if key := nyct.TripID(tripID); key != "" {
			// Keep paths distinct in the identification cache. Pathless updates
			// resolve separately and are accepted only when unambiguous.
			return fmt.Sprintf("%s-realtime-%s-%s", linkedDataset, timeframe, key)
		}
	}
	return fmt.Sprintf("%s-realtime-%s-%s", dataset, timeframe, tripID)
}
