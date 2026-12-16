package siri_lite

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/adjust/rmq/v5"
	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"github.com/travigo/travigo/pkg/realtime/vehicletracker"
)

const (
	serviceEstimatedTimetable = "estimated-timetable"
	serviceVehicleMonitoring  = "vehicle-monitoring"
	serviceStopMonitoring     = "stop-monitoring"
	serviceGeneralMessage     = "general-message"
	serviceSituationExchange  = "situation-exchange"

	siriLiteSourceType = "siri-lite"
)

type SiriLite struct {
	queue   rmq.Queue
	payload any
}

func (s *SiriLite) SetupRealtimeQueue(queue rmq.Queue) {
	s.queue = queue
}

func (s *SiriLite) ParseFile(reader io.Reader) error {
	decoder := json.NewDecoder(reader)
	decoder.UseNumber()
	if err := decoder.Decode(&s.payload); err != nil {
		return fmt.Errorf("decode SIRI Lite JSON: %w", err)
	}
	return nil
}

func (s *SiriLite) Import(dataset datasets.DataSet, datasource *ctdf.DataSourceReference) (datasets.DataImportReport, error) {
	if !dataset.SupportedObjects.RealtimeJourneys && !dataset.SupportedObjects.ServiceAlerts {
		return datasets.DataImportReport{}, errors.New("This format requires realtime journeys or service alerts to be enabled")
	}
	if s.queue == nil {
		return datasets.DataImportReport{}, errors.New("SIRI Lite requires the realtime queue")
	}
	if dataset.LinkedDataset == "" {
		return datasets.DataImportReport{}, errors.New("SIRI Lite requires a linked static dataset")
	}
	if datasource != nil {
		datasource.OriginalFormat = string(datasets.DataSetFormatSiriLite)
	}

	service := normalize(dataset.CustomConfig["siriservice"])
	if service == "" {
		service = detectService(s.payload)
	}
	if !servicePayloadPresent(s.payload, service) {
		return datasets.DataImportReport{}, fmt.Errorf("SIRI Lite response does not contain a %s payload", service)
	}
	responseTime := firstTime(s.payload, "ResponseTimestamp", "responseTimestamp", "RecordedAtTime", "recordedAtTime")
	if responseTime.IsZero() {
		responseTime = time.Now()
	}
	if time.Since(responseTime) > 20*time.Minute {
		return datasets.DataImportReport{}, fmt.Errorf("SIRI Lite response is stale (%s)", responseTime.Format(time.RFC3339))
	}

	var imported int
	switch service {
	case serviceEstimatedTimetable:
		if !dataset.SupportedObjects.RealtimeJourneys {
			return datasets.DataImportReport{}, errors.New("estimated-timetable requires realtimejourneys to be enabled")
		}
		for _, journey := range findMaps(s.payload, "EstimatedVehicleJourney") {
			if err := s.publishTrip(dataset, datasource, journey, responseTime, findMaps(journey, "EstimatedCall"), findMaps(journey, "RecordedCall")); err != nil {
				return datasets.DataImportReport{}, err
			}
			imported++
		}
	case serviceVehicleMonitoring:
		if !dataset.SupportedObjects.RealtimeJourneys {
			return datasets.DataImportReport{}, errors.New("vehicle-monitoring requires realtimejourneys to be enabled")
		}
		for _, activity := range findMaps(s.payload, "VehicleActivity") {
			journey := mapValue(activity, "MonitoredVehicleJourney")
			if journey == nil {
				journey = activity
			}
			if err := s.publishTrip(dataset, datasource, journey, eventTime(activity, responseTime), findMaps(journey, "MonitoredCall"), nil); err != nil {
				return datasets.DataImportReport{}, err
			}
			imported++
		}
	case serviceStopMonitoring:
		if !dataset.SupportedObjects.RealtimeJourneys {
			return datasets.DataImportReport{}, errors.New("stop-monitoring requires realtimejourneys to be enabled")
		}
		for _, visit := range findMaps(s.payload, "MonitoredStopVisit") {
			journey := mapValue(visit, "MonitoredVehicleJourney")
			if journey == nil {
				journey = visit
			}
			calls := findMaps(journey, "MonitoredCall")
			if len(calls) == 0 {
				calls = findMaps(visit, "MonitoredCall")
			}
			if err := s.publishTrip(dataset, datasource, journey, eventTime(visit, responseTime), calls, nil); err != nil {
				return datasets.DataImportReport{}, err
			}
			imported++
		}
	case serviceGeneralMessage:
		if !dataset.SupportedObjects.ServiceAlerts {
			return datasets.DataImportReport{}, errors.New("general-message requires servicealerts to be enabled")
		}
		for _, message := range findMaps(s.payload, "GeneralMessage") {
			if err := s.publishAlert(dataset, datasource, message, responseTime, false); err != nil {
				return datasets.DataImportReport{}, err
			}
			imported++
		}
	case serviceSituationExchange:
		if !dataset.SupportedObjects.ServiceAlerts {
			return datasets.DataImportReport{}, errors.New("situation-exchange requires servicealerts to be enabled")
		}
		for _, situation := range findMaps(s.payload, "PtSituationElement") {
			if err := s.publishAlert(dataset, datasource, situation, responseTime, true); err != nil {
				return datasets.DataImportReport{}, err
			}
			imported++
		}
	default:
		return datasets.DataImportReport{}, fmt.Errorf("unsupported SIRI Lite service %q", service)
	}

	log.Info().Str("dataset", dataset.Identifier).Str("service", service).Int("submitted", imported).Msg("Submitted SIRI Lite updates")
	return datasets.DataImportReport{}, nil
}

