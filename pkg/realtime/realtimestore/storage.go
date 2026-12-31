package realtimestore

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
)

type storedRealtimeJourney struct {
	PrimaryIdentifier                   string                              `json:"id"`
	OtherIdentifiers                    map[string]string                   `json:"oi,omitempty"`
	ActivelyTracked                     bool                                `json:"at"`
	Journey                             *storedJourney                      `json:"j,omitempty"`
	Service                             *storedService                      `json:"s,omitempty"`
	JourneyRunDate                      time.Time                           `json:"jrd,omitempty"`
	SourceTripID                        string                              `json:"tid,omitempty"`
	CreationDateTime                    time.Time                           `json:"cdt,omitempty"`
	ModificationDateTime                time.Time                           `json:"mdt"`
	TimeoutDurationMinutes              int                                 `json:"to,omitempty"`
	DataSource                          *ctdf.DataSourceReference           `json:"ds,omitempty"`
	VehicleLocation                     *ctdf.Location                      `json:"vl,omitempty"`
	VehicleLocationDesc                 string                              `json:"vld,omitempty"`
	VehicleBearing                      float64                             `json:"vb,omitempty"`
	DepartedStopRef                     string                              `json:"dep,omitempty"`
	NextStopRef                         string                              `json:"next,omitempty"`
	NextStopIndex                       int                                 `json:"nexti,omitempty"`
	Stops                               map[string]*storedRealtimeStop      `json:"st,omitempty"`
	Offset                              time.Duration                       `json:"off,omitempty"`
	Reliability                         ctdf.RealtimeJourneyReliabilityType `json:"rel,omitempty"`
	VehicleRef                          string                              `json:"veh,omitempty"`
	VehicleRefs                         map[string]string                   `json:"vehs,omitempty"`
	VehicleRefObservedAt                map[string]time.Time                `json:"vehat,omitempty"`
	VehicleRegistration                 string                              `json:"vrn,omitempty"`
	Cancelled                           bool                                `json:"can,omitempty"`
	SuppressFromDepartures              bool                                `json:"sfd,omitempty"`
	SuppressFromDepartureDates          []string                            `json:"sfdd,omitempty"`
	ReplacedByJourneyRef                string                              `json:"rbr,omitempty"`
	Occupancy                           *ctdf.RealtimeJourneyOccupancy      `json:"occ,omitempty"`
	OccupancyObservedAt                 time.Time                           `json:"occat,omitempty"`
	OccupancyDataSourceID               string                              `json:"occds,omitempty"`
	OccupancyVehicleID                  string                              `json:"occveh,omitempty"`
	DarwinFormationLoadingObservedAt    time.Time                           `json:"dfloat,omitempty"`
	DarwinFormationLoadingLocationByFID map[string]string                   `json:"dfloc,omitempty"`
	DarwinFormationLoadingSummaryFID    string                              `json:"dflsumfid,omitempty"`
	DarwinFormationLoadingClearPending  bool                                `json:"dflcp,omitempty"`
	DetailedRail                        *ctdf.JourneyDetailedRail           `json:"rail,omitempty"`
	DetailedBus                         *ctdf.JourneyDetailedBus            `json:"bus,omitempty"`
}

type storedJourney struct {
	PrimaryIdentifier    string              `json:"id"`
	ServiceRef           string              `json:"sr,omitempty"`
	Service              *storedService      `json:"s,omitempty"`
	OperatorRef          string              `json:"or,omitempty"`
	Operator             *storedOperator     `json:"op,omitempty"`
	DepartureTimezone    string              `json:"tz,omitempty"`
	TrackRef             string              `json:"tr,omitempty"`
	DestinationDisplay   string              `json:"dest,omitempty"`
	ReplacesJourneyRefs  []string            `json:"rep,omitempty"`
	ScheduleAmendmentRef string              `json:"ar,omitempty"`
	Calls                []storedJourneyCall `json:"calls,omitempty"`
}

