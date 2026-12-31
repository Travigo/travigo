package siri_vm

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/adjust/rmq/v5"
	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"github.com/travigo/travigo/pkg/realtime/vehicledataprovider/dvlaves"
	"github.com/travigo/travigo/pkg/realtime/vehicletracker"
	"github.com/travigo/travigo/pkg/realtime/vehicletracker/identifiers"
	"github.com/travigo/travigo/pkg/redis_client"
	"golang.org/x/net/html/charset"
)

type SiriVM struct {
	reader io.Reader
	queue  rmq.Queue
}

type SiriVMVehicleIdentificationEvent struct {
	VehicleActivity *VehicleActivity
	DataSource      *ctdf.DataSourceReference
	ResponseTime    time.Time
}

func vehicleUpdate(vehicle *VehicleActivity, dataset datasets.DataSet, datasource *ctdf.DataSourceReference) *vehicletracker.VehicleUpdateEvent {
	datasource.OriginalFormat = "siri-vm"

	currentTime := time.Now()

	recordedAtTime, err := parseSiriDateTime(vehicle.RecordedAtTime)

	if err == nil {
		recordedAtDifference := currentTime.Sub(recordedAtTime)

		// Skip any records that haven't been updated in over 20 minutes
		if recordedAtDifference.Minutes() > 20 {
			return nil
		}
	}

	operatorRef := vehicle.MonitoredVehicleJourney.OperatorRef
	vehicleRef := ""
	if vehicle.MonitoredVehicleJourney.VehicleRef != "" {
		vehicleRef = vehicle.MonitoredVehicleJourney.VehicleRef //fmt.Sprintf("GB:VEHICLE:%s:%s", operatorRef, vehicle.MonitoredVehicleJourney.VehicleRef)
	}

	vehicleJourneyRef := strings.TrimSpace(vehicle.MonitoredVehicleJourney.VehicleJourneyRef)
	datedVehicleJourneyRef := strings.TrimSpace(vehicle.MonitoredVehicleJourney.FramedVehicleJourneyRef.DatedVehicleJourneyRef)
	ticketMachineJourneyCode := strings.TrimSpace(vehicle.Extensions.VehicleJourney.Operational.TicketMachine.JourneyCode)

	timeframe := vehicle.MonitoredVehicleJourney.FramedVehicleJourneyRef.DataFrameRef
	if timeframe == "" {
		timeframe = currentTime.Format("2006-01-02")
	}

	originRef := formatGBStopRef(vehicle.MonitoredVehicleJourney.OriginRef)
	localJourneyID := fmt.Sprintf(
		"SIRI-VM:LOCALJOURNEYID:%s:%s:%s:%s:%s:%s:%s",
		fmt.Sprintf(ctdf.OperatorNOCFormat, operatorRef),
		vehicle.MonitoredVehicleJourney.LineRef,
		originRef,
		timeframe,
		vehicleRef,
		vehicleJourneyRef,
		vehicle.MonitoredVehicleJourney.OriginAimedDepartureTime,
	)
	if datedVehicleJourneyRef != "" || ticketMachineJourneyCode != "" {
		localJourneyID = fmt.Sprintf(
			"SIRI-VM:LOCALJOURNEYID:%s:%s:%s:%s:%s:%s:%s:%s:%s",
			fmt.Sprintf(ctdf.OperatorNOCFormat, operatorRef),
			vehicle.MonitoredVehicleJourney.LineRef,
			originRef,
			timeframe,
			vehicleRef,
			vehicleJourneyRef,
			datedVehicleJourneyRef,
			ticketMachineJourneyCode,
			vehicle.MonitoredVehicleJourney.OriginAimedDepartureTime,
		)
	}

	aimedArrival := strings.TrimSpace(vehicle.MonitoredVehicleJourney.DestinationAimedArrivalTime)
	if aimedArrival != "" {
		localJourneyID += ":" + aimedArrival
	}

	locationEvent := vehicletracker.VehicleUpdateEvent{
		MessageType: vehicletracker.VehicleUpdateEventTypeTrip,
		LocalID:     localJourneyID,
		SourceType:  "siri-vm",
		VehicleLocationUpdate: &vehicletracker.VehicleLocationUpdate{
			Location: ctdf.Location{
				Type: "Point",
				Coordinates: []float64{
					vehicle.MonitoredVehicleJourney.VehicleLocation.Longitude,
					vehicle.MonitoredVehicleJourney.VehicleLocation.Latitude,
				},
			},
			Bearing:           vehicle.MonitoredVehicleJourney.Bearing,
			VehicleIdentifier: vehicleRef,
			Timeframe:         timeframe,

			IdentifyingInformation: map[string]string{
				"ServiceNameRef":              vehicle.MonitoredVehicleJourney.LineRef,
				"DirectionRef":                vehicle.MonitoredVehicleJourney.DirectionRef,
				"PublishedLineName":           vehicle.MonitoredVehicleJourney.PublishedLineName,
				"OperatorRef":                 fmt.Sprintf(ctdf.OperatorNOCFormat, operatorRef),
				"VehicleJourneyRef":           vehicleJourneyRef,
				"DatedVehicleJourneyRef":      datedVehicleJourneyRef,
				"TicketMachineJourneyCode":    ticketMachineJourneyCode,
				"BlockRef":                    vehicle.MonitoredVehicleJourney.BlockRef,
				"OriginRef":                   originRef,
				"DestinationRef":              formatGBStopRef(vehicle.MonitoredVehicleJourney.DestinationRef),
				"OriginAimedDepartureTime":    vehicle.MonitoredVehicleJourney.OriginAimedDepartureTime,
				"DestinationAimedArrivalTime": aimedArrival,
				"FramedVehicleJourneyDate":    vehicle.MonitoredVehicleJourney.FramedVehicleJourneyRef.DataFrameRef,
				"LinkedDataset":               dataset.LinkedDataset,
			},
		},
		DataSource: datasource,
		RecordedAt: recordedAtTime,
	}

	if dataset.VehicleDataProvider == dvlaves.ProviderID {
		locationEvent.VehicleLocationUpdate.VehicleDataProvider = dataset.VehicleDataProvider
		locationEvent.VehicleLocationUpdate.VehicleRegistration = dvlaves.RegistrationFromVehicleRef(vehicleRef)
	}

	var nextStopOccupancy *ctdf.RealtimeJourneyStopOccupancy
	if !recordedAtTime.IsZero() {
		locationEvent.VehicleLocationUpdate.PositionRecordedAt = &recordedAtTime
	}
	// Calculate occupancy
	vehicleJourney := vehicle.Extensions.VehicleJourney
	hasSeatedOccupancy := vehicleJourney.SeatedOccupancy != nil && vehicleJourney.SeatedCapacity != nil && *vehicleJourney.SeatedCapacity > 0 && *vehicleJourney.SeatedOccupancy >= 0
	hasWheelchairOccupancy := vehicleJourney.WheelchairOccupancy != nil && vehicleJourney.WheelchairCapacity != nil && *vehicleJourney.WheelchairCapacity > 0 && *vehicleJourney.WheelchairOccupancy >= 0
	wheelchairOccupancy, wheelchairCapacity := 0, 0
	if hasWheelchairOccupancy {
		wheelchairOccupancy, wheelchairCapacity = *vehicleJourney.WheelchairOccupancy, *vehicleJourney.WheelchairCapacity
	}
	vehicleStatus, vehicleStatusPercentage, vehicleStatusAvailable := siriVMOccupancy(vehicle.MonitoredVehicleJourney.Occupancy)
	explicitlyUnknownOccupancy := siriVMExplicitUnknown(vehicle.MonitoredVehicleJourney.Occupancy)
	locationEvent.VehicleLocationUpdate.ClearVehicleOccupancy = explicitlyUnknownOccupancy && !hasSeatedOccupancy
	if hasSeatedOccupancy {
		seatedOccupancy, seatedCapacity := *vehicleJourney.SeatedOccupancy, *vehicleJourney.SeatedCapacity
		totalCapacity := seatedCapacity + wheelchairCapacity
		totalOccupancy := seatedOccupancy + wheelchairOccupancy

		locationEvent.VehicleLocationUpdate.Occupancy = ctdf.RealtimeJourneyOccupancy{
			OccupancyAvailable: true,
			ActualValues:       true,

			Capacity:  totalCapacity,
			Occupancy: totalOccupancy,

			SeatedInformation: true,
			SeatedCapacity:    seatedCapacity,
			SeatedOccupancy:   seatedOccupancy,

			WheelchairInformation: hasWheelchairOccupancy,
			WheelchairCapacity:    wheelchairCapacity,
			WheelchairOccupancy:   wheelchairOccupancy,
		}

		if totalCapacity > 0 {
			locationEvent.VehicleLocationUpdate.Occupancy.TotalPercentageOccupancy = int((float64(totalOccupancy) / float64(totalCapacity)) * 100)
			percentage := locationEvent.VehicleLocationUpdate.Occupancy.TotalPercentageOccupancy
			nextStopOccupancy = &ctdf.RealtimeJourneyStopOccupancy{
				Percentage:     &percentage,
				PercentageType: "Estimated",
				Timing:         "AfterDeparture",
			}
		}
		if vehicleStatusAvailable {
			if nextStopOccupancy == nil {
				nextStopOccupancy = &ctdf.RealtimeJourneyStopOccupancy{PercentageType: "Estimated", Timing: "AfterDeparture"}
			}
			nextStopOccupancy.Status = vehicleStatus
		}
	} else {
		if vehicleStatusAvailable {
			locationEvent.VehicleLocationUpdate.Occupancy = ctdf.RealtimeJourneyOccupancy{
				OccupancyAvailable:       true,
				ActualValues:             false,
				TotalPercentageOccupancy: vehicleStatusPercentage,
				WheelchairInformation:    hasWheelchairOccupancy,
				WheelchairCapacity:       wheelchairCapacity,
				WheelchairOccupancy:      wheelchairOccupancy,
			}
			nextStopOccupancy = &ctdf.RealtimeJourneyStopOccupancy{
				Status:         vehicleStatus,
				PercentageType: "Estimated",
				Timing:         "AfterDeparture",
			}
		}
		if hasWheelchairOccupancy && !locationEvent.VehicleLocationUpdate.Occupancy.OccupancyAvailable {
			locationEvent.VehicleLocationUpdate.Occupancy.WheelchairInformation = true
			locationEvent.VehicleLocationUpdate.Occupancy.WheelchairCapacity = wheelchairCapacity
			locationEvent.VehicleLocationUpdate.Occupancy.WheelchairOccupancy = wheelchairOccupancy
		}
	}

	if monitoredCall := vehicle.MonitoredVehicleJourney.MonitoredCall; monitoredCall != nil {
		stopID := formatGBStopRef(monitoredCall.StopPointRef)
		vehicleAtStop := strings.EqualFold(strings.TrimSpace(monitoredCall.VehicleAtStop), "true") || strings.TrimSpace(monitoredCall.VehicleAtStop) == "1"
		if vehicleAtStop && stopID != "" {
			locationEvent.VehicleLocationUpdate.AtStop = &vehicletracker.VehicleLocationEventStopUpdate{StopID: stopID, JourneyStopIndex: monitoredCall.Order - 1, HasJourneyStopIndex: monitoredCall.Order > 0}
		}
		boardingActivity := firstNonEmpty(monitoredCall.DepartureBoardingActivity, monitoredCall.NestedDepartureBoardingActivity)
		boardingStatus := siriVMBoardingStatus(boardingActivity)
		clearBoardingRestriction := strings.EqualFold(strings.TrimSpace(boardingActivity), "boarding")
		clearStopOccupancy := explicitlyUnknownOccupancy && !hasSeatedOccupancy
		if stopID != "" && (monitoredCall.ExpectedArrivalTime != "" || nextStopOccupancy != nil || clearStopOccupancy || boardingStatus != "" || clearBoardingRestriction) {
			var occupancy ctdf.RealtimeJourneyStopOccupancy
			if nextStopOccupancy != nil {
				occupancy = *nextStopOccupancy
			}
			arrivalTime, _ := parseSiriDateTime(monitoredCall.ExpectedArrivalTime)
			departureTime, _ := parseSiriDateTime(monitoredCall.ExpectedDepartureTime)
			if vehicleAtStop {
				occupancy.Timing = "AtStop"
				occupancy.PercentageType = "Measured"
			} else {
				occupancy.Timing = "AfterDeparture"
				occupancy.PercentageType = "Estimated"
			}
			if boardingStatus != "" {
				occupancy.Status = boardingStatus
			}
			var occupancyValue *ctdf.RealtimeJourneyStopOccupancy
			if nextStopOccupancy != nil || boardingStatus != "" {
				occupancyValue = &occupancy
			}
			clearTiming := ""
			if clearStopOccupancy {
				clearTiming = occupancy.Timing
			}
			locationEvent.VehicleLocationUpdate.StopUpdates = append(locationEvent.VehicleLocationUpdate.StopUpdates,
				vehicletracker.VehicleLocationEventStopUpdate{
					StopID:                   stopID,
					JourneyStopIndex:         monitoredCall.Order - 1,
					HasJourneyStopIndex:      monitoredCall.Order > 0,
					Occupancy:                occupancyValue,
					ClearOccupancy:           clearStopOccupancy,
					ClearOccupancyTiming:     clearTiming,
					ClearBoardingRestriction: clearBoardingRestriction,
					ArrivalTime:              arrivalTime,
					DepartureTime:            departureTime,
				})
		}
	}

	return &locationEvent
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func siriVMOccupancy(value string) (string, int, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "empty":
		return "EMPTY", 0, true
	case "manyseatsavailable":
		return "MANY_SEATS_AVAILABLE", 20, true
	case "fewseatsavailable":
		return "FEW_SEATS_AVAILABLE", 40, true
	case "seatsavailable":
		return "SEATS_AVAILABLE", 40, true
	case "standingavailable":
		return "STANDING_AVAILABLE", 70, true
	case "standingroomonly":
		return "STANDING_ROOM_ONLY", 70, true
	case "full":
		return "FULL", 100, true
	case "notacceptingpassengers":
		return "NOT_ACCEPTING_PASSENGERS", 100, true
	case "notboardable":
		return "NOT_BOARDABLE", 100, true
	default:
		return "", 0, false
	}
}

