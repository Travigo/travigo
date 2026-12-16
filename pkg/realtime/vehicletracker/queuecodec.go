package vehicletracker

import (
	"bytes"
	"fmt"
	"github.com/travigo/travigo/pkg/ctdf"
	wire "github.com/travigo/travigo/pkg/realtime/vehicletracker/internal/queuewire"
	"math"
	"strings"
	"time"
	"unicode/utf8"
)

type queuePacker struct{ invalid bool }

func (p *queuePacker) clock(t time.Time) wire.WireTime {
	_, offset := t.Zone()
	if t.Year() < 0 || t.Year() > 9999 || offset <= -86400 || offset >= 86400 {
		p.invalid = true
	}
	// JSON stores zone offsets at minute precision, but the local clock is unchanged.
	truncated := offset / 60 * 60
	if offset != truncated {
		t = t.Add(time.Duration(offset-truncated) * time.Second)
	}
	return wire.WireTime{At: t, Offset: truncated}
}
func unpackTime(t wire.WireTime) time.Time {
	if t.Offset == 0 {
		return t.At.UTC()
	}
	return t.At.In(time.FixedZone("", t.Offset))
}
func (p *queuePacker) text(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		b.WriteRune(r)
	}
	return b.String()
}
func (p *queuePacker) strings(m map[string]string) map[string]string {
	for k, v := range m {
		if !utf8.ValidString(k) || !utf8.ValidString(v) {
			out := make(map[string]string, len(m))
			for key, value := range m {
				k := p.text(key)
				if _, exists := out[k]; exists {
					p.invalid = true
				}
				out[k] = p.text(value)
			}
			return out
		}
	}
	return m
}
func (p *queuePacker) number(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		p.invalid = true
	}
	return v
}
func (p *queuePacker) coordinates(values []float64) []float64 {
	for _, v := range values {
		p.number(v)
	}
	return values
}

const realtimeQueueHeader = "TVRT\x01"
const maxRealtimeQueueBytes = 16 << 20