// Realtime snapshots keep timetable calls and track refs without hydrated
// stops, track coordinates or request-only data.
type storedJourneyCall struct {
	StopRef             string                         `json:"s"`
	FormationID         string                         `json:"fid,omitempty"`
	GTFSStopSequence    int                            `json:"gs,omitempty"`
	HasGTFSStopSequence bool                           `json:"hgs,omitempty"`
	Arrival             *ctdf.ServiceTime              `json:"a,omitempty"`
	Departure           *ctdf.ServiceTime              `json:"d,omitempty"`
	Platform            string                         `json:"p,omitempty"`
	Activity            []ctdf.JourneyPathItemActivity `json:"x,omitempty"`
	Start               bool                           `json:"start,omitempty"`
	End                 bool                           `json:"end,omitempty"`
	Distance            int                            `json:"di,omitempty"`
	DestinationDisplay  string                         `json:"dd,omitempty"`
	TrackRef            string                         `json:"tr,omitempty"`
	PassingPath         []string                       `json:"pp,omitempty"`
}

type storedService struct {
	PrimaryIdentifier    string             `json:"id,omitempty"`
	ServiceName          string             `json:"name,omitempty"`
	OperatorRef          string             `json:"or,omitempty"`
	BrandColour          string             `json:"bc,omitempty"`
	SecondaryBrandColour string             `json:"sbc,omitempty"`
	BrandIcon            string             `json:"bi,omitempty"`
	BrandDisplayMode     string             `json:"bdm,omitempty"`
	TransportType        ctdf.TransportType `json:"tt,omitempty"`
}

type storedOperator struct {
	PrimaryIdentifier string             `json:"id,omitempty"`
	PrimaryName       string             `json:"name,omitempty"`
	TransportType     ctdf.TransportType `json:"tt,omitempty"`
}

type storedRealtimeStop struct {
	StopRef               string                             `json:"sr,omitempty"`
	JourneyStopIndex      int                                `json:"si,omitempty"`
	Occupancy             *ctdf.RealtimeJourneyStopOccupancy `json:"o,omitempty"`
	OccupancyObservedAt   time.Time                          `json:"oa,omitempty"`
	OccupancyDataSourceID string                             `json:"ods,omitempty"`
	OccupancyVehicleID    string                             `json:"ov,omitempty"`
	Platform              string                             `json:"p,omitempty"`
	ArrivalTime           time.Time                          `json:"a,omitempty"`
	DepartureTime         time.Time                          `json:"d,omitempty"`
	TimeType              ctdf.RealtimeJourneyStopTimeType   `json:"t,omitempty"`
	Cancelled             bool                               `json:"c,omitempty"`
}

// TrackerSchedule holds the unchanged timetable portion of the Redis document.
type TrackerSchedule struct {
	timetable   *ctdf.Journey
	encodedMsgp []byte
}

// PrepareTrackerSchedule accepts an immutable scheduled journey. Dynamic and
// merge writers use their regular encoding path.
func PrepareTrackerSchedule(journey *ctdf.Journey) *TrackerSchedule {
	if journey == nil || journey.PrimaryIdentifier == "" {
		return nil
	}
	data, err := encodeMsgpTimetable(storedJourneyFromCTDF(journey, ""))
	if err != nil || len(data) == 0 {
		return nil
	}
	// Msgsize is an upper bound; don't retain unused capacity for cached schedules.
	if cap(data)-len(data) > len(data)/4 {
		data = bytes.Clone(data)
	}
	return &TrackerSchedule{timetable: journey, encodedMsgp: data}
}

// Reproduce historic JSON only when comparing a legacy row to the immutable
// timetable. All prepared schedules and new snapshots are binary.
func (schedule *TrackerSchedule) jsonTimetable() (json.RawMessage, error) {
	return json.Marshal(storedJourneyFromCTDF(schedule.timetable, ""))
}
func (schedule *TrackerSchedule) EncodedSize() int {
	if schedule == nil {
		return 0
	}
	return cap(schedule.encodedMsgp)
}

// The raw field shadows the normal timetable while preserving the JSON Redis format.
type storedTrackerSnapshot struct {
	*storedRealtimeJourney
	Timetable json.RawMessage `json:"j,omitempty"`
}