func servicePayloadPresent(payload any, service string) bool {
	var keys []string
	switch service {
	case serviceEstimatedTimetable:
		keys = []string{"EstimatedTimetableDelivery", "EstimatedJourneyVersionFrame", "EstimatedVehicleJourney"}
	case serviceVehicleMonitoring:
		keys = []string{"VehicleMonitoringDelivery", "VehicleActivity"}
	case serviceStopMonitoring:
		keys = []string{"StopMonitoringDelivery", "MonitoredStopVisit"}
	case serviceGeneralMessage:
		keys = []string{"GeneralMessageDelivery", "GeneralMessage"}
	case serviceSituationExchange:
		keys = []string{"SituationExchangeDelivery", "PtSituationElement"}
	default:
		return false
	}
	for _, key := range keys {
		if hasKey(payload, key) {
			return true
		}
	}
	return false
}

func detectService(payload any) string {
	for _, item := range []struct {
		service string
		keys    []string
	}{
		{serviceEstimatedTimetable, []string{"EstimatedTimetableDelivery", "EstimatedVehicleJourney", "EstimatedJourneyVersionFrame"}},
		{serviceVehicleMonitoring, []string{"VehicleMonitoringDelivery", "VehicleActivity"}},
		{serviceStopMonitoring, []string{"StopMonitoringDelivery", "MonitoredStopVisit"}},
		{serviceGeneralMessage, []string{"GeneralMessageDelivery", "GeneralMessage"}},
		{serviceSituationExchange, []string{"SituationExchangeDelivery", "PtSituationElement"}},
	} {
		for _, key := range item.keys {
			if hasKey(payload, key) {
				return item.service
			}
		}
	}
	return ""
}