func siriVMExplicitUnknown(value string) bool {
	return strings.EqualFold(strings.TrimSpace(value), "unknown")
}

func siriVMBoardingStatus(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "noboarding", "passthru":
		return "NOT_BOARDABLE"
	default:
		return ""
	}
}

func parseSiriDateTime(value string) (time.Time, error) {
	if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return parsed, nil
	}
	return time.Parse(ctdf.XSDDateTimeFormat, value)
}

func formatGBStopRef(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	prefix := strings.TrimSuffix(ctdf.GBStopIDFormat, "%s")
	if value == prefix {
		return ""
	}
	if strings.HasPrefix(value, prefix) {
		return value
	}
	return fmt.Sprintf(ctdf.GBStopIDFormat, value)
}

func (s *SiriVM) SetupRealtimeQueue(queue rmq.Queue) {
	s.queue = queue
}

func (s *SiriVM) ParseFile(reader io.Reader) error {
	s.reader = reader

	return nil
}

// RecordedAtTime normally precedes the journey. Consume the rest of stale
// activities without reflecting over journey fields. Unordered and undated
// activities still go through the ordinary vehicleUpdate checks.
func readActivity(d *xml.Decoder, now time.Time) (*VehicleActivity, error) {
	var a VehicleActivity
	for {
		token, err := d.Token()
		if err != nil {
			return nil, err
		}
		switch t := token.(type) {
		case xml.EndElement:
			if a.MonitoredVehicleJourney == nil {
				return nil, nil
			}
			return &a, nil
		case xml.StartElement:
			switch t.Name.Local {
			case "RecordedAtTime":
				if err = d.DecodeElement(&a.RecordedAtTime, &t); err == nil {
					if at, e := parseSiriDateTime(a.RecordedAtTime); e == nil && now.Sub(at) > 20*time.Minute {
						return nil, d.Skip()
					}
				}
			case "MonitoredVehicleJourney":
				err = d.DecodeElement(&a.MonitoredVehicleJourney, &t)
			case "Extensions":
				err = d.DecodeElement(&a.Extensions, &t)
			default:
				err = d.Skip()
			}
			if err != nil {
				return nil, err
			}
		}
	}
}