func decodeTrackerSnapshot(ctx context.Context, data []byte, schedule *TrackerSchedule) (*ctdf.RealtimeJourney, error) {
	if schedule == nil {
		return decodeStoredRealtimeJourney(ctx, data, false)
	}
	if isMsgpDetails(data) {
		stored, encodedTimetable, err := decodeMsgpDetails(data)
		if err != nil {
			return nil, err
		}
		if len(encodedTimetable) != 0 && bytes.Equal(encodedTimetable, schedule.encodedMsgp) {
			return reuseTrackerTimetable(stored.toCTDF(ctx, false), schedule), nil
		}
		// A different (or unprepared) schedule must not overwrite the
		// persisted timetable used to compare previous predictions.
		if err := readSnapshotTimetable(stored, encodedTimetable); err != nil {
			return nil, err
		}
		return stored.toCTDF(ctx, false), nil
	}
	stored := storedTrackerSnapshot{storedRealtimeJourney: &storedRealtimeJourney{}}
	if err := json.Unmarshal(data, &stored); err != nil || stored.PrimaryIdentifier == "" {
		return decodeStoredRealtimeJourney(ctx, data, false)
	}
	encoded, err := schedule.jsonTimetable()
	if err != nil || !bytes.Equal(stored.Timetable, encoded) {
		if len(stored.Timetable) != 0 {
			if err := json.Unmarshal(stored.Timetable, &stored.Journey); err != nil {
				return decodeStoredRealtimeJourney(ctx, data, false)
			}
		}
		return stored.toCTDF(ctx, false), nil
	}
	return reuseTrackerTimetable(stored.toCTDF(ctx, false), schedule), nil
}

func readSnapshotTimetable(stored *storedRealtimeJourney, raw []byte) error {
	if len(raw) == 0 {
		return nil
	}
	timetable, err := decodeMsgpTimetable(raw)
	if err != nil {
		return fmt.Errorf("decode realtime snapshot timetable: %w", err)
	}
	stored.Journey = timetable
	return nil
}

func reuseTrackerTimetable(previous *ctdf.RealtimeJourney, schedule *TrackerSchedule) *ctdf.RealtimeJourney {
	timetable := *schedule.timetable
	timetable.Service = previous.Service
	if len(timetable.Calls) > 0 {
		timetable.DepartureTime = timetable.Calls[0].Departure
	}
	previous.Journey = &timetable
	return previous
}

func storedRealtimeJourneyFromCTDF(realtimeJourney *ctdf.RealtimeJourney) *storedRealtimeJourney {
	if realtimeJourney == nil {
		return nil
	}
	stored := storedRealtimeJourneyWithoutSchedule(realtimeJourney)
	stored.Journey = storedJourneyFromCTDF(realtimeJourney.Journey, realtimeJourney.PrimaryIdentifier)
	return stored
}

func storedRealtimeJourneyWithoutSchedule(realtimeJourney *ctdf.RealtimeJourney) *storedRealtimeJourney {
	stored := storedRealtimeJourneyMetadata(realtimeJourney)
	stored.Stops = storedRealtimeStopsFromCTDF(realtimeJourney.Stops)
	return stored
}