func (s *SiriLite) publishTrip(dataset datasets.DataSet, datasource *ctdf.DataSourceReference, journey map[string]any, observedAt time.Time, calls, recordedCalls []map[string]any) error {
	info := journeyReferences(journey, dataset.LinkedDataset)
	if len(calls) > 0 {
		if info["OriginRef"] == "" {
			info["OriginRef"] = referenceText(get(calls[0], "StopPointRef"))
		}
		if info["OriginAimedDepartureTime"] == "" {
			if aimed := firstTime(calls[0], "AimedDepartureTime", "AimedArrivalTime"); !aimed.IsZero() {
				info["OriginAimedDepartureTime"] = aimed.Format(time.RFC3339Nano)
			}
		}
	}
	vehicleRef := info["VehicleRef"]
	vehicleJourneyRef := firstNonEmpty(info["TripID"], info["DatedVehicleJourneyRef"], info["VehicleJourneyRef"])
	if vehicleJourneyRef == "" {
		vehicleJourneyRef = info["OriginAimedDepartureTime"]
	}
	if vehicleJourneyRef == "" {
		vehicleJourneyRef = vehicleRef
	}
	if vehicleJourneyRef == "" && info["LineRef"] == "" {
		return nil
	}

	timeframe := journeyDate(journey, info, observedAt)
	explicitServiceDate, hasExplicitServiceDate := explicitJourneyServiceDate(info)
	if hasExplicitServiceDate {
		timeframe = explicitServiceDate.Format("2006-01-02")
	}
	localID := strings.Join([]string{
		"SIRI-LITE", dataset.Identifier, timeframe, info["LineRef"], vehicleJourneyRef,
	}, ":")
	stopUpdates := stopUpdates(calls, dataset.LinkedDataset)
	actualCalls := make([]map[string]any, 0, len(calls)+len(recordedCalls))
	actualCalls = append(actualCalls, calls...)
	actualCalls = append(actualCalls, recordedCalls...)
	actualUpdates := actualStopUpdates(actualCalls, dataset.LinkedDataset)
	journeyOccupancy, clearVehicleOccupancy := siriLiteJourneyOccupancy(journey)
	if !hasExplicitServiceDate {
		// Response time and the first upcoming call cannot safely date a
		// retrospective actual after midnight.
		actualUpdates = nil
	}
	location := journeyLocation(journey)
	if len(stopUpdates) == 0 && len(actualUpdates) == 0 && location.Type == "" &&
		!journeyOccupancy.OccupancyAvailable && !journeyOccupancy.SeatedInformation && !journeyOccupancy.WheelchairInformation && !clearVehicleOccupancy {
		return nil
	}

	update := &vehicletracker.VehicleLocationUpdate{
		Location:               location,
		Timeframe:              timeframe,
		IdentifyingInformation: info,
		StopUpdates:            stopUpdates,
		ActualStopUpdates:      actualUpdates,
		VehicleIdentifier:      vehicleRef,
		Occupancy:              journeyOccupancy,
		ClearVehicleOccupancy:  clearVehicleOccupancy,
	}
	if at := firstTime(journey, "RecordedAtTime", "RecordedAt"); !at.IsZero() {
		update.PositionRecordedAt = &at
		for _, call := range calls {
			if !truthy(get(call, "VehicleAtStop")) {
				continue
			}
			id := referenceText(get(call, "StopPointRef"))
			if id == "" {
				id = referenceText(get(call, "StopRef"))
			}
			if id != "" {
				order, _ := strconv.Atoi(text(get(call, "Order")))
				update.AtStop = &vehicletracker.VehicleLocationEventStopUpdate{StopID: dataset.LinkedDataset + "-stop-" + id, JourneyStopIndex: order - 1, HasJourneyStopIndex: order > 0}
				break
			}
		}
	}
	event := &vehicletracker.VehicleUpdateEvent{
		LocalID:               localID,
		MessageType:           vehicletracker.VehicleUpdateEventTypeTrip,
		SourceType:            siriLiteSourceType,
		VehicleLocationUpdate: update,
		DataSource:            datasource,
		RecordedAt:            observedAt,
		SubmittedAt:           time.Now().UTC(),
	}
	return publish(s.queue, event)
}

func (s *SiriLite) publishAlert(dataset datasets.DataSet, datasource *ctdf.DataSourceReference, alert map[string]any, observedAt time.Time, situation bool) error {
	title, description := alertText(alert, situation)
	if title == "" && description == "" {
		return nil
	}
	identifyingInformation := alertReferences(alert, dataset.LinkedDataset)
	identifier := firstNonEmpty(
		referenceText(get(alert, "InfoMessageIdentifier")),
		referenceText(get(alert, "SituationNumber")),
		referenceText(get(alert, "SituationRef")),
	)
	if identifier == "" {
		identifier = alertScope(identifyingInformation)
	}
	if identifier == "" {
		identifier = fmt.Sprintf("%s-%s", title, description)
	}
	localID := fmt.Sprintf("SIRI-LITE-ALERT:%s:%s", dataset.Identifier, identifier)
	validFrom := firstTime(alert, "ValidFromTime", "ValidFrom", "CreationTime")
	if validity := mapValue(alert, "ValidityPeriod"); validity != nil {
		validFrom = firstNonZeroTime(validFrom, parseTime(get(validity, "StartTime")))
	}
	validUntil := firstTime(alert, "ValidUntilTime", "ValidUntil")
	if validity := mapValue(alert, "ValidityPeriod"); validity != nil {
		validUntil = firstNonZeroTime(validUntil, parseTime(get(validity, "EndTime")))
	}
	if validUntil.IsZero() {
		validUntil = time.Now().Add(24 * time.Hour)
	}
	if validUntil.Before(time.Now()) {
		return nil
	}
	if validFrom.IsZero() {
		validFrom = observedAt
	}

	alertType := ctdf.ServiceAlertTypeInformation
	severity := strings.ToLower(text(get(alert, "Severity")))
	if strings.Contains(severity, "severe") || strings.Contains(severity, "veryhigh") {
		alertType = ctdf.ServiceAlertTypeWarning
	}
	event := &vehicletracker.VehicleUpdateEvent{
		LocalID:     localID,
		MessageType: vehicletracker.VehicleUpdateEventTypeServiceAlert,
		SourceType:  siriLiteSourceType,
		ServiceAlertUpdate: &vehicletracker.ServiceAlertUpdate{
			Type:                   alertType,
			Title:                  title,
			Description:            description,
			ValidFrom:              validFrom,
			ValidUntil:             validUntil,
			IdentifyingInformation: identifyingInformation,
		},
		DataSource:  datasource,
		RecordedAt:  observedAt,
		SubmittedAt: time.Now().UTC(),
	}
	return publish(s.queue, event)
}

