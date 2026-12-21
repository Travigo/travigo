package realtimestore

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	wire "github.com/travigo/travigo/pkg/realtime/realtimestore/internal/detailswire"
)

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

const (
	locationMessagePackFamily   = "TVLC"
	allocationMessagePackFamily = "TVRA"
	loadingMessagePackFamily    = "TVRL"
	auxVersion                  = "\x01"
)

func marshalLoading(v ctdf.JourneyDetailedRail) ([]byte, error) {
	var p queuePacker
	w := p.packJourneyDetailedRail(v)
	if p.invalid {
		return nil, fmt.Errorf("invalid timestamp or number in realtime cache value")
	}
	return appendAuxValue(loadingMessagePackFamily, nil, &w)
}

func unmarshalLoading(raw []byte, v *ctdf.JourneyDetailedRail) error {
	if !bytes.HasPrefix(raw, []byte(loadingMessagePackFamily)) {
		return json.Unmarshal(raw, v)
	}
	var w wire.JourneyDetailedRail
	if err := unmarshalAuxValue(raw, loadingMessagePackFamily, &w); err != nil {
		return err
	}
	*v = unpackJourneyDetailedRail(w)
	return nil
}

func marshalCacheLocation(v storedVehicleLocation) ([]byte, error) {
	var p queuePacker
	w := wire.CacheLocation{Location: p.packLocation(v.Location), Bearing: p.number(v.Bearing), ObservedAt: p.clock(v.ObservedAt), ObservedAtUnixMillis: v.ObservedAtUnixMillis}
	if r := v.Position; r != nil {
		w.Position = &wire.RailObservation{ObservedAt: p.clock(r.ObservedAt), Source: p.text(r.Source), Confidence: p.text(r.Confidence), SignallingArea: p.text(r.SignallingArea), BerthID: p.text(r.BerthID)}
	}
	if p.invalid {
		return nil, fmt.Errorf("invalid timestamp or number in realtime cache value")
	}
	observed := v.ObservedAt
	if observed.IsZero() && v.Position != nil {
		observed = v.Position.ObservedAt
	}
	meta := strconv.AppendInt(nil, legacyCacheObservedMillis(observed, v.ObservedAtUnixMillis), 10)
	return appendAuxValue(locationMessagePackFamily, meta, &w)
}

func unmarshalCacheLocation(raw []byte, v *storedVehicleLocation) error {
	if !bytes.HasPrefix(raw, []byte(locationMessagePackFamily)) {
		return json.Unmarshal(raw, v)
	}
	var w wire.CacheLocation
	if err := unmarshalAuxValue(raw, locationMessagePackFamily, &w); err != nil {
		return err
	}
	*v = storedVehicleLocation{Location: unpackLocation(w.Location), Bearing: w.Bearing, ObservedAt: unpackTime(w.ObservedAt), ObservedAtUnixMillis: w.ObservedAtUnixMillis}
	if r := w.Position; r != nil {
		v.Position = &RailObservation{ObservedAt: unpackTime(r.ObservedAt), Source: r.Source, Confidence: r.Confidence, SignallingArea: r.SignallingArea, BerthID: r.BerthID}
	}
	return nil
}

func marshalCacheAllocation(v storedRailAllocation) ([]byte, error) {
	var p queuePacker
	w := wire.RailAllocation{Rail: p.packJourneyDetailedRail(v.JourneyDetailedRail), Enriched: v.Enriched, ObservedAtUnixMillis: v.ObservedAtUnixMillis, ReceivedAtUnixMillis: v.ReceivedAtUnixMillis, ReceivedAtOrder: p.text(v.ReceivedAtOrder), ProviderObservedAtWatermarkUnixMillis: v.ProviderObservedAtWatermarkUnixMillis}
	observed := int64(0)
	if v.ObservedAt != nil {
		stamp := p.clock(*v.ObservedAt)
		w.ObservedAt = &stamp
		observed = legacyCacheObservedMillis(*v.ObservedAt, v.ObservedAtUnixMillis)
	} else if v.ObservedAtUnixMillis > 0 {
		observed = v.ObservedAtUnixMillis
	}
	if p.invalid {
		return nil, fmt.Errorf("invalid timestamp or number in realtime cache value")
	}
	meta := strconv.AppendInt(nil, observed, 10)
	meta = strconv.AppendInt(append(meta, ','), v.ReceivedAtUnixMillis, 10)
	meta = strconv.AppendInt(append(meta, ','), v.ProviderObservedAtWatermarkUnixMillis, 10)
	meta = append(append(meta, ','), w.ReceivedAtOrder...)
	return appendAuxValue(allocationMessagePackFamily, meta, &w)
}

