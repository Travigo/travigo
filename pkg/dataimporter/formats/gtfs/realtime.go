package gtfs

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/MobilityData/gtfs-realtime-bindings/golang/gtfs"
	"github.com/adjust/rmq/v5"
	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"github.com/travigo/travigo/pkg/realtime/vehicledataprovider/dvlaves"
	"github.com/travigo/travigo/pkg/realtime/vehicletracker"
	"github.com/travigo/travigo/pkg/realtime/vehicletracker/identifiers"

	"google.golang.org/protobuf/proto"
)

type Realtime struct {
	reader io.Reader
	queue  rmq.Queue
}

func (r *Realtime) SetupRealtimeQueue(queue rmq.Queue) {
	r.queue = queue

}

func (r *Realtime) ParseFile(reader io.Reader) error {
	r.reader = reader

	return nil
}

func gtfsRealtimeRouteID(dataset datasets.DataSet, raw string) string {
	if mapped := dataset.GTFSRealtimeRouteAliases[raw]; mapped != "" {
		return mapped
	}
	return raw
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

	alertsOnly := dataset.CustomConfig["alertsonly"] == "true"
	matchPlatformChanges := dataset.CustomConfig["matchplatformchanges"] == "true"
	var serviceTimezone *time.Location
	if zone := dataset.CustomConfig["servicewindowtimezone"]; zone != "" {
		serviceTimezone, err = time.LoadLocation(zone)
		if err != nil {
			return datasets.DataImportReport{}, fmt.Errorf("invalid GTFS-RT service window timezone: %w", err)
		}
	}
	var registrationPositions map[realtimeRegistrationRun]*gtfs.VehicleDescriptor
	if !alertsOnly && dataset.VehicleDataProvider == dvlaves.ProviderID {
		registrationPositions = indexRegistrationPositions(feed.Entity, time.Now())
	}

	withTripID := 0
	withLocation := 0
	withTripUpdate := 0
	serviceAlertCount := 0
	submitted, unchanged, malformed, empty := 0, 0, 0, 0

	batch := gtfsBatch{queue: r.queue, cache: &recentGTFSObservations, feed: gtfsObservationFeed(dataset.Identifier)}
	lock := &gtfsPollLocks[batch.feed%256]
	lock.Lock()
	defer lock.Unlock()
	fullSnapshot := feed.Header.GetIncrementality() == gtfs.FeedHeader_FULL_DATASET
	for _, entity := range feed.Entity {
		if alertsOnly && entity.GetAlert() == nil {
			continue
		}
		var vehiclePosition *gtfs.VehiclePosition
		var tripUpdate *gtfs.TripUpdate
		if !alertsOnly {
			vehiclePosition = entity.GetVehicle()
			tripUpdate = entity.GetTripUpdate()
		}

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
				routeID := gtfsRealtimeRouteID(dataset, informedEntity.GetRouteId())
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
				payload, err := vehicletracker.EncodeRealtimeQueueEvent(&updateEvent)
				if err != nil {
					return datasets.DataImportReport{}, fmt.Errorf("encode GTFS-RT alert: %w", err)
				}
				if err := batch.flush(); err != nil {
					return datasets.DataImportReport{}, fmt.Errorf("publish GTFS-RT batch: %w", err)
				}
				if err := r.queue.PublishBytes(payload); err != nil {
					return datasets.DataImportReport{}, fmt.Errorf("publish GTFS-RT alert: %w", err)
				}
				serviceAlertCount += 1
			}
		}

		if tripID != "" {
			withTripID += 1
			tripStartTime := trip.GetStartTime()

			rawStartDate := trip.GetStartDate()
			startDate := ""
			// Undated observations use a temporary UTC partition until the
			// tracker resolves the service date from the timetable.
			timeFrameDateTime := recordedAtTime.UTC()
			if rawStartDate != "" {
				serviceDate, dateErr := identifiers.ParseGTFSServiceDate(rawStartDate)
				if dateErr != nil {
					if malformed == 0 {
						log.Warn().Err(dateErr).Str("dataset", dataset.Identifier).Str("entity", entity.GetId()).Msg("Skipping GTFS-RT trip with invalid start date")
					}
					malformed++
					continue
				}
				timeFrameDateTime = serviceDate
				startDate = serviceDate.Format("20060102")
				if serviceTimezone != nil && tripUpdate != nil && trip.GetScheduleRelationship() == gtfs.TripDescriptor_SCHEDULED &&
					!gtfsTripDateInLiveWindow(serviceDate, recordedAtTime.In(serviceTimezone)) {
					continue
				}
			}

			timeframe := timeFrameDateTime.Format("2006-01-02")

			localID := identifiers.GTFSLocalID(dataset.Identifier, dataset.LinkedDataset, timeframe, tripID)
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
						"TripStartDate": startDate,
						"TripStartTime": tripStartTime,
						"RouteID":       gtfsRealtimeRouteID(dataset, trip.GetRouteId()),
						"LinkedDataset": dataset.LinkedDataset,
					},
				},
				DataSource: datasource,
				RecordedAt: recordedAtTime,
			}

			if matchPlatformChanges {
				locationEvent.VehicleLocationUpdate.IdentifyingInformation["MatchPlatformChanges"] = "true"
			}
			if trip.DirectionId != nil {
				locationEvent.VehicleLocationUpdate.IdentifyingInformation["DirectionID"] = fmt.Sprint(trip.GetDirectionId())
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

			deduplicate := fullSnapshot && !entity.GetIsDeleted() && trip.GetScheduleRelationship() == gtfs.TripDescriptor_SCHEDULED
			if tripUpdate != nil {
				info := locationEvent.VehicleLocationUpdate.IdentifyingInformation
				relationship := trip.GetScheduleRelationship()
				if !entity.GetIsDeleted() && relationship == gtfs.TripDescriptor_CANCELED {
					info[vehicletracker.GTFSChange] = "cancelled"
				}
				if relationship == gtfs.TripDescriptor_SCHEDULED && len(tripUpdate.GetStopTimeUpdate()) == 0 {
					// Only omit a truly empty scheduled update. Zero delay is explicit,
					// and skipped stops and cancellations need no prediction to be useful.
					if fullSnapshot && !entity.GetIsDeleted() && vehiclePosition == nil && tripUpdate.Delay == nil && tripUpdate.Vehicle == nil && dataset.VehicleDataProvider == "" {
						empty++
						continue
					}
					locationEvent.VehicleLocationUpdate.TripDelaySeconds = tripUpdate.Delay
				}
				for _, stopTimeUpdate := range tripUpdate.GetStopTimeUpdate() {
					skipped := !entity.GetIsDeleted() && relationship == gtfs.TripDescriptor_SCHEDULED && stopTimeUpdate.GetScheduleRelationship() == gtfs.TripUpdate_StopTimeUpdate_SKIPPED
					if matchPlatformChanges && !skipped && (trip.GetScheduleRelationship() != gtfs.TripDescriptor_SCHEDULED ||
						stopTimeUpdate.GetScheduleRelationship() != gtfs.TripUpdate_StopTimeUpdate_SCHEDULED) {
						continue
					}
					deduplicate = deduplicate && stopTimeUpdate.GetScheduleRelationship() == gtfs.TripUpdate_StopTimeUpdate_SCHEDULED
					stopID := ""
					rawStopID := stopTimeUpdate.GetStopId()
					assigned := stopTimeUpdate.GetStopTimeProperties().GetAssignedStopId()
					if matchPlatformChanges && assigned != "" && stopTimeUpdate.StopSequence != nil &&
						(rawStopID == "" || rawStopID == assigned) {
						rawStopID = assigned
					}
					if rawStopID != "" {
						stopID = gtfsRealtimeStopRef(dataset.LinkedDataset, rawStopID)
					}
					if stopID == "" && stopTimeUpdate.StopSequence == nil {
						continue
					}
					stopUpdate := vehicletracker.VehicleLocationEventStopUpdate{
						StopID:          stopID,
						ArrivalTime:     gtfsPredictionTime(stopTimeUpdate.GetArrival().GetTime()),
						DepartureTime:   gtfsPredictionTime(stopTimeUpdate.GetDeparture().GetTime()),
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
					if skipped {
						info[vehicletracker.GTFSChange] = "skipped"
						info[vehicletracker.GTFSSkippedKey(len(locationEvent.VehicleLocationUpdate.StopUpdates))] = "true"
					}
					if !skipped && stopUpdate.ArrivalTime.IsZero() && stopUpdate.DepartureTime.IsZero() &&
						!stopUpdate.HasArrivalOffset && !stopUpdate.HasDepartureOffset && stopUpdate.Occupancy == nil && !stopUpdate.ClearOccupancy &&
						!(matchPlatformChanges && assigned != "" && rawStopID == assigned && stopTimeUpdate.StopSequence != nil) {
						continue
					}
					if locationEvent.VehicleLocationUpdate.StopUpdates == nil {
						locationEvent.VehicleLocationUpdate.StopUpdates = make([]vehicletracker.VehicleLocationEventStopUpdate, 0, min(64, len(tripUpdate.GetStopTimeUpdate())))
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
			published, err := batch.add(dataset.Identifier, &locationEvent,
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

		}
	}

	if err := batch.flush(); err != nil {
		return datasets.DataImportReport{}, fmt.Errorf("publish GTFS-RT batch: %w", err)
	}
	log.Info().
		Str("dataset", dataset.Identifier).
		Int("withtrip", withTripID).
		Int("withlocation", withLocation).
		Int("withtripupdate", withTripUpdate).
		Int("submitted", submitted).
		Int("trip_queue_writes", batch.writes).
		Int("unchanged_observations", unchanged).
		Int("malformed_observations", malformed).
		Int("empty_observations", empty).
		Int("servicealert", serviceAlertCount).
		Int("total", len(feed.Entity)).
		Msg("Submitted vehicle updates")

	return datasets.DataImportReport{}, nil
}

// A delay-only StopTimeEvent has no absolute Unix timestamp.
func gtfsPredictionTime(seconds int64) time.Time {
	if seconds == 0 {
		return time.Time{}
	}
	return time.Unix(seconds, 0)
}

func firstAlertTranslation(value *gtfs.TranslatedString) string {
	for _, translation := range value.GetTranslation() {
		if text := translation.GetText(); text != "" {
			return text
		}
	}
	return ""
}

// Keep the previous service day for GTFS times beyond 24:00. Admit the next
// service day once it starts, not the rolling full-day forecasts of some publishers.
func gtfsTripDateInLiveWindow(date, local time.Time) bool {
	today := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
	return !date.Before(today.AddDate(0, 0, -1)) && !date.After(today)
}