func alertScope(references []map[string]string) string {
	var scope []string
	for _, reference := range references {
		for key, value := range reference {
			if key != "LinkedDataset" && value != "" {
				scope = append(scope, key+"="+value)
			}
		}
	}
	sort.Strings(scope)
	return strings.Join(scope, "|")
}

func publish(queue rmq.Queue, event *vehicletracker.VehicleUpdateEvent) error {
	payload, err := vehicletracker.EncodeRealtimeQueueEvent(event)
	if err != nil {
		return fmt.Errorf("encode SIRI Lite event: %w", err)
	}
	if err := queue.PublishBytes(payload); err != nil {
		return fmt.Errorf("publish SIRI Lite event: %w", err)
	}
	return nil
}

func journeyReferences(journey map[string]any, linkedDataset string) map[string]string {
	framed := mapValue(journey, "FramedVehicleJourneyRef")
	vehicleJourneyRef := firstNonEmpty(
		referenceText(get(journey, "VehicleJourneyRef")),
		referenceText(get(journey, "DatedVehicleJourneyRef")),
		referenceText(get(framed, "DatedVehicleJourneyRef")),
	)
	datedRef := firstNonEmpty(
		referenceText(get(journey, "DatedVehicleJourneyRef")),
		referenceText(get(framed, "DatedVehicleJourneyRef")),
	)
	lineRef := referenceText(get(journey, "LineRef"))
	operatorRef := referenceText(get(journey, "OperatorRef"))
	originAimed := text(get(journey, "OriginAimedDepartureTime"))
	frameDate := firstNonEmpty(
		text(get(journey, "FramedVehicleJourneyDate")),
		referenceText(get(journey, "DataFrameRef")),
		referenceText(get(framed, "DataFrameRef")),
	)
	return map[string]string{
		"TripID":                   firstNonEmpty(text(get(journey, "TripID")), text(get(journey, "GTFS-TripID"))),
		"DatedVehicleJourneyRef":   datedRef,
		"VehicleJourneyRef":        vehicleJourneyRef,
		"RouteID":                  lineRef,
		"LineRef":                  lineRef,
		"ServiceNameRef":           lineRef,
		"PublishedLineName":        referenceText(get(journey, "PublishedLineName")),
		"DirectionRef":             referenceText(get(journey, "DirectionRef")),
		"OperatorRef":              operatorRef,
		"VehicleRef":               referenceText(get(journey, "VehicleRef")),
		"BlockRef":                 referenceText(get(journey, "BlockRef")),
		"OriginRef":                referenceText(get(journey, "OriginRef")),
		"DestinationRef":           referenceText(get(journey, "DestinationRef")),
		"OriginAimedDepartureTime": originAimed,
		"FramedVehicleJourneyDate": frameDate,
		"LinkedDataset":            linkedDataset,
	}
}

func journeyDate(journey map[string]any, info map[string]string, fallback time.Time) string {
	for _, candidate := range []string{
		info["FramedVehicleJourneyDate"],
		dateSuffix(info["DatedVehicleJourneyRef"]),
	} {
		if parsed := parseDate(candidate); !parsed.IsZero() {
			return parsed.Format("2006-01-02")
		}
	}
	if aimed := parseTime(info["OriginAimedDepartureTime"]); !aimed.IsZero() {
		return aimed.Format("2006-01-02")
	}
	if !fallback.IsZero() {
		return fallback.Format("2006-01-02")
	}
	return time.Now().Format("2006-01-02")
}

func explicitJourneyServiceDate(info map[string]string) (time.Time, bool) {
	for _, candidate := range []string{
		info["FramedVehicleJourneyDate"],
		dateSuffix(info["DatedVehicleJourneyRef"]),
	} {
		if parsed := parseDate(candidate); !parsed.IsZero() {
			return parsed, true
		}
	}
	return time.Time{}, false
}

func eventTime(record map[string]any, fallback time.Time) time.Time {
	return firstNonZeroTime(
		firstTime(record, "RecordedAtTime", "RecordedAt", "ResponseTimestamp"),
		fallback,
	)
}

func journeyLocation(journey map[string]any) ctdf.Location {
	vehicleLocation := mapValue(journey, "VehicleLocation")
	longitude := number(firstNonEmpty(text(get(vehicleLocation, "Longitude")), text(get(journey, "Longitude"))))
	latitude := number(firstNonEmpty(text(get(vehicleLocation, "Latitude")), text(get(journey, "Latitude"))))
	if math.IsNaN(longitude) || math.IsInf(longitude, 0) || math.IsNaN(latitude) || math.IsInf(latitude, 0) ||
		longitude < -180 || longitude > 180 || latitude < -90 || latitude > 90 || (longitude == 0 && latitude == 0) {
		return ctdf.Location{}
	}
	return ctdf.Location{Type: "Point", Coordinates: []float64{longitude, latitude}}
}