func EncodeRealtimeQueueEvent(e *VehicleUpdateEvent) ([]byte, error) {
	if e == nil {
		return nil, fmt.Errorf("nil realtime queue event")
	}
	var p queuePacker
	d := p.packVehicleUpdateEvent(*e)
	if p.invalid {
		return nil, fmt.Errorf("invalid realtime queue event")
	}
	b := make([]byte, len(realtimeQueueHeader), min(maxRealtimeQueueBytes, len(realtimeQueueHeader)+d.Msgsize()))
	copy(b, realtimeQueueHeader)
	b, err := d.MarshalMsg(b)
	if err == nil && len(b) > maxRealtimeQueueBytes {
		return nil, fmt.Errorf("realtime queue event too large")
	}
	return b, err
}
func DecodeRealtimeQueueEvent(b []byte) (*VehicleUpdateEvent, error) {
	if len(b) > maxRealtimeQueueBytes {
		return nil, fmt.Errorf("realtime queue event too large")
	}
	if !bytes.HasPrefix(b, []byte(realtimeQueueHeader)) {
		return nil, fmt.Errorf("unrecognized realtime queue event version")
	}
	var d wire.VehicleUpdateEvent
	rest, err := d.UnmarshalMsg(b[len(realtimeQueueHeader):])
	if err != nil {
		return nil, err
	}
	if len(rest) != 0 {
		return nil, fmt.Errorf("trailing realtime queue event bytes")
	}
	out := unpackVehicleUpdateEvent(d)
	return &out, nil
}
func (p *queuePacker) packVehicleUpdateEvent(v VehicleUpdateEvent) wire.VehicleUpdateEvent {
	var o wire.VehicleUpdateEvent
	o.LocalID = p.text(v.LocalID)
	o.MessageType = p.text(string(v.MessageType))
	o.SourceType = p.text(v.SourceType)
	if v.VehicleLocationUpdate != nil {
		z := p.packVehicleLocationUpdate(*v.VehicleLocationUpdate)
		o.VehicleLocationUpdate = &z
	}
	if v.ServiceAlertUpdate != nil {
		z := p.packServiceAlertUpdate(*v.ServiceAlertUpdate)
		o.ServiceAlertUpdate = &z
	}
	if v.DataSource != nil {
		z := p.packDataSourceReference(*v.DataSource)
		o.DataSource = &z
	}
	o.RecordedAt = p.clock(v.RecordedAt)
	o.SubmittedAt = p.clock(v.SubmittedAt)
	return o
}
func unpackVehicleUpdateEvent(v wire.VehicleUpdateEvent) VehicleUpdateEvent {
	var o VehicleUpdateEvent
	o.LocalID = v.LocalID
	o.MessageType = VehicleUpdateEventType(v.MessageType)
	o.SourceType = v.SourceType
	if v.VehicleLocationUpdate != nil {
		z := unpackVehicleLocationUpdate(*v.VehicleLocationUpdate)
		o.VehicleLocationUpdate = &z
	}
	if v.ServiceAlertUpdate != nil {
		z := unpackServiceAlertUpdate(*v.ServiceAlertUpdate)
		o.ServiceAlertUpdate = &z
	}
	if v.DataSource != nil {
		z := unpackDataSourceReference(*v.DataSource)
		o.DataSource = &z
	}
	o.RecordedAt = unpackTime(v.RecordedAt)
	o.SubmittedAt = unpackTime(v.SubmittedAt)
	return o
}
func (p *queuePacker) packVehicleLocationUpdate(v VehicleLocationUpdate) wire.VehicleLocationUpdate {
	var o wire.VehicleLocationUpdate
	o.Location = p.packLocation(v.Location)
	o.Bearing = p.number(v.Bearing)
	o.Timeframe = p.text(v.Timeframe)
	o.IdentifyingInformationSet = v.IdentifyingInformation != nil
	o.IdentifyingInformation = p.strings(v.IdentifyingInformation)
	o.TripDelaySeconds = v.TripDelaySeconds
	if v.PositionRecordedAt != nil {
		z := p.clock(*v.PositionRecordedAt)
		o.PositionRecordedAt = &z
	}
	if v.AtStop != nil {
		z := p.packVehicleLocationEventStopUpdate(*v.AtStop)
		o.AtStop = &z
	}
	o.StopUpdatesSet = v.StopUpdates != nil
	if o.StopUpdatesSet {
		o.StopUpdates = make([]wire.VehicleLocationEventStopUpdate, len(v.StopUpdates))
		for i, z := range v.StopUpdates {
			o.StopUpdates[i] = p.packVehicleLocationEventStopUpdate(z)
		}
	}
	o.ActualStopUpdatesSet = v.ActualStopUpdates != nil
	if o.ActualStopUpdatesSet {
		o.ActualStopUpdates = make([]wire.VehicleLocationEventActualStopUpdate, len(v.ActualStopUpdates))
		for i, z := range v.ActualStopUpdates {
			o.ActualStopUpdates[i] = p.packVehicleLocationEventActualStopUpdate(z)
		}
	}
	o.Occupancy = p.packRealtimeJourneyOccupancy(v.Occupancy)
	if v.DetailedRailInformation != nil {
		z := p.packJourneyDetailedRail(*v.DetailedRailInformation)
		o.DetailedRailInformation = &z
	}
	o.ClearVehicleOccupancy = v.ClearVehicleOccupancy
	o.ClearRailCarriageOccupancy = v.ClearRailCarriageOccupancy
	o.VehicleIdentifier = p.text(v.VehicleIdentifier)
	o.VehicleDataProvider = p.text(v.VehicleDataProvider)
	o.VehicleRegistration = p.text(v.VehicleRegistration)
	return o
}
func unpackVehicleLocationUpdate(v wire.VehicleLocationUpdate) VehicleLocationUpdate {
	var o VehicleLocationUpdate
	o.Location = unpackLocation(v.Location)
	o.Bearing = v.Bearing
	o.Timeframe = v.Timeframe
	if v.IdentifyingInformationSet {
		o.IdentifyingInformation = v.IdentifyingInformation
		if o.IdentifyingInformation == nil {
			o.IdentifyingInformation = make(map[string]string, 0)
		}
	}
	o.TripDelaySeconds = v.TripDelaySeconds
	if v.PositionRecordedAt != nil {
		z := unpackTime(*v.PositionRecordedAt)
		o.PositionRecordedAt = &z
	}
	if v.AtStop != nil {
		z := unpackVehicleLocationEventStopUpdate(*v.AtStop)
		o.AtStop = &z
	}
	if v.StopUpdatesSet {
		o.StopUpdates = make([]VehicleLocationEventStopUpdate, len(v.StopUpdates))
		for i, z := range v.StopUpdates {
			o.StopUpdates[i] = unpackVehicleLocationEventStopUpdate(z)
		}
	}
	if v.ActualStopUpdatesSet {
		o.ActualStopUpdates = make([]VehicleLocationEventActualStopUpdate, len(v.ActualStopUpdates))
		for i, z := range v.ActualStopUpdates {
			o.ActualStopUpdates[i] = unpackVehicleLocationEventActualStopUpdate(z)
		}
	}
	o.Occupancy = unpackRealtimeJourneyOccupancy(v.Occupancy)
	if v.DetailedRailInformation != nil {
		z := unpackJourneyDetailedRail(*v.DetailedRailInformation)
		o.DetailedRailInformation = &z
	}
	o.ClearVehicleOccupancy = v.ClearVehicleOccupancy
	o.ClearRailCarriageOccupancy = v.ClearRailCarriageOccupancy
	o.VehicleIdentifier = v.VehicleIdentifier
	o.VehicleDataProvider = v.VehicleDataProvider
	o.VehicleRegistration = v.VehicleRegistration
	return o
}
func (p *queuePacker) packVehicleLocationEventStopUpdate(v VehicleLocationEventStopUpdate) wire.VehicleLocationEventStopUpdate {
	var o wire.VehicleLocationEventStopUpdate
	o.StopID = p.text(v.StopID)
	o.JourneyStopIndex = v.JourneyStopIndex
	o.HasJourneyStopIndex = v.HasJourneyStopIndex
	o.StopSequence = v.StopSequence
	o.HasStopSequence = v.HasStopSequence
	if v.Occupancy != nil {
		z := p.packRealtimeJourneyStopOccupancy(*v.Occupancy)
		o.Occupancy = &z
	}
	o.ClearOccupancy = v.ClearOccupancy
	o.ClearOccupancyTiming = p.text(v.ClearOccupancyTiming)
	o.ClearBoardingRestriction = v.ClearBoardingRestriction
	o.ArrivalTime = p.clock(v.ArrivalTime)
	o.DepartureTime = p.clock(v.DepartureTime)
	o.ExcludeForecast = v.ExcludeForecast
	o.ArrivalOffset = v.ArrivalOffset
	o.DepartureOffset = v.DepartureOffset
	o.HasArrivalOffset = v.HasArrivalOffset
	o.HasDepartureOffset = v.HasDepartureOffset
	return o
}
func unpackVehicleLocationEventStopUpdate(v wire.VehicleLocationEventStopUpdate) VehicleLocationEventStopUpdate {
	var o VehicleLocationEventStopUpdate
	o.StopID = v.StopID
	o.JourneyStopIndex = v.JourneyStopIndex
	o.HasJourneyStopIndex = v.HasJourneyStopIndex
	o.StopSequence = v.StopSequence
	o.HasStopSequence = v.HasStopSequence
	if v.Occupancy != nil {
		z := unpackRealtimeJourneyStopOccupancy(*v.Occupancy)
		o.Occupancy = &z
	}
	o.ClearOccupancy = v.ClearOccupancy
	o.ClearOccupancyTiming = v.ClearOccupancyTiming
	o.ClearBoardingRestriction = v.ClearBoardingRestriction
	o.ArrivalTime = unpackTime(v.ArrivalTime)
	o.DepartureTime = unpackTime(v.DepartureTime)
	o.ExcludeForecast = v.ExcludeForecast
	o.ArrivalOffset = v.ArrivalOffset
	o.DepartureOffset = v.DepartureOffset
	o.HasArrivalOffset = v.HasArrivalOffset
	o.HasDepartureOffset = v.HasDepartureOffset
	return o
}
func (p *queuePacker) packVehicleLocationEventActualStopUpdate(v VehicleLocationEventActualStopUpdate) wire.VehicleLocationEventActualStopUpdate {
	var o wire.VehicleLocationEventActualStopUpdate
	o.StopID = p.text(v.StopID)
	o.ArrivalTime = p.clock(v.ArrivalTime)
	o.DepartureTime = p.clock(v.DepartureTime)
	o.Order = v.Order
	o.HasOrder = v.HasOrder
	o.SourceRevision = p.text(v.SourceRevision)
	o.RevisionAt = p.clock(v.RevisionAt)
	return o
}
func unpackVehicleLocationEventActualStopUpdate(v wire.VehicleLocationEventActualStopUpdate) VehicleLocationEventActualStopUpdate {
	var o VehicleLocationEventActualStopUpdate
	o.StopID = v.StopID
	o.ArrivalTime = unpackTime(v.ArrivalTime)
	o.DepartureTime = unpackTime(v.DepartureTime)
	o.Order = v.Order
	o.HasOrder = v.HasOrder
	o.SourceRevision = v.SourceRevision
	o.RevisionAt = unpackTime(v.RevisionAt)
	return o
}
func (p *queuePacker) packServiceAlertUpdate(v ServiceAlertUpdate) wire.ServiceAlertUpdate {
	var o wire.ServiceAlertUpdate
	o.Type = p.text(string(v.Type))
	o.Title = p.text(v.Title)
	o.Description = p.text(v.Description)
	o.ValidFrom = p.clock(v.ValidFrom)
	o.ValidUntil = p.clock(v.ValidUntil)
	o.IdentifyingInformationSet = v.IdentifyingInformation != nil
	if o.IdentifyingInformationSet {
		o.IdentifyingInformation = make([]map[string]string, len(v.IdentifyingInformation))
		o.IdentifyingInformationNilMaps = make([]bool, len(v.IdentifyingInformation))
		for i, z := range v.IdentifyingInformation {
			o.IdentifyingInformation[i] = p.strings(z)
			o.IdentifyingInformationNilMaps[i] = z == nil
		}
	}
	return o
}
func unpackServiceAlertUpdate(v wire.ServiceAlertUpdate) ServiceAlertUpdate {
	var o ServiceAlertUpdate
	o.Type = ctdf.ServiceAlertType(v.Type)
	o.Title = v.Title
	o.Description = v.Description
	o.ValidFrom = unpackTime(v.ValidFrom)
	o.ValidUntil = unpackTime(v.ValidUntil)
	if v.IdentifyingInformationSet {
		o.IdentifyingInformation = make([]map[string]string, len(v.IdentifyingInformation))
		for i, z := range v.IdentifyingInformation {
			if i >= len(v.IdentifyingInformationNilMaps) || !v.IdentifyingInformationNilMaps[i] {
				if z == nil {
					z = make(map[string]string)
				}
				o.IdentifyingInformation[i] = z
			}
		}
	}
	return o
}
func (p *queuePacker) packDataSourceReference(v ctdf.DataSourceReference) wire.DataSourceReference {
	var o wire.DataSourceReference
	o.OriginalFormat = p.text(v.OriginalFormat)
	o.ProviderName = p.text(v.ProviderName)
	o.ProviderID = p.text(v.ProviderID)
	o.DatasetID = p.text(v.DatasetID)
	o.Timestamp = p.text(v.Timestamp)
	return o
}
func unpackDataSourceReference(v wire.DataSourceReference) ctdf.DataSourceReference {
	var o ctdf.DataSourceReference
	o.OriginalFormat = v.OriginalFormat
	o.ProviderName = v.ProviderName
	o.ProviderID = v.ProviderID
	o.DatasetID = v.DatasetID
	o.Timestamp = v.Timestamp
	return o
}
func (p *queuePacker) packLocation(v ctdf.Location) wire.Location {
	var o wire.Location
	o.Type = p.text(v.Type)
	o.CoordinatesSet = v.Coordinates != nil
	o.Coordinates = p.coordinates(v.Coordinates)
	return o
}
func unpackLocation(v wire.Location) ctdf.Location {
	var o ctdf.Location
	o.Type = v.Type
	if v.CoordinatesSet {
		o.Coordinates = v.Coordinates
		if o.Coordinates == nil {
			o.Coordinates = make([]float64, 0)
		}
	}
	return o
}
func (p *queuePacker) packRealtimeJourneyOccupancy(v ctdf.RealtimeJourneyOccupancy) wire.RealtimeJourneyOccupancy {
	var o wire.RealtimeJourneyOccupancy
	o.OccupancyAvailable = v.OccupancyAvailable
	o.ActualValues = v.ActualValues
	o.WheelchairInformation = v.WheelchairInformation
	o.SeatedInformation = v.SeatedInformation
	o.TotalPercentageOccupancy = v.TotalPercentageOccupancy
	o.Capacity = v.Capacity
	o.SeatedCapacity = v.SeatedCapacity
	o.WheelchairCapacity = v.WheelchairCapacity
	o.Occupancy = v.Occupancy
	o.SeatedOccupancy = v.SeatedOccupancy
	o.WheelchairOccupancy = v.WheelchairOccupancy
	return o
}
func unpackRealtimeJourneyOccupancy(v wire.RealtimeJourneyOccupancy) ctdf.RealtimeJourneyOccupancy {
	var o ctdf.RealtimeJourneyOccupancy
	o.OccupancyAvailable = v.OccupancyAvailable
	o.ActualValues = v.ActualValues
	o.WheelchairInformation = v.WheelchairInformation
	o.SeatedInformation = v.SeatedInformation
	o.TotalPercentageOccupancy = v.TotalPercentageOccupancy
	o.Capacity = v.Capacity
	o.SeatedCapacity = v.SeatedCapacity
	o.WheelchairCapacity = v.WheelchairCapacity
	o.Occupancy = v.Occupancy
	o.SeatedOccupancy = v.SeatedOccupancy
	o.WheelchairOccupancy = v.WheelchairOccupancy
	return o
}
func (p *queuePacker) packRealtimeJourneyStopOccupancy(v ctdf.RealtimeJourneyStopOccupancy) wire.RealtimeJourneyStopOccupancy {
	var o wire.RealtimeJourneyStopOccupancy
	o.Status = p.text(v.Status)
	o.Percentage = v.Percentage
	o.PercentageType = p.text(v.PercentageType)
	o.Timing = p.text(v.Timing)
	return o
}
func unpackRealtimeJourneyStopOccupancy(v wire.RealtimeJourneyStopOccupancy) ctdf.RealtimeJourneyStopOccupancy {
	var o ctdf.RealtimeJourneyStopOccupancy
	o.Status = v.Status
	o.Percentage = v.Percentage
	o.PercentageType = v.PercentageType
	o.Timing = v.Timing
	return o
}
func (p *queuePacker) packJourneyDetailedRail(v ctdf.JourneyDetailedRail) wire.JourneyDetailedRail {
	var o wire.JourneyDetailedRail
	o.TrainsSet = v.Trains != nil
	if o.TrainsSet {
		o.Trains = make([]wire.RailTrain, len(v.Trains))
		for i, z := range v.Trains {
			o.Trains[i] = p.packRailTrain(z)
		}
	}
	o.FormationsSet = v.Formations != nil
	if o.FormationsSet {
		o.Formations = make([]wire.RailTrainFormation, len(v.Formations))
		for i, z := range v.Formations {
			o.Formations[i] = p.packRailTrainFormation(z)
		}
	}
	o.SeatingSet = v.Seating != nil
	if o.SeatingSet {
		o.Seating = make([]string, len(v.Seating))
		for i, z := range v.Seating {
			o.Seating[i] = p.text(string(z))
		}
	}
	o.SleeperAvailable = v.SleeperAvailable
	o.SleepersSet = v.Sleepers != nil
	if o.SleepersSet {
		o.Sleepers = make([]string, len(v.Sleepers))
		for i, z := range v.Sleepers {
			o.Sleepers[i] = p.text(string(z))
		}
	}
	o.ReservationRequired = v.ReservationRequired
	o.ReservationBikeRequired = v.ReservationBikeRequired
	o.ReservationRecommended = v.ReservationRecommended
	o.CateringAvailable = v.CateringAvailable
	o.CateringDescription = p.text(v.CateringDescription)
	o.ReplacementBus = v.ReplacementBus
	return o
}
func unpackJourneyDetailedRail(v wire.JourneyDetailedRail) ctdf.JourneyDetailedRail {
	var o ctdf.JourneyDetailedRail
	if v.TrainsSet {
		o.Trains = make([]ctdf.RailTrain, len(v.Trains))
		for i, z := range v.Trains {
			o.Trains[i] = unpackRailTrain(z)
		}
	}
	if v.FormationsSet {
		o.Formations = make([]ctdf.RailTrainFormation, len(v.Formations))
		for i, z := range v.Formations {
			o.Formations[i] = unpackRailTrainFormation(z)
		}
	}
	if v.SeatingSet {
		o.Seating = make([]ctdf.JourneyDetailedRailSeating, len(v.Seating))
		for i, z := range v.Seating {
			o.Seating[i] = ctdf.JourneyDetailedRailSeating(z)
		}
	}
	o.SleeperAvailable = v.SleeperAvailable
	if v.SleepersSet {
		o.Sleepers = make([]ctdf.JourneyDetailedRailSeating, len(v.Sleepers))
		for i, z := range v.Sleepers {
			o.Sleepers[i] = ctdf.JourneyDetailedRailSeating(z)
		}
	}
	o.ReservationRequired = v.ReservationRequired
	o.ReservationBikeRequired = v.ReservationBikeRequired
	o.ReservationRecommended = v.ReservationRecommended
	o.CateringAvailable = v.CateringAvailable
	o.CateringDescription = v.CateringDescription
	o.ReplacementBus = v.ReplacementBus
	return o
}
func (p *queuePacker) packRailTrain(v ctdf.RailTrain) wire.RailTrain {
	var o wire.RailTrain
	o.ID = p.text(v.ID)
	o.Position = v.Position
	o.AllocationSequence = v.AllocationSequence
	o.ValidFrom = p.text(v.ValidFrom)
	o.ValidUntil = p.text(v.ValidUntil)
	o.ValidFromStopRef = p.text(v.ValidFromStopRef)
	o.ValidUntilStopRef = p.text(v.ValidUntilStopRef)
	o.AllocationWindowsSet = v.AllocationWindows != nil
	if o.AllocationWindowsSet {
		o.AllocationWindows = make([]wire.RailTrainAllocationWindow, len(v.AllocationWindows))
		for i, z := range v.AllocationWindows {
			o.AllocationWindows[i] = p.packRailTrainAllocationWindow(z)
		}
	}
	o.Reversed = v.Reversed
	o.VehicleType = p.text(v.VehicleType)
	o.VehicleTypeName = p.text(v.VehicleTypeName)
	o.PowerType = p.text(v.PowerType)
	o.FleetID = p.text(v.FleetID)
	o.TrainLength = v.TrainLength
	o.CarriagesSet = v.Carriages != nil
	if o.CarriagesSet {
		o.Carriages = make([]wire.RailCarriage, len(v.Carriages))
		for i, z := range v.Carriages {
			o.Carriages[i] = p.packRailCarriage(z)
		}
	}
	o.SpeedKMH = v.SpeedKMH
	o.AirConditioning = v.AirConditioning
	o.WiFi = v.WiFi
	o.Toilets = v.Toilets
	o.PowerPlugs = v.PowerPlugs
	o.USBPlugs = v.USBPlugs
	o.DisabledAccess = v.DisabledAccess
	o.BicycleSpaces = v.BicycleSpaces
	if v.Accessibility != nil {
		z := p.packAccessibilityProfile(*v.Accessibility)
		o.Accessibility = &z
	}
	return o
}
func unpackRailTrain(v wire.RailTrain) ctdf.RailTrain {
	var o ctdf.RailTrain
	o.ID = v.ID
	o.Position = v.Position
	o.AllocationSequence = v.AllocationSequence
	o.ValidFrom = v.ValidFrom
	o.ValidUntil = v.ValidUntil
	o.ValidFromStopRef = v.ValidFromStopRef
	o.ValidUntilStopRef = v.ValidUntilStopRef
	if v.AllocationWindowsSet {
		o.AllocationWindows = make([]ctdf.RailTrainAllocationWindow, len(v.AllocationWindows))
		for i, z := range v.AllocationWindows {
			o.AllocationWindows[i] = unpackRailTrainAllocationWindow(z)
		}
	}
	o.Reversed = v.Reversed
	o.VehicleType = v.VehicleType
	o.VehicleTypeName = v.VehicleTypeName
	o.PowerType = v.PowerType
	o.FleetID = v.FleetID
	o.TrainLength = v.TrainLength
	if v.CarriagesSet {
		o.Carriages = make([]ctdf.RailCarriage, len(v.Carriages))
		for i, z := range v.Carriages {
			o.Carriages[i] = unpackRailCarriage(z)
		}
	}
	o.SpeedKMH = v.SpeedKMH
	o.AirConditioning = v.AirConditioning
	o.WiFi = v.WiFi
	o.Toilets = v.Toilets
	o.PowerPlugs = v.PowerPlugs
	o.USBPlugs = v.USBPlugs
	o.DisabledAccess = v.DisabledAccess
	o.BicycleSpaces = v.BicycleSpaces
	if v.Accessibility != nil {
		z := unpackAccessibilityProfile(*v.Accessibility)
		o.Accessibility = &z
	}
	return o
}
func (p *queuePacker) packRailTrainAllocationWindow(v ctdf.RailTrainAllocationWindow) wire.RailTrainAllocationWindow {
	var o wire.RailTrainAllocationWindow
	o.AllocationSequence = v.AllocationSequence
	o.Position = v.Position
	o.ValidFrom = p.text(v.ValidFrom)
	o.ValidUntil = p.text(v.ValidUntil)
	o.ValidFromStopRef = p.text(v.ValidFromStopRef)
	o.ValidUntilStopRef = p.text(v.ValidUntilStopRef)
	o.Reversed = v.Reversed
	return o
}
func unpackRailTrainAllocationWindow(v wire.RailTrainAllocationWindow) ctdf.RailTrainAllocationWindow {
	var o ctdf.RailTrainAllocationWindow
	o.AllocationSequence = v.AllocationSequence
	o.Position = v.Position
	o.ValidFrom = v.ValidFrom
	o.ValidUntil = v.ValidUntil
	o.ValidFromStopRef = v.ValidFromStopRef
	o.ValidUntilStopRef = v.ValidUntilStopRef
	o.Reversed = v.Reversed
	return o
}
func (p *queuePacker) packRailTrainFormation(v ctdf.RailTrainFormation) wire.RailTrainFormation {
	var o wire.RailTrainFormation
	o.TrainsSet = v.Trains != nil
	if o.TrainsSet {
		o.Trains = make([]wire.RailTrain, len(v.Trains))
		for i, z := range v.Trains {
			o.Trains[i] = p.packRailTrain(z)
		}
	}
	o.AllocationWindowsSet = v.AllocationWindows != nil
	if o.AllocationWindowsSet {
		o.AllocationWindows = make([]wire.RailTrainFormationWindow, len(v.AllocationWindows))
		for i, z := range v.AllocationWindows {
			o.AllocationWindows[i] = p.packRailTrainFormationWindow(z)
		}
	}
	return o
}
func unpackRailTrainFormation(v wire.RailTrainFormation) ctdf.RailTrainFormation {
	var o ctdf.RailTrainFormation
	if v.TrainsSet {
		o.Trains = make([]ctdf.RailTrain, len(v.Trains))
		for i, z := range v.Trains {
			o.Trains[i] = unpackRailTrain(z)
		}
	}
	if v.AllocationWindowsSet {
		o.AllocationWindows = make([]ctdf.RailTrainFormationWindow, len(v.AllocationWindows))
		for i, z := range v.AllocationWindows {
			o.AllocationWindows[i] = unpackRailTrainFormationWindow(z)
		}
	}
	return o
}
func (p *queuePacker) packRailTrainFormationWindow(v ctdf.RailTrainFormationWindow) wire.RailTrainFormationWindow {
	var o wire.RailTrainFormationWindow
	o.ValidFrom = p.text(v.ValidFrom)
	o.ValidUntil = p.text(v.ValidUntil)
	o.ValidFromStopRef = p.text(v.ValidFromStopRef)
	o.ValidUntilStopRef = p.text(v.ValidUntilStopRef)
	return o
}
func unpackRailTrainFormationWindow(v wire.RailTrainFormationWindow) ctdf.RailTrainFormationWindow {
	var o ctdf.RailTrainFormationWindow
	o.ValidFrom = v.ValidFrom
	o.ValidUntil = v.ValidUntil
	o.ValidFromStopRef = v.ValidFromStopRef
	o.ValidUntilStopRef = v.ValidUntilStopRef
	return o
}
func (p *queuePacker) packRailCarriage(v ctdf.RailCarriage) wire.RailCarriage {
	var o wire.RailCarriage
	o.ID = p.text(v.ID)
	o.Label = p.text(v.Label)
	o.CarriageType = p.text(v.CarriageType)
	o.VehicleRole = p.text(string(v.VehicleRole))
	o.SeatingClassesSet = v.SeatingClasses != nil
	if o.SeatingClassesSet {
		o.SeatingClasses = make([]string, len(v.SeatingClasses))
		for i, z := range v.SeatingClasses {
			o.SeatingClasses[i] = p.text(string(z))
		}
	}
	o.ToiletsSet = v.Toilets != nil
	if o.ToiletsSet {
		o.Toilets = make([]wire.RailCarriageToilet, len(v.Toilets))
		for i, z := range v.Toilets {
			o.Toilets[i] = p.packRailCarriageToilet(z)
		}
	}
	o.CarriageID = p.text(v.CarriageID)
	o.VehicleID = p.text(v.VehicleID)
	o.VehiclePosition = v.VehiclePosition
	o.SpecificType = p.text(v.SpecificType)
	o.Livery = p.text(v.Livery)
	o.LengthMM = v.LengthMM
	o.SeatCount = v.SeatCount
	o.Occupancy = v.Occupancy
	o.OccupancyStatus = p.text(v.OccupancyStatus)
	o.OccupancyObservedAt = p.clock(v.OccupancyObservedAt)
	o.OccupancyDataSourceID = p.text(v.OccupancyDataSourceID)
	o.OccupancyVehicleID = p.text(v.OccupancyVehicleID)
	return o
}
func unpackRailCarriage(v wire.RailCarriage) ctdf.RailCarriage {
	var o ctdf.RailCarriage
	o.ID = v.ID
	o.Label = v.Label
	o.CarriageType = v.CarriageType
	o.VehicleRole = ctdf.RailCarriageVehicleRole(v.VehicleRole)
	if v.SeatingClassesSet {
		o.SeatingClasses = make([]ctdf.JourneyDetailedRailSeating, len(v.SeatingClasses))
		for i, z := range v.SeatingClasses {
			o.SeatingClasses[i] = ctdf.JourneyDetailedRailSeating(z)
		}
	}
	if v.ToiletsSet {
		o.Toilets = make([]ctdf.RailCarriageToilet, len(v.Toilets))
		for i, z := range v.Toilets {
			o.Toilets[i] = unpackRailCarriageToilet(z)
		}
	}
	o.CarriageID = v.CarriageID
	o.VehicleID = v.VehicleID
	o.VehiclePosition = v.VehiclePosition
	o.SpecificType = v.SpecificType
	o.Livery = v.Livery
	o.LengthMM = v.LengthMM
	o.SeatCount = v.SeatCount
	o.Occupancy = v.Occupancy
	o.OccupancyStatus = v.OccupancyStatus
	o.OccupancyObservedAt = unpackTime(v.OccupancyObservedAt)
	o.OccupancyDataSourceID = v.OccupancyDataSourceID
	o.OccupancyVehicleID = v.OccupancyVehicleID
	return o
}
func (p *queuePacker) packRailCarriageToilet(v ctdf.RailCarriageToilet) wire.RailCarriageToilet {
	var o wire.RailCarriageToilet
	o.Type = p.text(v.Type)
	o.Status = p.text(v.Status)
	return o
}
func unpackRailCarriageToilet(v wire.RailCarriageToilet) ctdf.RailCarriageToilet {
	var o ctdf.RailCarriageToilet
	o.Type = v.Type
	o.Status = v.Status
	return o
}
func (p *queuePacker) packAccessibilityProfile(v ctdf.AccessibilityProfile) wire.AccessibilityProfile {
	var o wire.AccessibilityProfile
	o.MobilityImpairedAccess = p.text(string(v.MobilityImpairedAccess))
	o.WheelchairAccess = p.text(string(v.WheelchairAccess))
	o.StepFreeAccess = p.text(string(v.StepFreeAccess))
	o.LiftFreeAccess = p.text(string(v.LiftFreeAccess))
	o.EscalatorFreeAccess = p.text(string(v.EscalatorFreeAccess))
	o.ServicesUsuallyAccessible = p.text(string(v.ServicesUsuallyAccessible))
	o.LowFloor = p.text(string(v.LowFloor))
	o.Ramp = p.text(string(v.Ramp))
	o.Hoist = p.text(string(v.Hoist))
	o.AssistanceAvailable = p.text(string(v.AssistanceAvailable))
	o.AssistanceAvailabilityCondition = p.text(v.AssistanceAvailabilityCondition)
	o.AssistanceRequired = p.text(v.AssistanceRequired)
	o.AssistedBoardingLocation = p.text(v.AssistedBoardingLocation)
	o.AudioInformation = p.text(string(v.AudioInformation))
	o.AudioForHearingImpaired = p.text(string(v.AudioForHearingImpaired))
	o.VisualInformation = p.text(string(v.VisualInformation))
	o.VisualForVisuallyImpaired = p.text(string(v.VisualForVisuallyImpaired))
	o.TactileGuidance = p.text(string(v.TactileGuidance))
	o.LargePrintInformation = p.text(string(v.LargePrintInformation))
	o.GuideDogsAllowed = p.text(string(v.GuideDogsAllowed))
	o.AutomaticDoors = p.text(string(v.AutomaticDoors))
	o.WheelchairAreas = v.WheelchairAreas
	o.WheelchairBookingRequired = v.WheelchairBookingRequired
	o.NumberOfSteps = v.NumberOfSteps
	o.BoardingHeight = p.text(v.BoardingHeight)
	o.PlatformGap = p.text(v.PlatformGap)
	o.AccessAreaWidth = p.text(v.AccessAreaWidth)
	o.AccessAreaHeight = p.text(v.AccessAreaHeight)
	o.WheelchairTurningCircle = p.text(v.WheelchairTurningCircle)
	o.Note = p.text(v.Note)
	o.InformationURL = p.text(v.InformationURL)
	return o
}
func unpackAccessibilityProfile(v wire.AccessibilityProfile) ctdf.AccessibilityProfile {
	var o ctdf.AccessibilityProfile
	o.MobilityImpairedAccess = ctdf.AccessibilityStatus(v.MobilityImpairedAccess)
	o.WheelchairAccess = ctdf.AccessibilityStatus(v.WheelchairAccess)
	o.StepFreeAccess = ctdf.AccessibilityStatus(v.StepFreeAccess)
	o.LiftFreeAccess = ctdf.AccessibilityStatus(v.LiftFreeAccess)
	o.EscalatorFreeAccess = ctdf.AccessibilityStatus(v.EscalatorFreeAccess)
	o.ServicesUsuallyAccessible = ctdf.AccessibilityStatus(v.ServicesUsuallyAccessible)
	o.LowFloor = ctdf.AccessibilityStatus(v.LowFloor)
	o.Ramp = ctdf.AccessibilityStatus(v.Ramp)
	o.Hoist = ctdf.AccessibilityStatus(v.Hoist)
	o.AssistanceAvailable = ctdf.AccessibilityStatus(v.AssistanceAvailable)
	o.AssistanceAvailabilityCondition = v.AssistanceAvailabilityCondition
	o.AssistanceRequired = v.AssistanceRequired
	o.AssistedBoardingLocation = v.AssistedBoardingLocation
	o.AudioInformation = ctdf.AccessibilityStatus(v.AudioInformation)
	o.AudioForHearingImpaired = ctdf.AccessibilityStatus(v.AudioForHearingImpaired)
	o.VisualInformation = ctdf.AccessibilityStatus(v.VisualInformation)
	o.VisualForVisuallyImpaired = ctdf.AccessibilityStatus(v.VisualForVisuallyImpaired)
	o.TactileGuidance = ctdf.AccessibilityStatus(v.TactileGuidance)
	o.LargePrintInformation = ctdf.AccessibilityStatus(v.LargePrintInformation)
	o.GuideDogsAllowed = ctdf.AccessibilityStatus(v.GuideDogsAllowed)
	o.AutomaticDoors = ctdf.AccessibilityStatus(v.AutomaticDoors)
	o.WheelchairAreas = v.WheelchairAreas
	o.WheelchairBookingRequired = v.WheelchairBookingRequired
	o.NumberOfSteps = v.NumberOfSteps
	o.BoardingHeight = v.BoardingHeight
	o.PlatformGap = v.PlatformGap
	o.AccessAreaWidth = v.AccessAreaWidth
	o.AccessAreaHeight = v.AccessAreaHeight
	o.WheelchairTurningCircle = v.WheelchairTurningCircle
	o.Note = v.Note
	o.InformationURL = v.InformationURL
	return o
}