func (s *SiriVM) Import(dataset datasets.DataSet, datasource *ctdf.DataSourceReference) (datasets.DataImportReport, error) {
	if !dataset.SupportedObjects.RealtimeJourneys {
		return datasets.DataImportReport{}, errors.New("This format requires realtimejourneys to be enabled")
	}

	var retrievedRecords int64
	observations := observationBatch{latest: make(map[observationRun]int)}

	// Use the same publication namespace as the tracker. A missing or failed
	// lookup disables early filtering for this poll.
	if redis_client.Client != nil && database.Instance != nil && database.Instance.Database != nil && dataset.LinkedDataset != "" {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		versions, err := identifiers.PublishedVersions(ctx)
		cancel()
		if err == nil {
			observations.publication = versions[dataset.LinkedDataset]
		}
	}
	d := xml.NewDecoder(s.reader)
	d.CharsetReader = charset.NewReaderLabel
	for {
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return datasets.DataImportReport{}, fmt.Errorf("decode SIRI-VM: %w", err)
		}
		element, ok := tok.(xml.StartElement)
		if !ok || element.Name.Local != "VehicleActivity" {
			continue
		}
		activity, err := readActivity(d, time.Now())
		if err != nil {
			return datasets.DataImportReport{}, fmt.Errorf("decode SIRI-VM vehicle: %w", err)
		}
		retrievedRecords++
		if activity != nil {
			if event := vehicleUpdate(activity, dataset, datasource); event != nil {
				if err := observations.add(event); err != nil {
					log.Error().Err(err).Str("localID", event.LocalID).Msg("Failed to encode SIRI-VM location, skipping")
				}
			}
		}
		if retrievedRecords%observationBatchSize == 0 {
			if err := observations.flush(s.queue); err != nil {
				return datasets.DataImportReport{}, fmt.Errorf("publish SIRI-VM observations: %w", err)
			}
		}
	}
	if err := observations.flush(s.queue); err != nil {
		return datasets.DataImportReport{}, fmt.Errorf("publish SIRI-VM observations: %w", err)
	}

	log.Info().
		Str("dataset", dataset.Identifier).
		Int64("withtrip", observations.submitted).
		Int64("withlocation", observations.submitted).
		Int64("submitted", observations.submitted).
		Int64("total", retrievedRecords).
		Int64("gtfs_owned", observations.owned).
		Int64("cached_misses", observations.missed).
		Int64("repeated_observations", observations.repeated).
		Int64("superseded_observations", observations.replaced).
		Msg("Submitted vehicle updates")

	return datasets.DataImportReport{}, nil
}