func stopUpdates(calls []map[string]any, linkedDataset string) []vehicletracker.VehicleLocationEventStopUpdate {
	type orderedUpdate struct {
		order    int
		sequence int
		update   vehicletracker.VehicleLocationEventStopUpdate
	}
	ordered := make([]orderedUpdate, 0, len(calls))
	for sequence, call := range calls {
		stopID := referenceText(get(call, "StopPointRef"))
		if stopID == "" {
			stopID = referenceText(get(call, "StopRef"))
		}
		if stopID == "" {
			continue
		}
		arrival := firstTime(call, "ExpectedArrivalTime", "ActualArrivalTime", "ArrivalTime")
		departure := firstTime(call, "ExpectedDepartureTime", "ActualDepartureTime", "DepartureTime")
		percentageType, timing := "Estimated", "Arrival"
		if truthy(get(call, "VehicleAtStop")) {
			percentageType, timing = "Measured", "AtStop"
		}
		occupancy, clearOccupancy, clearOccupancyTiming := siriLiteStopOccupancy(call, percentageType, timing)
		if arrival.IsZero() && departure.IsZero() && occupancy == nil && !clearOccupancy {
			continue
		}
		order, _ := strconv.Atoi(text(get(call, "Order")))
		ordered = append(ordered, orderedUpdate{
			order: order, sequence: sequence,
			update: vehicletracker.VehicleLocationEventStopUpdate{
				StopID:               fmt.Sprintf("%s-stop-%s", linkedDataset, stopID),
				JourneyStopIndex:     order - 1,
				HasJourneyStopIndex:  order > 0,
				ExcludeForecast:      firstTime(call, "ExpectedArrivalTime").IsZero(),
				ArrivalTime:          arrival,
				DepartureTime:        departure,
				Occupancy:            occupancy,
				ClearOccupancy:       clearOccupancy,
				ClearOccupancyTiming: clearOccupancyTiming,
			},
		})
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].order > 0 && ordered[j].order > 0 && ordered[i].order != ordered[j].order {
			return ordered[i].order < ordered[j].order
		}
		if ordered[i].order > 0 && ordered[j].order == 0 {
			return true
		}
		if ordered[i].order == 0 && ordered[j].order > 0 {
			return false
		}
		return ordered[i].sequence < ordered[j].sequence
	})
	updates := make([]vehicletracker.VehicleLocationEventStopUpdate, 0, len(ordered))
	for _, item := range ordered {
		updates = append(updates, item.update)
	}
	return updates
}

func siriLiteStopOccupancy(value map[string]any, percentageType, timing string) (*ctdf.RealtimeJourneyStopOccupancy, bool, string) {
	clearTiming := ""
	if expectedDeparture := mapValue(value, "ExpectedDepartureOccupancy"); expectedDeparture != nil {
		if occupancy, unknown := siriLiteOccupancyForScope(expectedDeparture, "Estimated", "AfterDeparture"); occupancy != nil {
			return occupancy, false, ""
		} else if unknown {
			clearTiming = "AfterDeparture"
		}
	}
	occupancy, unknown := siriLiteOccupancyForScope(value, percentageType, timing)
	if unknown {
		if clearTiming != "" && clearTiming != timing {
			return nil, true, ""
		}
		return nil, true, timing
	}
	return occupancy, clearTiming != "", clearTiming
}

func siriLiteOccupancyForScope(value map[string]any, percentageType, timing string) (*ctdf.RealtimeJourneyStopOccupancy, bool) {
	percentageValue := firstNonEmpty(text(get(value, "OccupancyPercentage")), text(get(value, "Percentage")))
	rawStatus := firstNonEmpty(
		text(get(value, "Occupancy")),
		text(get(value, "OccupancyLevel")),
		text(get(value, "LoadStatus")),
	)
	status := siriLiteOccupancyStatus(rawStatus)
	occupancy := &ctdf.RealtimeJourneyStopOccupancy{Status: status, PercentageType: percentageType, Timing: timing}
	if percentageValue != "" {
		percentage := number(percentageValue)
		if !math.IsNaN(percentage) && !math.IsInf(percentage, 0) && percentage >= 0 && percentage <= 100 {
			wholePercentage := int(math.Round(percentage))
			occupancy.Percentage = &wholePercentage
		}
	}
	if occupancy.Percentage == nil && occupancy.Status == "" {
		return nil, normalize(rawStatus) == "unknown"
	}
	return occupancy, false
}