func storedRealtimeJourneyMetadata(realtimeJourney *ctdf.RealtimeJourney) *storedRealtimeJourney {
	stored := &storedRealtimeJourney{
		PrimaryIdentifier:                   realtimeJourney.PrimaryIdentifier,
		OtherIdentifiers:                    realtimeJourney.OtherIdentifiers,
		ActivelyTracked:                     realtimeJourney.ActivelyTracked,
		Service:                             storedServiceFromCTDF(realtimeJourney.Service),
		JourneyRunDate:                      realtimeJourney.JourneyRunDate.Midnight(time.UTC),
		SourceTripID:                        realtimeJourney.SourceTripID,
		CreationDateTime:                    realtimeJourney.CreationDateTime,
		ModificationDateTime:                realtimeJourney.ModificationDateTime,
		TimeoutDurationMinutes:              realtimeJourney.TimeoutDurationMinutes,
		DataSource:                          realtimeJourney.DataSource,
		VehicleLocationDesc:                 realtimeJourney.VehicleLocationDescription,
		VehicleBearing:                      realtimeJourney.VehicleBearing,
		DepartedStopRef:                     realtimeJourney.DepartedStopRef,
		NextStopRef:                         realtimeJourney.NextStopRef,
		NextStopIndex:                       realtimeJourney.NextStopIndex,
		DarwinFormationLoadingObservedAt:    realtimeJourney.DarwinFormationLoadingObservedAt,
		DarwinFormationLoadingLocationByFID: realtimeJourney.DarwinFormationLoadingLocationByFID,
		DarwinFormationLoadingSummaryFID:    realtimeJourney.DarwinFormationLoadingSummaryFID,
		DarwinFormationLoadingClearPending:  realtimeJourney.DarwinFormationLoadingClearPending,
		Offset:                              realtimeJourney.Offset,
		Reliability:                         realtimeJourney.Reliability,
		VehicleRef:                          realtimeJourney.VehicleRef,
		VehicleRefs:                         realtimeJourney.VehicleRefs,
		VehicleRefObservedAt:                withDirectionalCancellationMetadata(realtimeJourney),
		VehicleRegistration:                 realtimeJourney.VehicleRegistration,
		Cancelled:                           realtimeJourney.Cancelled,
		SuppressFromDepartures:              realtimeJourney.SuppressFromDepartures,
		SuppressFromDepartureDates:          realtimeJourney.SuppressFromDepartureDates,
		ReplacedByJourneyRef:                realtimeJourney.ReplacedByJourneyRef,
	}

	// Timestamped rail positions belong to the location overlay. Copying the
	// coordinates alone would allow an old snapshot to surface without metadata.
	if realtimeJourney.VehicleLocation.Type != "" && realtimeJourney.VehicleLocationObservedAt == nil {
		location := realtimeJourney.VehicleLocation
		stored.VehicleLocation = &location
	}
	if hasOccupancy(realtimeJourney.Occupancy) {
		occupancy := realtimeJourney.Occupancy
		stored.Occupancy = &occupancy
		stored.OccupancyObservedAt = occupancy.ObservedAt
		stored.OccupancyDataSourceID = occupancy.DataSourceID
		stored.OccupancyVehicleID = occupancy.VehicleID
	}
	if realtimeJourney.DetailedMotorvehicleInformation != (ctdf.JourneyDetailedBus{}) {
		details := realtimeJourney.DetailedMotorvehicleInformation
		stored.DetailedBus = &details
	}
	return stored
}

func storedJourneyFromCTDF(journey *ctdf.Journey, realtimeJourneyID string) *storedJourney {
	if journey == nil {
		return nil
	}

	// Performance Review [Set Q] [PR128] [P2]: Each full SaveRealtimeJourney copies/serialises
	// the scheduled path even when only estimates or position changed; readers decode it
	// again. Location-only updates already have a separate overlay write. Consider a
	// versioned static-journey reference plus a smaller mutable record backed by static
	// caches. Synthetic journeys still need their dynamic route; preserve timetable
	// revisions, expiry and event comparisons. Profile payload bytes and allocations.
	stored := &storedJourney{
		PrimaryIdentifier:    journey.PrimaryIdentifier,
		ServiceRef:           journey.ServiceRef,
		OperatorRef:          journey.OperatorRef,
		DepartureTimezone:    journey.DepartureTimezone,
		TrackRef:             journey.TrackRef,
		DestinationDisplay:   journey.DestinationDisplay,
		ReplacesJourneyRefs:  journey.ReplacesJourneyRefs,
		ScheduleAmendmentRef: journey.ScheduleAmendmentRef,
		Calls:                storedJourneyCallsFromCTDF(journey.Calls),
	}

	if journey.PrimaryIdentifier == realtimeJourneyID {
		stored.Service = storedServiceFromCTDF(journey.Service)
		stored.Operator = storedOperatorFromCTDF(journey.Operator)
	}

	return stored
}