func unmarshalCacheAllocation(raw []byte, v *storedRailAllocation) error {
	if !bytes.HasPrefix(raw, []byte(allocationMessagePackFamily)) {
		return json.Unmarshal(raw, v)
	}
	var w wire.RailAllocation
	if err := unmarshalAuxValue(raw, allocationMessagePackFamily, &w); err != nil {
		return err
	}
	*v = storedRailAllocation{JourneyDetailedRail: unpackJourneyDetailedRail(w.Rail), Enriched: w.Enriched, ObservedAtUnixMillis: w.ObservedAtUnixMillis, ReceivedAtUnixMillis: w.ReceivedAtUnixMillis, ReceivedAtOrder: w.ReceivedAtOrder, ProviderObservedAtWatermarkUnixMillis: w.ProviderObservedAtWatermarkUnixMillis}
	if w.ObservedAt != nil {
		at := unpackTime(*w.ObservedAt)
		v.ObservedAt = &at
	}
	return nil
}

func legacyCacheObservedMillis(t time.Time, observedAt int64) int64 {
	if observedAt > 0 {
		return observedAt
	}
	_, offset := t.Zone()
	return t.Add(time.Duration(offset%60) * time.Second).UnixMilli()
}

type auxMarshaler interface {
	MarshalMsg([]byte) ([]byte, error)
	Msgsize() int
}
type auxUnmarshaler interface{ UnmarshalMsg([]byte) ([]byte, error) }

// Lua reads only the short ordering metadata: decimal milliseconds and,
// for allocations, the raw receipt-order string. The body is MessagePack.
func appendAuxValue(family string, meta []byte, w auxMarshaler) ([]byte, error) {
	if len(meta) >= maxMsgpDetailsBytes {
		return nil, fmt.Errorf("realtime auxiliary metadata too large")
	}
	out := make([]byte, 0, min(maxMsgpDetailsBytes, len(family)+3+len(meta)+w.Msgsize()))
	if len(meta) <= 65535 {
		out = append(out, family+auxVersion...)
		out = binary.BigEndian.AppendUint16(out, uint16(len(meta)))
	} else {
		out = append(out, family+"\x02"...)
		out = binary.BigEndian.AppendUint32(out, uint32(len(meta)))
	}
	out = append(out, meta...)
	out, err := w.MarshalMsg(out)
	if len(out) > maxMsgpDetailsBytes {
		return nil, fmt.Errorf("realtime auxiliary payload too large")
	}
	return out, err
}

func unmarshalAuxValue(raw []byte, family string, w auxUnmarshaler) error {
	if len(raw) < 7 || len(raw) > maxMsgpDetailsBytes || !bytes.HasPrefix(raw, []byte(family)) {
		return fmt.Errorf("invalid realtime auxiliary envelope")
	}
	var begin uint64
	switch raw[4] {
	case 1:
		begin = 7 + uint64(binary.BigEndian.Uint16(raw[5:7]))
	case 2:
		if len(raw) < 9 {
			return fmt.Errorf("short extended auxiliary header")
		}
		begin = 9 + uint64(binary.BigEndian.Uint32(raw[5:9]))
	default:
		return fmt.Errorf("unknown auxiliary version")
	}
	if begin >= uint64(len(raw)) {
		return fmt.Errorf("truncated realtime auxiliary payload")
	}
	rest, err := w.UnmarshalMsg(raw[begin:])
	if err != nil {
		return err
	}
	if len(rest) != 0 {
		return fmt.Errorf("trailing realtime auxiliary bytes")
	}
	return nil
}