func siriLiteJourneyOccupancy(journey map[string]any) (ctdf.RealtimeJourneyOccupancy, bool) {
	occupancy := ctdf.RealtimeJourneyOccupancy{}
	vehicleJourney := mapValue(mapValue(journey, "Extensions"), "VehicleJourney")
	seatedOccupancy := number(firstNonEmpty(text(get(journey, "SeatedOccupancy")), text(get(vehicleJourney, "SeatedOccupancy"))))
	seatedCapacity := number(firstNonEmpty(text(get(journey, "SeatedCapacity")), text(get(vehicleJourney, "SeatedCapacity"))))
	wheelchairOccupancy := number(firstNonEmpty(text(get(journey, "WheelchairOccupancy")), text(get(vehicleJourney, "WheelchairOccupancy"))))
	wheelchairCapacity := number(firstNonEmpty(text(get(journey, "WheelchairCapacity")), text(get(vehicleJourney, "WheelchairCapacity"))))
	hasSeatedOccupancy := !math.IsNaN(seatedOccupancy) && seatedOccupancy >= 0 && !math.IsNaN(seatedCapacity) && seatedCapacity > 0
	hasWheelchairOccupancy := !math.IsNaN(wheelchairOccupancy) && wheelchairOccupancy >= 0 && !math.IsNaN(wheelchairCapacity) && wheelchairCapacity > 0
	if hasSeatedOccupancy {
		occupancy.SeatedInformation = true
		occupancy.SeatedOccupancy = int(seatedOccupancy)
		occupancy.SeatedCapacity = int(seatedCapacity)
	}
	if hasWheelchairOccupancy {
		occupancy.WheelchairInformation = true
		occupancy.WheelchairOccupancy = int(wheelchairOccupancy)
		occupancy.WheelchairCapacity = int(wheelchairCapacity)
	}
	if occupancy.SeatedInformation {
		occupancy.OccupancyAvailable = true
		occupancy.ActualValues = true
		occupancy.Occupancy = occupancy.SeatedOccupancy + occupancy.WheelchairOccupancy
		occupancy.Capacity = occupancy.SeatedCapacity + occupancy.WheelchairCapacity
		if occupancy.Capacity > 0 {
			occupancy.TotalPercentageOccupancy = occupancy.Occupancy * 100 / occupancy.Capacity
		}
		return occupancy, false
	}

	stopOccupancy, explicitUnknown := siriLiteOccupancyForScope(journey, "Estimated", "Arrival")
	if stopOccupancy == nil && vehicleJourney != nil {
		var nestedUnknown bool
		stopOccupancy, nestedUnknown = siriLiteOccupancyForScope(vehicleJourney, "Estimated", "Arrival")
		explicitUnknown = explicitUnknown || nestedUnknown
	}
	if stopOccupancy == nil {
		return occupancy, explicitUnknown
	}
	occupancy.OccupancyAvailable = true
	occupancy.ActualValues = stopOccupancy.Percentage != nil
	if stopOccupancy.Percentage != nil {
		occupancy.TotalPercentageOccupancy = *stopOccupancy.Percentage
	} else {
		occupancy.TotalPercentageOccupancy = siriLiteStatusPercentage(stopOccupancy.Status)
	}
	return occupancy, false
}

func truthy(value any) bool {
	switch typed := value.(type) {
	case bool:
		return typed
	case string:
		return strings.EqualFold(strings.TrimSpace(typed), "true")
	default:
		return false
	}
}

func siriLiteOccupancyStatus(value string) string {
	switch normalize(value) {
	case "empty":
		return "EMPTY"
	case "manyseatsavailable":
		return "MANY_SEATS_AVAILABLE"
	case "fewseatsavailable":
		return "FEW_SEATS_AVAILABLE"
	case "seatsavailable":
		return "SEATS_AVAILABLE"
	case "standingavailable":
		return "STANDING_AVAILABLE"
	case "standingroomonly":
		return "STANDING_ROOM_ONLY"
	case "full":
		return "FULL"
	case "notacceptingpassengers":
		return "NOT_ACCEPTING_PASSENGERS"
	case "notboardable":
		return "NOT_BOARDABLE"
	default:
		return ""
	}
}

func siriLiteStatusPercentage(status string) int {
	switch status {
	case "EMPTY":
		return 0
	case "MANY_SEATS_AVAILABLE":
		return 20
	case "FEW_SEATS_AVAILABLE":
		return 40
	case "SEATS_AVAILABLE":
		return 40
	case "STANDING_AVAILABLE", "STANDING_ROOM_ONLY":
		return 70
	case "FULL", "NOT_ACCEPTING_PASSENGERS", "NOT_BOARDABLE":
		return 100
	default:
		return 0
	}
}