func storedJourneyCallsFromCTDF(calls []ctdf.JourneyCall) []storedJourneyCall {
	if len(calls) == 0 {
		return nil
	}
	stored := make([]storedJourneyCall, len(calls))
	for index := range calls {
		call := &calls[index]
		item := &stored[index]
		item.StopRef = call.StopRef
		item.FormationID = call.FormationID
		item.GTFSStopSequence = call.GTFSStopSequence
		item.HasGTFSStopSequence = call.HasGTFSStopSequence
		if !call.Arrival.IsZero() {
			item.Arrival = &call.Arrival
		}
		if !call.Departure.IsZero() {
			item.Departure = &call.Departure
		}
		item.Platform = call.Platform
		item.Activity = call.Activity
		item.Start, item.End = call.Start, call.End
		if leg := call.Outgoing; leg != nil {
			item.Distance = leg.Distance
			item.DestinationDisplay = leg.DestinationDisplay
			item.TrackRef = leg.TrackRef
			item.PassingPath = leg.PassingPath
		}
	}
	return stored
}

func storedServiceFromCTDF(service *ctdf.Service) *storedService {
	if service == nil {
		return nil
	}

	return &storedService{
		PrimaryIdentifier:    service.PrimaryIdentifier,
		ServiceName:          service.ServiceName,
		OperatorRef:          service.OperatorRef,
		BrandColour:          service.BrandColour,
		SecondaryBrandColour: service.SecondaryBrandColour,
		BrandIcon:            service.BrandIcon,
		BrandDisplayMode:     service.BrandDisplayMode,
		TransportType:        service.TransportType,
	}
}

func storedOperatorFromCTDF(operator *ctdf.Operator) *storedOperator {
	if operator == nil {
		return nil
	}

	return &storedOperator{
		PrimaryIdentifier: operator.PrimaryIdentifier,
		PrimaryName:       operator.PrimaryName,
		TransportType:     operator.TransportType,
	}
}

func storedRealtimeStopsFromCTDF(stops map[string]*ctdf.RealtimeJourneyStops) map[string]*storedRealtimeStop {
	if len(stops) == 0 {
		return nil
	}

	storedStops := make(map[string]*storedRealtimeStop, len(stops))
	for key, stop := range stops {
		if stop == nil {
			continue
		}

		value := storedStopFromCTDF(stop)
		storedStops[key] = &value
	}
	return storedStops
}

func storedStopFromCTDF(stop *ctdf.RealtimeJourneyStops) storedRealtimeStop {
	storedStop := storedRealtimeStop{
		StopRef:          stop.StopRef,
		JourneyStopIndex: stop.JourneyStopIndex,
		Occupancy:        stop.Occupancy,
		Platform:         stop.Platform,
		ArrivalTime:      stop.ArrivalTime,
		DepartureTime:    stop.DepartureTime,
		TimeType:         stop.TimeType,
		Cancelled:        stop.Cancelled,
	}
	if stop.Occupancy != nil {
		storedStop.OccupancyObservedAt = stop.Occupancy.ObservedAt
		storedStop.OccupancyDataSourceID = stop.Occupancy.DataSourceID
		storedStop.OccupancyVehicleID = stop.Occupancy.VehicleID
	}
	return storedStop
}

