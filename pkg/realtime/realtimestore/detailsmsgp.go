package realtimestore

import (
	"bytes"
	"fmt"
	"github.com/tinylib/msgp/msgp"
	"github.com/travigo/travigo/pkg/ctdf"
	wire "github.com/travigo/travigo/pkg/realtime/realtimestore/internal/detailswire"
	"maps"
	"math"
	"slices"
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
	local := t.At.In(time.Local)
	if _, offset := local.Zone(); offset == t.Offset {
		return local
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
			// Match the legacy encoder: sorted input keys, last normalized key wins.
			for _, key := range slices.Sorted(maps.Keys(m)) {
				value := m[key]
				k := p.text(key)
				out[k] = p.text(value)
			}
			return out
		}
	}
	return m
}
func (p *queuePacker) texts(values []string) []string {
	for _, s := range values {
		if !utf8.ValidString(s) {
			out := make([]string, len(values))
			for i, s := range values {
				out[i] = p.text(s)
			}
			return out
		}
	}
	return values
}

// Match JSON's sorted-key collision rule only when keys need normalization.
func cacheMapEntries[V any](m map[string]V) func(func(string, V) bool) {
	for k := range m {
		if !utf8.ValidString(k) {
			return func(yield func(string, V) bool) {
				for _, k := range slices.Sorted(maps.Keys(m)) {
					if !yield(k, m[k]) {
						return
					}
				}
			}
		}
	}
	return maps.All(m)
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

// TVDS v1 is an internal Redis details payload: version, timeout, a binary
// timetable, then the generated dynamic snapshot tuple. Keep timetable bytes
// separate so the tracker can reuse its prepared timetable without decoding it.
const msgpDetailsFamily = "TVDS"
const msgpDetailsHeader = msgpDetailsFamily + "\x01"
const msgpRailDetailsHeader = msgpDetailsFamily + "\x02"
const maxMsgpDetailsBytes = 512 << 20 // Default Redis string limit; also bound decoder input.

func isMsgpDetails(raw []byte) bool { return bytes.HasPrefix(raw, []byte(msgpDetailsFamily)) }

// Version 1 stays byte-compatible for non-rail snapshots. Version 2 appends a
// generated rail tuple after the same timetable and dynamic payload.
func encodeMsgpDetails(stored *storedRealtimeJourney, timetable []byte) ([]byte, error) {
	return encodeMsgpSnapshot(stored, timetable, nil)
}

// Tracker writes can pack live stops directly without constructing a second
// map of stored stops. Other writers already hold the stored representation.
func encodeMsgpSnapshot(stored *storedRealtimeJourney, timetable []byte, stops map[string]*ctdf.RealtimeJourneyStops) ([]byte, error) {
	if stored == nil {
		return nil, fmt.Errorf("nil realtime snapshot")
	}
	if stored.Journey != nil {
		if len(timetable) != 0 {
			return nil, fmt.Errorf("ambiguous snapshot timetable")
		}
		var err error
		timetable, err = encodeMsgpTimetable(stored.Journey)
		if err != nil {
			return nil, err
		}
	}
	var p queuePacker
	d := p.packstoredRealtimeJourney(*stored)
	if len(stops) > 0 {
		d.StopsSet = true
		d.Stops = make(map[string]*wire.StoredRealtimeStop, len(stops))
		values := make([]wire.StoredRealtimeStop, len(stops))
		for key, stop := range cacheMapEntries(stops) {
			if stop == nil {
				continue
			}
			values[0] = p.packstoredRealtimeStop(storedStopFromCTDF(stop))
			d.Stops[p.text(key)] = &values[0]
			values = values[1:]
		}
	}
	header := msgpDetailsHeader
	var rail *wire.JourneyDetailedRail
	size := len(header) + d.Msgsize() + msgp.IntSize + msgp.BytesPrefixSize + len(timetable)
	if stored.DetailedRail != nil {
		r := p.packJourneyDetailedRail(*stored.DetailedRail)
		rail = &r
		header = msgpRailDetailsHeader
		size += r.Msgsize()
	}
	if p.invalid {
		return nil, fmt.Errorf("invalid realtime snapshot")
	}
	out := make([]byte, len(header), min(maxMsgpDetailsBytes, size))
	copy(out, header)
	out = msgp.AppendInt(out, stored.TimeoutDurationMinutes)
	out = msgp.AppendBytes(out, timetable)
	out, err := d.MarshalMsg(out)
	if err == nil && rail != nil {
		out, err = rail.MarshalMsg(out)
	}
	if len(out) > maxMsgpDetailsBytes {
		return nil, fmt.Errorf("realtime snapshot exceeds Redis string limit")
	}
	return out, err
}
func supportedDetails(raw []byte) bool {
	return len(raw) <= maxMsgpDetailsBytes && (bytes.HasPrefix(raw, []byte(msgpDetailsHeader)) || bytes.HasPrefix(raw, []byte(msgpRailDetailsHeader)))
}
func decodeMsgpDetails(raw []byte) (*storedRealtimeJourney, []byte, error) {
	if !supportedDetails(raw) {
		return nil, nil, fmt.Errorf("unsupported snapshot payload")
	}
	timeout, rest, err := msgp.ReadIntBytes(raw[len(msgpDetailsHeader):])
	if err != nil {
		return nil, nil, err
	}
	timetable, rest, err := msgp.ReadBytesZC(rest)
	if err != nil {
		return nil, nil, err
	}
	var d wire.StoredRealtimeJourney
	rest, err = d.UnmarshalMsg(rest)
	if err != nil {
		return nil, nil, err
	}
	v := unpackstoredRealtimeJourney(d)
	if raw[4] == 2 {
		var w wire.JourneyDetailedRail
		rest, err = w.UnmarshalMsg(rest)
		if err != nil {
			return nil, nil, err
		}
		rail := unpackJourneyDetailedRail(w)
		v.DetailedRail = &rail
	}
	if len(rest) != 0 {
		return nil, nil, fmt.Errorf("trailing snapshot bytes")
	}
	v.TimeoutDurationMinutes = timeout
	return &v, timetable, nil
}
func encodeMsgpTimetable(journey *storedJourney) ([]byte, error) {
	if journey == nil {
		return nil, nil
	}
	var p queuePacker
	d := p.packstoredJourney(*journey)
	if p.invalid {
		return nil, fmt.Errorf("invalid snapshot timetable")
	}
	out, err := d.MarshalMsg(make([]byte, 0, min(d.Msgsize(), maxMsgpDetailsBytes)))
	if len(out) > maxMsgpDetailsBytes {
		return nil, fmt.Errorf("timetable exceeds Redis string limit")
	}
	return out, err
}

// decodeMsgpDetailsTimeout reads the prefix without decoding stop data.
func decodeMsgpDetailsTimeout(raw []byte) (int, error) {
	if !supportedDetails(raw) {
		return 0, fmt.Errorf("unsupported snapshot payload")
	}
	timeout, _, err := msgp.ReadIntBytes(raw[len(msgpDetailsHeader):])
	return timeout, err
}
func decodeMsgpTimetable(raw []byte) (*storedJourney, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var d wire.StoredJourney
	rest, err := d.UnmarshalMsg(raw)
	if err != nil {
		return nil, err
	}
	if len(rest) != 0 {
		return nil, fmt.Errorf("trailing timetable bytes")
	}
	v := unpackstoredJourney(d)
	return &v, nil
}
func (p *queuePacker) packstoredRealtimeJourney(v storedRealtimeJourney) wire.StoredRealtimeJourney {
	var o wire.StoredRealtimeJourney
	o.PrimaryIdentifier = p.text(v.PrimaryIdentifier)
	o.OtherIdentifiersSet = v.OtherIdentifiers != nil
	o.OtherIdentifiers = p.strings(v.OtherIdentifiers)
	o.ActivelyTracked = v.ActivelyTracked
	if v.Service != nil {
		z := p.packstoredService(*v.Service)
		o.Service = &z
	}
	o.JourneyRunDate = p.clock(v.JourneyRunDate)
	o.SourceTripID = p.text(v.SourceTripID)
	o.CreationDateTime = p.clock(v.CreationDateTime)
	o.ModificationDateTime = p.clock(v.ModificationDateTime)
	if v.DataSource != nil {
		z := p.packDataSourceReference(*v.DataSource)
		o.DataSource = &z
	}
	if v.VehicleLocation != nil {
		z := p.packLocation(*v.VehicleLocation)
		o.VehicleLocation = &z
	}
	o.VehicleLocationDesc = p.text(v.VehicleLocationDesc)
	o.VehicleBearing = p.number(v.VehicleBearing)
	o.DepartedStopRef = p.text(v.DepartedStopRef)
	o.NextStopRef = p.text(v.NextStopRef)
	o.NextStopIndex = v.NextStopIndex
	o.StopsSet = v.Stops != nil
	if o.StopsSet {
		o.Stops = make(map[string]*wire.StoredRealtimeStop, len(v.Stops))
		values := make([]wire.StoredRealtimeStop, len(v.Stops))
		for k, z := range cacheMapEntries(v.Stops) {
			key := p.text(k)
			if z == nil {
				o.Stops[key] = nil
			} else {
				values[0] = p.packstoredRealtimeStop(*z)
				o.Stops[key] = &values[0]
				values = values[1:]
			}
		}
	}
	o.Offset = int64(v.Offset)
	o.Reliability = p.text(string(v.Reliability))
	o.VehicleRef = p.text(v.VehicleRef)
	o.VehicleRefsSet = v.VehicleRefs != nil
	o.VehicleRefs = p.strings(v.VehicleRefs)
	o.VehicleRefObservedAtSet = v.VehicleRefObservedAt != nil
	if o.VehicleRefObservedAtSet {
		o.VehicleRefObservedAt = make(map[string]wire.WireTime, len(v.VehicleRefObservedAt))
		for k, z := range cacheMapEntries(v.VehicleRefObservedAt) {
			o.VehicleRefObservedAt[p.text(k)] = p.clock(z)
		}
	}
	o.VehicleRegistration = p.text(v.VehicleRegistration)
	o.Cancelled = v.Cancelled
	o.SuppressFromDepartures = v.SuppressFromDepartures
	o.SuppressFromDepartureDatesSet = v.SuppressFromDepartureDates != nil
	o.SuppressFromDepartureDates = p.texts(v.SuppressFromDepartureDates)
	o.ReplacedByJourneyRef = p.text(v.ReplacedByJourneyRef)
	if v.Occupancy != nil {
		z := p.packRealtimeJourneyOccupancy(*v.Occupancy)
		o.Occupancy = &z
	}
	o.OccupancyObservedAt = p.clock(v.OccupancyObservedAt)
	o.OccupancyDataSourceID = p.text(v.OccupancyDataSourceID)
	o.OccupancyVehicleID = p.text(v.OccupancyVehicleID)
	o.DarwinFormationLoadingObservedAt = p.clock(v.DarwinFormationLoadingObservedAt)
	o.DarwinFormationLoadingLocationByFIDSet = v.DarwinFormationLoadingLocationByFID != nil
	o.DarwinFormationLoadingLocationByFID = p.strings(v.DarwinFormationLoadingLocationByFID)
	o.DarwinFormationLoadingSummaryFID = p.text(v.DarwinFormationLoadingSummaryFID)
	o.DarwinFormationLoadingClearPending = v.DarwinFormationLoadingClearPending
	if v.DetailedBus != nil {
		z := p.packJourneyDetailedBus(*v.DetailedBus)
		o.DetailedBus = &z
	}
	return o
}
func unpackstoredRealtimeJourney(v wire.StoredRealtimeJourney) storedRealtimeJourney {
	var o storedRealtimeJourney
	o.PrimaryIdentifier = v.PrimaryIdentifier
	if v.OtherIdentifiersSet {
		o.OtherIdentifiers = v.OtherIdentifiers
		if o.OtherIdentifiers == nil {
			o.OtherIdentifiers = make(map[string]string, 0)
		}
	}
	o.ActivelyTracked = v.ActivelyTracked
	if v.Service != nil {
		z := unpackstoredService(*v.Service)
		o.Service = &z
	}
	o.JourneyRunDate = unpackTime(v.JourneyRunDate)
	o.SourceTripID = v.SourceTripID
	o.CreationDateTime = unpackTime(v.CreationDateTime)
	o.ModificationDateTime = unpackTime(v.ModificationDateTime)
	if v.DataSource != nil {
		z := unpackDataSourceReference(*v.DataSource)
		o.DataSource = &z
	}
	if v.VehicleLocation != nil {
		z := unpackLocation(*v.VehicleLocation)
		o.VehicleLocation = &z
	}
	o.VehicleLocationDesc = v.VehicleLocationDesc
	o.VehicleBearing = v.VehicleBearing
	o.DepartedStopRef = v.DepartedStopRef
	o.NextStopRef = v.NextStopRef
	o.NextStopIndex = v.NextStopIndex
	if v.StopsSet {
		o.Stops = make(map[string]*storedRealtimeStop, len(v.Stops))
		values := make([]storedRealtimeStop, len(v.Stops))
		for k, z := range v.Stops {
			if z == nil {
				o.Stops[k] = nil
			} else {
				values[0] = unpackstoredRealtimeStop(*z)
				o.Stops[k] = &values[0]
				values = values[1:]
			}
		}
	}
	o.Offset = time.Duration(v.Offset)
	o.Reliability = ctdf.RealtimeJourneyReliabilityType(v.Reliability)
	o.VehicleRef = v.VehicleRef
	if v.VehicleRefsSet {
		o.VehicleRefs = v.VehicleRefs
		if o.VehicleRefs == nil {
			o.VehicleRefs = make(map[string]string, 0)
		}
	}
	if v.VehicleRefObservedAtSet {
		o.VehicleRefObservedAt = make(map[string]time.Time, len(v.VehicleRefObservedAt))
		for k, z := range v.VehicleRefObservedAt {
			o.VehicleRefObservedAt[k] = unpackTime(z)
		}
	}
	o.VehicleRegistration = v.VehicleRegistration
	o.Cancelled = v.Cancelled
	o.SuppressFromDepartures = v.SuppressFromDepartures
	if v.SuppressFromDepartureDatesSet {
		o.SuppressFromDepartureDates = v.SuppressFromDepartureDates
		if o.SuppressFromDepartureDates == nil {
			o.SuppressFromDepartureDates = make([]string, 0)
		}
	}
	o.ReplacedByJourneyRef = v.ReplacedByJourneyRef
	if v.Occupancy != nil {
		z := unpackRealtimeJourneyOccupancy(*v.Occupancy)
		o.Occupancy = &z
	}
	o.OccupancyObservedAt = unpackTime(v.OccupancyObservedAt)
	o.OccupancyDataSourceID = v.OccupancyDataSourceID
	o.OccupancyVehicleID = v.OccupancyVehicleID
	o.DarwinFormationLoadingObservedAt = unpackTime(v.DarwinFormationLoadingObservedAt)
	if v.DarwinFormationLoadingLocationByFIDSet {
		o.DarwinFormationLoadingLocationByFID = v.DarwinFormationLoadingLocationByFID
		if o.DarwinFormationLoadingLocationByFID == nil {
			o.DarwinFormationLoadingLocationByFID = make(map[string]string, 0)
		}
	}
	o.DarwinFormationLoadingSummaryFID = v.DarwinFormationLoadingSummaryFID
	o.DarwinFormationLoadingClearPending = v.DarwinFormationLoadingClearPending
	if v.DetailedBus != nil {
		z := unpackJourneyDetailedBus(*v.DetailedBus)
		o.DetailedBus = &z
	}
	return o
}
func (p *queuePacker) packstoredJourney(v storedJourney) wire.StoredJourney {
	var o wire.StoredJourney
	o.PrimaryIdentifier = p.text(v.PrimaryIdentifier)
	o.ServiceRef = p.text(v.ServiceRef)
	if v.Service != nil {
		z := p.packstoredService(*v.Service)
		o.Service = &z
	}
	o.OperatorRef = p.text(v.OperatorRef)
	if v.Operator != nil {
		z := p.packstoredOperator(*v.Operator)
		o.Operator = &z
	}
	o.DepartureTimezone = p.text(v.DepartureTimezone)
	o.TrackRef = p.text(v.TrackRef)
	o.DestinationDisplay = p.text(v.DestinationDisplay)
	o.ReplacesJourneyRefsSet = v.ReplacesJourneyRefs != nil
	o.ReplacesJourneyRefs = p.texts(v.ReplacesJourneyRefs)
	o.ScheduleAmendmentRef = p.text(v.ScheduleAmendmentRef)
	o.CallsSet = v.Calls != nil
	if o.CallsSet {
		o.Calls = make([]wire.StoredJourneyCall, len(v.Calls))
		clocks := make([][2]wire.WireTime, len(v.Calls))
		for i, z := range v.Calls {
			o.Calls[i] = p.packstoredJourneyCall(z, &clocks[i])
		}
	}
	return o
}
func unpackstoredJourney(v wire.StoredJourney) storedJourney {
	var o storedJourney
	o.PrimaryIdentifier = v.PrimaryIdentifier
	o.ServiceRef = v.ServiceRef
	if v.Service != nil {
		z := unpackstoredService(*v.Service)
		o.Service = &z
	}
	o.OperatorRef = v.OperatorRef
	if v.Operator != nil {
		z := unpackstoredOperator(*v.Operator)
		o.Operator = &z
	}
	o.DepartureTimezone = v.DepartureTimezone
	o.TrackRef = v.TrackRef
	o.DestinationDisplay = v.DestinationDisplay
	if v.ReplacesJourneyRefsSet {
		o.ReplacesJourneyRefs = v.ReplacesJourneyRefs
		if o.ReplacesJourneyRefs == nil {
			o.ReplacesJourneyRefs = make([]string, 0)
		}
	}
	o.ScheduleAmendmentRef = v.ScheduleAmendmentRef
	if v.CallsSet {
		o.Calls = make([]storedJourneyCall, len(v.Calls))
		for i, z := range v.Calls {
			o.Calls[i] = unpackstoredJourneyCall(z)
		}
	}
	return o
}
func (p *queuePacker) packstoredJourneyCall(v storedJourneyCall, clocks *[2]wire.WireTime) wire.StoredJourneyCall {
	var o wire.StoredJourneyCall
	o.StopRef = p.text(v.StopRef)
	o.FormationID = p.text(v.FormationID)
	o.GTFSStopSequence = v.GTFSStopSequence
	o.HasGTFSStopSequence = v.HasGTFSStopSequence
	if v.Arrival != nil {
		clocks[0] = p.clock(v.Arrival.LegacyTime())
		o.Arrival = &clocks[0]
	}
	if v.Departure != nil {
		clocks[1] = p.clock(v.Departure.LegacyTime())
		o.Departure = &clocks[1]
	}
	o.Platform = p.text(v.Platform)
	o.ActivitySet = v.Activity != nil
	if o.ActivitySet {
		o.Activity = make([]string, len(v.Activity))
		for i, z := range v.Activity {
			o.Activity[i] = p.text(string(z))
		}
	}
	o.Start = v.Start
	o.End = v.End
	o.Distance = v.Distance
	o.DestinationDisplay = p.text(v.DestinationDisplay)
	o.TrackRef = p.text(v.TrackRef)
	o.PassingPathSet = v.PassingPath != nil
	o.PassingPath = p.texts(v.PassingPath)
	return o
}
func unpackstoredJourneyCall(v wire.StoredJourneyCall) storedJourneyCall {
	var o storedJourneyCall
	o.StopRef = v.StopRef
	o.FormationID = v.FormationID
	o.GTFSStopSequence = v.GTFSStopSequence
	o.HasGTFSStopSequence = v.HasGTFSStopSequence
	if v.Arrival != nil {
		z := ctdf.ServiceTimeFromLegacy(unpackTime(*v.Arrival))
		o.Arrival = &z
	}
	if v.Departure != nil {
		z := ctdf.ServiceTimeFromLegacy(unpackTime(*v.Departure))
		o.Departure = &z
	}
	o.Platform = v.Platform
	if v.ActivitySet {
		o.Activity = make([]ctdf.JourneyPathItemActivity, len(v.Activity))
		for i, z := range v.Activity {
			o.Activity[i] = ctdf.JourneyPathItemActivity(z)
		}
	}
	o.Start = v.Start
	o.End = v.End
	o.Distance = v.Distance
	o.DestinationDisplay = v.DestinationDisplay
	o.TrackRef = v.TrackRef
	if v.PassingPathSet {
		o.PassingPath = v.PassingPath
		if o.PassingPath == nil {
			o.PassingPath = make([]string, 0)
		}
	}
	return o
}
func (p *queuePacker) packstoredService(v storedService) wire.StoredService {
	var o wire.StoredService
	o.PrimaryIdentifier = p.text(v.PrimaryIdentifier)
	o.ServiceName = p.text(v.ServiceName)
	o.OperatorRef = p.text(v.OperatorRef)
	o.BrandColour = p.text(v.BrandColour)
	o.SecondaryBrandColour = p.text(v.SecondaryBrandColour)
	o.BrandIcon = p.text(v.BrandIcon)
	o.BrandDisplayMode = p.text(v.BrandDisplayMode)
	o.TransportType = p.text(string(v.TransportType))
	return o
}
func unpackstoredService(v wire.StoredService) storedService {
	var o storedService
	o.PrimaryIdentifier = v.PrimaryIdentifier
	o.ServiceName = v.ServiceName
	o.OperatorRef = v.OperatorRef
	o.BrandColour = v.BrandColour
	o.SecondaryBrandColour = v.SecondaryBrandColour
	o.BrandIcon = v.BrandIcon
	o.BrandDisplayMode = v.BrandDisplayMode
	o.TransportType = ctdf.TransportType(v.TransportType)
	return o
}
func (p *queuePacker) packstoredOperator(v storedOperator) wire.StoredOperator {
	var o wire.StoredOperator
	o.PrimaryIdentifier = p.text(v.PrimaryIdentifier)
	o.PrimaryName = p.text(v.PrimaryName)
	o.TransportType = p.text(string(v.TransportType))
	return o
}
func unpackstoredOperator(v wire.StoredOperator) storedOperator {
	var o storedOperator
	o.PrimaryIdentifier = v.PrimaryIdentifier
	o.PrimaryName = v.PrimaryName
	o.TransportType = ctdf.TransportType(v.TransportType)
	return o
}
func (p *queuePacker) packstoredRealtimeStop(v storedRealtimeStop) wire.StoredRealtimeStop {
	var o wire.StoredRealtimeStop
	o.StopRef = p.text(v.StopRef)
	o.JourneyStopIndex = v.JourneyStopIndex
	if v.Occupancy != nil {
		z := p.packRealtimeJourneyStopOccupancy(*v.Occupancy)
		o.Occupancy = &z
	}
	o.OccupancyObservedAt = p.clock(v.OccupancyObservedAt)
	o.OccupancyDataSourceID = p.text(v.OccupancyDataSourceID)
	o.OccupancyVehicleID = p.text(v.OccupancyVehicleID)
	o.Platform = p.text(v.Platform)
	o.ArrivalTime = p.clock(v.ArrivalTime)
	o.DepartureTime = p.clock(v.DepartureTime)
	o.TimeType = p.text(string(v.TimeType))
	o.Cancelled = v.Cancelled
	return o
}
func unpackstoredRealtimeStop(v wire.StoredRealtimeStop) storedRealtimeStop {
	var o storedRealtimeStop
	o.StopRef = v.StopRef
	o.JourneyStopIndex = v.JourneyStopIndex
	if v.Occupancy != nil {
		z := unpackRealtimeJourneyStopOccupancy(*v.Occupancy)
		o.Occupancy = &z
	}
	o.OccupancyObservedAt = unpackTime(v.OccupancyObservedAt)
	o.OccupancyDataSourceID = v.OccupancyDataSourceID
	o.OccupancyVehicleID = v.OccupancyVehicleID
	o.Platform = v.Platform
	o.ArrivalTime = unpackTime(v.ArrivalTime)
	o.DepartureTime = unpackTime(v.DepartureTime)
	o.TimeType = ctdf.RealtimeJourneyStopTimeType(v.TimeType)
	o.Cancelled = v.Cancelled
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
func (p *queuePacker) packJourneyDetailedBus(v ctdf.JourneyDetailedBus) wire.JourneyDetailedBus {
	var o wire.JourneyDetailedBus
	o.RegistrationNumber = p.text(v.RegistrationNumber)
	o.VehicleMake = p.text(v.VehicleMake)
	o.VehicleColour = p.text(v.VehicleColour)
	o.PowerType = p.text(v.PowerType)
	return o
}
func unpackJourneyDetailedBus(v wire.JourneyDetailedBus) ctdf.JourneyDetailedBus {
	var o ctdf.JourneyDetailedBus
	o.RegistrationNumber = v.RegistrationNumber
	o.VehicleMake = v.VehicleMake
	o.VehicleColour = v.VehicleColour
	o.PowerType = v.PowerType
	return o
}