// actualStopUpdates accepts only fields explicitly labelled as actual by the
// SIRI producer. Expected and aimed values stay on the prediction path.
func actualStopUpdates(calls []map[string]any, linkedDataset string) []vehicletracker.VehicleLocationEventActualStopUpdate {
	type orderedUpdate struct {
		order    int
		hasOrder bool
		sequence int
		update   vehicletracker.VehicleLocationEventActualStopUpdate
	}
	ordered := make([]orderedUpdate, 0, len(calls))
	seen := make(map[string]struct{}, len(calls))
	for sequence, call := range calls {
		stopID := referenceText(get(call, "StopPointRef"))
		if stopID == "" {
			stopID = referenceText(get(call, "StopRef"))
		}
		if stopID == "" {
			continue
		}
		arrival := firstTime(call, "ActualArrivalTime")
		departure := firstTime(call, "ActualDepartureTime")
		if arrival.IsZero() && departure.IsZero() {
			continue
		}
		providerOrder, _ := strconv.Atoi(text(get(call, "Order")))
		hasOrder := providerOrder > 0
		order := 0
		if hasOrder {
			// SIRI call Order is one-based; the shared observation path uses the
			// zero-based occurrence index used by the timetable.
			order = providerOrder - 1
		}
		revision := referenceText(get(call, "VersionRef"))
		if revision == "" {
			if recordedAt := firstTime(call, "RecordedAtTime"); !recordedAt.IsZero() {
				revision = recordedAt.UTC().Format("2006-01-02T15:04:05.000000000Z")
			}
		}
		update := vehicletracker.VehicleLocationEventActualStopUpdate{
			StopID:         fmt.Sprintf("%s-stop-%s", linkedDataset, stopID),
			ArrivalTime:    arrival,
			DepartureTime:  departure,
			Order:          order,
			HasOrder:       hasOrder,
			SourceRevision: revision,
			RevisionAt:     firstTime(call, "RecordedAtTime", "RecordedAt"),
		}
		key := fmt.Sprintf("%s|%d|%s|%s", update.StopID, order,
			arrival.UTC().Format(time.RFC3339Nano), departure.UTC().Format(time.RFC3339Nano))
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		ordered = append(ordered, orderedUpdate{order: order, hasOrder: hasOrder, sequence: sequence, update: update})
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].hasOrder && ordered[j].hasOrder && ordered[i].order != ordered[j].order {
			return ordered[i].order < ordered[j].order
		}
		if ordered[i].hasOrder && !ordered[j].hasOrder {
			return true
		}
		if !ordered[i].hasOrder && ordered[j].hasOrder {
			return false
		}
		return ordered[i].sequence < ordered[j].sequence
	})
	updates := make([]vehicletracker.VehicleLocationEventActualStopUpdate, 0, len(ordered))
	for _, item := range ordered {
		updates = append(updates, item.update)
	}
	return updates
}

func alertText(alert map[string]any, situation bool) (string, string) {
	if situation {
		title := firstNonEmpty(text(get(alert, "Summary")), text(get(alert, "SummaryText")), text(get(alert, "Title")))
		description := firstNonEmpty(text(get(alert, "Description")), text(get(alert, "DescriptionText")), text(get(alert, "Advice")))
		return title, description
	}
	content := mapValue(alert, "Content")
	messages := findMaps(content, "Message")
	var shortMessage, longMessage, fallback string
	for _, message := range messages {
		messageText := text(get(message, "MessageText"))
		if messageText == "" {
			continue
		}
		switch normalize(text(get(message, "MessageType"))) {
		case "shortmessage":
			shortMessage = messageText
		case "longmessage":
			longMessage = messageText
		default:
			if fallback == "" {
				fallback = messageText
			}
		}
	}
	if shortMessage == "" {
		shortMessage = fallback
	}
	if longMessage == "" {
		longMessage = fallback
	}
	if longMessage == "" {
		longMessage = shortMessage
	}
	return shortMessage, longMessage
}

func alertReferences(alert map[string]any, linkedDataset string) []map[string]string {
	lines := referenceValues(alert, "LineRef", "PublishedLineRef")
	stops := referenceValues(alert, "StopPointRef", "StopRef")
	trips := referenceValues(alert, "TripID", "VehicleJourneyRef", "DatedVehicleJourneyRef")
	var references []map[string]string
	for _, line := range lines {
		references = append(references, map[string]string{"LineRef": line, "RouteID": line, "LinkedDataset": linkedDataset})
	}
	for _, stop := range stops {
		references = append(references, map[string]string{"StopPointRef": stop, "LinkedDataset": linkedDataset})
	}
	for _, trip := range trips {
		references = append(references, map[string]string{
			"TripID": trip, "VehicleJourneyRef": trip, "DatedVehicleJourneyRef": trip, "LinkedDataset": linkedDataset,
		})
	}
	if len(references) == 0 {
		references = append(references, map[string]string{"LinkedDataset": linkedDataset})
	}
	return references
}