func (stored *storedRealtimeJourney) toCTDF(ctx context.Context, hydrateJourney bool) *ctdf.RealtimeJourney {
	if stored == nil {
		return nil
	}

	realtimeJourney := &ctdf.RealtimeJourney{
		PrimaryIdentifier:                   stored.PrimaryIdentifier,
		OtherIdentifiers:                    stored.OtherIdentifiers,
		ActivelyTracked:                     stored.ActivelyTracked,
		Journey:                             stored.Journey.toCTDF(),
		Service:                             stored.Service.toCTDF(),
		JourneyRunDate:                      ctdf.DateOf(stored.JourneyRunDate),
		SourceTripID:                        stored.SourceTripID,
		CreationDateTime:                    stored.CreationDateTime,
		ModificationDateTime:                stored.ModificationDateTime,
		TimeoutDurationMinutes:              stored.TimeoutDurationMinutes,
		DataSource:                          stored.DataSource,
		VehicleLocationDescription:          stored.VehicleLocationDesc,
		VehicleBearing:                      stored.VehicleBearing,
		DepartedStopRef:                     stored.DepartedStopRef,
		NextStopRef:                         stored.NextStopRef,
		NextStopIndex:                       stored.NextStopIndex,
		Stops:                               stored.realtimeStops(),
		DarwinFormationLoadingObservedAt:    stored.DarwinFormationLoadingObservedAt,
		DarwinFormationLoadingLocationByFID: stored.DarwinFormationLoadingLocationByFID,
		DarwinFormationLoadingSummaryFID:    stored.DarwinFormationLoadingSummaryFID,
		DarwinFormationLoadingClearPending:  stored.DarwinFormationLoadingClearPending,
		Offset:                              stored.Offset,
		Reliability:                         stored.Reliability,
		VehicleRef:                          stored.VehicleRef,
		VehicleRefs:                         stored.VehicleRefs,
		VehicleRefObservedAt:                withoutDirectionalCancellationMetadata(stored.VehicleRefObservedAt),
		VehicleRegistration:                 stored.VehicleRegistration,
		Cancelled:                           stored.Cancelled,
		SuppressFromDepartures:              stored.SuppressFromDepartures,
		SuppressFromDepartureDates:          stored.SuppressFromDepartureDates,
		ReplacedByJourneyRef:                stored.ReplacedByJourneyRef,
	}

	if stored.VehicleLocation != nil {
		realtimeJourney.VehicleLocation = *stored.VehicleLocation
	}
	if stored.Occupancy != nil {
		realtimeJourney.Occupancy = *stored.Occupancy
		realtimeJourney.Occupancy.ObservedAt = stored.OccupancyObservedAt
		realtimeJourney.Occupancy.DataSourceID = stored.OccupancyDataSourceID
		realtimeJourney.Occupancy.VehicleID = stored.OccupancyVehicleID
	}
	if stored.DetailedRail != nil {
		realtimeJourney.DetailedRailInformation = *stored.DetailedRail
	}
	if stored.DetailedBus != nil {
		realtimeJourney.DetailedMotorvehicleInformation = *stored.DetailedBus
	}
	if realtimeJourney.Journey != nil && realtimeJourney.Journey.Service == nil {
		realtimeJourney.Journey.Service = realtimeJourney.Service
	}
	if hydrateJourney {
		LoadStaticJourney(ctx, realtimeJourney)
	}

	return realtimeJourney
}

func (stored *storedJourney) toCTDF() *ctdf.Journey {
	if stored == nil {
		return nil
	}

	calls := stored.calls()
	journey := &ctdf.Journey{
		PrimaryIdentifier:    stored.PrimaryIdentifier,
		ServiceRef:           stored.ServiceRef,
		Service:              stored.Service.toCTDF(),
		OperatorRef:          stored.OperatorRef,
		Operator:             stored.Operator.toCTDF(),
		DepartureTimezone:    stored.DepartureTimezone,
		TrackRef:             stored.TrackRef,
		DestinationDisplay:   stored.DestinationDisplay,
		ReplacesJourneyRefs:  stored.ReplacesJourneyRefs,
		ScheduleAmendmentRef: stored.ScheduleAmendmentRef,
		Calls:                calls,
	}
	if len(calls) > 0 {
		journey.DepartureTime = calls[0].Departure
		// Compact schedules retain the GTFS stop sequence flag on every
		// call, including a valid sequence of zero, but omit the source.
		if calls[0].HasGTFSStopSequence {
			journey.DataSource = &ctdf.DataSourceReference{OriginalFormat: "gtfs-schedule"}
		}
	}
	return journey
}