func referenceValues(value any, names ...string) []string {
	wanted := make(map[string]bool, len(names))
	for _, name := range names {
		wanted[normalize(name)] = true
	}
	var result []string
	var walk func(any)
	walk = func(value any) {
		switch typed := value.(type) {
		case map[string]any:
			for key, child := range typed {
				if wanted[normalize(key)] {
					for _, candidate := range toValues(child) {
						if ref := referenceText(candidate); ref != "" {
							result = append(result, ref)
						}
					}
				} else {
					walk(child)
				}
			}
		case []any:
			for _, child := range typed {
				walk(child)
			}
		}
	}
	walk(value)
	return unique(result)
}

func findMaps(value any, key string) []map[string]any {
	wanted := normalize(key)
	var result []map[string]any
	var walk func(any)
	walk = func(value any) {
		switch typed := value.(type) {
		case map[string]any:
			for name, child := range typed {
				if normalize(name) == wanted {
					for _, item := range toValues(child) {
						if object, ok := item.(map[string]any); ok {
							result = append(result, object)
						}
					}
				}
				walk(child)
			}
		case []any:
			for _, child := range typed {
				walk(child)
			}
		}
	}
	walk(value)
	return result
}

func hasKey(value any, key string) bool {
	wanted := normalize(key)
	switch typed := value.(type) {
	case map[string]any:
		for name, child := range typed {
			if normalize(name) == wanted || hasKey(child, key) {
				return true
			}
		}
	case []any:
		for _, child := range typed {
			if hasKey(child, key) {
				return true
			}
		}
	}
	return false
}

func mapValue(value any, key string) map[string]any {
	for _, candidate := range toValues(get(value, key)) {
		if object, ok := candidate.(map[string]any); ok {
			return object
		}
	}
	return nil
}

func get(value any, key string) any {
	object, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	wanted := normalize(key)
	for name, child := range object {
		if normalize(name) == wanted {
			return child
		}
	}
	return nil
}

func toValues(value any) []any {
	if values, ok := value.([]any); ok {
		return values
	}
	if value == nil {
		return nil
	}
	return []any{value}
}

func text(value any) string {
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed)
	case json.Number:
		return typed.String()
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64)
	case map[string]any:
		if nested := get(typed, "value"); nested != nil {
			return text(nested)
		}
		if nested := get(typed, "Text"); nested != nil {
			return text(nested)
		}
	case []any:
		if len(typed) > 0 {
			return text(typed[0])
		}
	}
	return ""
}

func referenceText(value any) string {
	return text(value)
}

func firstTime(value any, keys ...string) time.Time {
	for _, key := range keys {
		if parsed := parseTime(findValue(value, key)); !parsed.IsZero() {
			return parsed
		}
	}
	return time.Time{}
}

func findValue(value any, key string) any {
	if direct := get(value, key); direct != nil {
		return direct
	}
	switch typed := value.(type) {
	case map[string]any:
		for _, child := range typed {
			if found := findValue(child, key); found != nil {
				return found
			}
		}
	case []any:
		for _, child := range typed {
			if found := findValue(child, key); found != nil {
				return found
			}
		}
	}
	return nil
}

func firstNonZeroTime(values ...time.Time) time.Time {
	for _, value := range values {
		if !value.IsZero() {
			return value
		}
	}
	return time.Time{}
}

func parseTime(value any) time.Time {
	date := text(value)
	if date == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05.999999999", "2006-01-02T15:04:05"} {
		if parsed, err := time.Parse(layout, date); err == nil {
			return parsed
		}
	}
	return time.Time{}
}

func parseDate(value string) time.Time {
	value = strings.TrimSpace(value)
	for _, layout := range []string{"2006-01-02", "20060102"} {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed
		}
	}
	return time.Time{}
}

func dateSuffix(value string) string {
	if len(value) >= 10 {
		candidate := value[len(value)-10:]
		if !parseDate(candidate).IsZero() {
			return candidate
		}
	}
	if len(value) >= 8 {
		candidate := value[len(value)-8:]
		if !parseDate(candidate).IsZero() {
			return candidate
		}
	}
	return ""
}

func number(value string) float64 {
	parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	if err != nil {
		return math.NaN()
	}
	return parsed
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func unique(values []string) []string {
	seen := make(map[string]bool, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		if value != "" && !seen[value] {
			seen[value] = true
			result = append(result, value)
		}
	}
	return result
}

func normalize(value string) string {
	return strings.ToLower(strings.NewReplacer("-", "", "_", "", " ", "").Replace(value))
}