func (stored *storedJourney) calls() []ctdf.JourneyCall {
	if len(stored.Calls) == 0 {
		return nil
	}
	calls := make([]ctdf.JourneyCall, len(stored.Calls))
	for index, item := range stored.Calls {
		call := &calls[index]
		call.StopRef = item.StopRef
		call.FormationID = item.FormationID
		call.GTFSStopSequence = item.GTFSStopSequence
		call.HasGTFSStopSequence = item.HasGTFSStopSequence
		if item.Arrival != nil {
			call.Arrival = *item.Arrival
		}
		if item.Departure != nil {
			call.Departure = *item.Departure
		}
		call.Platform = item.Platform
		call.Activity = item.Activity
		call.Start, call.End = item.Start, item.End
		if item.Distance != 0 || item.DestinationDisplay != "" || item.TrackRef != "" || len(item.PassingPath) != 0 {
			call.Outgoing = &ctdf.JourneyLeg{
				Distance: item.Distance, DestinationDisplay: item.DestinationDisplay,
				TrackRef: item.TrackRef, PassingPath: item.PassingPath,
			}
		}
	}
	return calls
}

func (stored *storedService) toCTDF() *ctdf.Service {
	if stored == nil {
		return nil
	}

	return &ctdf.Service{
		PrimaryIdentifier:    stored.PrimaryIdentifier,
		ServiceName:          stored.ServiceName,
		OperatorRef:          stored.OperatorRef,
		BrandColour:          stored.BrandColour,
		SecondaryBrandColour: stored.SecondaryBrandColour,
		BrandIcon:            stored.BrandIcon,
		BrandDisplayMode:     stored.BrandDisplayMode,
		TransportType:        stored.TransportType,
	}
}

func (stored *storedOperator) toCTDF() *ctdf.Operator {
	if stored == nil {
		return nil
	}

	return &ctdf.Operator{
		PrimaryIdentifier: stored.PrimaryIdentifier,
		PrimaryName:       stored.PrimaryName,
		TransportType:     stored.TransportType,
	}
}

// Preserve the existing fixed-shape details MessagePack tuple. The optional
// internal timestamp map also carries exact per-call persisted side markers;
// they are unpacked into typed fields and never returned as provider metadata.
const storedArrivalCancelledPrefix = "\x00stop-arrival-cancelled:"
const storedDepartureCancelledPrefix = "\x00stop-departure-cancelled:"

func withDirectionalCancellationMetadata(realtime *ctdf.RealtimeJourney) map[string]time.Time {
	observed := realtime.VehicleRefObservedAt
	cloned := false
	for key, stop := range realtime.Stops {
		if stop == nil || (!stop.ArrivalCancelled && !stop.DepartureCancelled) {
			continue
		}
		if !cloned {
			observed = maps.Clone(observed)
			if observed == nil {
				observed = make(map[string]time.Time)
			}
			cloned = true
		}
		// Presence records the side state; the stored value is the snapshot
		// revision. It is not used as a timing freshness input.
		if stop.ArrivalCancelled {
			observed[storedArrivalCancelledPrefix+key] = realtime.ModificationDateTime
		}
		if stop.DepartureCancelled {
			observed[storedDepartureCancelledPrefix+key] = realtime.ModificationDateTime
		}
	}
	return observed
}

func withoutDirectionalCancellationMetadata(observed map[string]time.Time) map[string]time.Time {
	clean := observed
	cloned := false
	for key := range observed {
		if !strings.HasPrefix(key, storedArrivalCancelledPrefix) && !strings.HasPrefix(key, storedDepartureCancelledPrefix) {
			continue
		}
		if !cloned {
			clean = maps.Clone(observed)
			cloned = true
		}
		delete(clean, key)
	}
	return clean
}

func (stored *storedRealtimeJourney) realtimeStops() map[string]*ctdf.RealtimeJourneyStops {
	if len(stored.Stops) == 0 {
		return map[string]*ctdf.RealtimeJourneyStops{}
	}

	stops := make(map[string]*ctdf.RealtimeJourneyStops, len(stored.Stops))
	values := make([]ctdf.RealtimeJourneyStops, len(stored.Stops))
	for key, stop := range stored.Stops {
		if stop == nil {
			continue
		}

		value := &values[len(stops)]
		stops[key] = value
		*value = ctdf.RealtimeJourneyStops{
			StopRef:          stop.StopRef,
			JourneyStopIndex: stop.JourneyStopIndex,
			Occupancy:        stop.Occupancy,
			Platform:         stop.Platform,
			ArrivalTime:      stop.ArrivalTime,
			DepartureTime:    stop.DepartureTime,
			TimeType:         stop.TimeType,
			Cancelled:        stop.Cancelled,
		}
		if value.Occupancy != nil {
			value.Occupancy.ObservedAt = stop.OccupancyObservedAt
			value.Occupancy.DataSourceID = stop.OccupancyDataSourceID
			value.Occupancy.VehicleID = stop.OccupancyVehicleID
		}
	}

	// Read the sparse cancellation markers without constructing two lookup
	// keys for every stop in every snapshot.
	for marker := range stored.VehicleRefObservedAt {
		if key, ok := strings.CutPrefix(marker, storedArrivalCancelledPrefix); ok {
			if stop := stops[key]; stop != nil {
				stop.ArrivalCancelled = true
			}
		} else if key, ok := strings.CutPrefix(marker, storedDepartureCancelledPrefix); ok {
			if stop := stops[key]; stop != nil {
				stop.DepartureCancelled = true
			}
		}
	}
	return stops
}

func LoadStaticJourney(ctx context.Context, realtimeJourney *ctdf.RealtimeJourney) {
	if realtimeJourney == nil || realtimeJourney.Journey == nil {
		return
	}
	if realtimeJourney.Journey.PrimaryIdentifier == "" || realtimeJourney.Journey.PrimaryIdentifier == realtimeJourney.PrimaryIdentifier {
		return
	}

	var journey ctdf.Journey
	err := database.GetCollection("journeys").FindOne(ctx, bson.M{"primaryidentifier": realtimeJourney.Journey.PrimaryIdentifier}).Decode(&journey)
	if err != nil {
		return
	}

	realtimeJourney.Journey = &journey
	if realtimeJourney.Service != nil {
		realtimeJourney.Journey.Service = realtimeJourney.Service
	}
}

func decodeStoredRealtimeJourney(ctx context.Context, data []byte, hydrateJourney bool) (*ctdf.RealtimeJourney, error) {
	if isMsgpDetails(data) {
		stored, rawTimetable, err := decodeMsgpDetails(data)
		if err != nil {
			return nil, err
		}
		if err := readSnapshotTimetable(stored, rawTimetable); err != nil {
			return nil, err
		}
		return stored.toCTDF(ctx, hydrateJourney), nil
	}

	var stored storedRealtimeJourney
	if err := json.Unmarshal(data, &stored); err == nil && stored.PrimaryIdentifier != "" {
		return stored.toCTDF(ctx, hydrateJourney), nil
	}

	var realtimeJourney ctdf.RealtimeJourney
	if err := json.Unmarshal(data, &realtimeJourney); err != nil {
		return nil, err
	}
	if hydrateJourney {
		LoadStaticJourney(ctx, &realtimeJourney)
	}

	return &realtimeJourney, nil
}

func hasOccupancy(occupancy ctdf.RealtimeJourneyOccupancy) bool {
	return occupancy.OccupancyAvailable ||
		occupancy.ActualValues ||
		occupancy.WheelchairInformation ||
		occupancy.SeatedInformation ||
		occupancy.TotalPercentageOccupancy != 0 ||
		occupancy.Capacity != 0 ||
		occupancy.SeatedCapacity != 0 ||
		occupancy.WheelchairCapacity != 0 ||
		occupancy.Occupancy != 0 ||
		occupancy.SeatedOccupancy != 0 ||
		occupancy.WheelchairOccupancy != 0
}

func realtimeJourneyIdentifierFromDetailsKey(key string) string {
	return strings.TrimPrefix(key, realtimeJourneyDetailsKey(""))
}
