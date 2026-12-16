package gtfs

import (
	"crypto/sha256"
	"encoding"
	"encoding/binary"
	"encoding/json"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/realtime/vehicletracker"
)

// Fingerprints of ordinary observations use a typed, length-delimited
// encoding instead of allocating JSON. The wire payload is still JSON. Keep
// the schema guard in step with additions: an unfamiliar wire shape must use
// the original JSON path rather than accidentally suppress a new field.
var gtfsTypedFingerprintSupported = wireFields[vehicletracker.VehicleLocationUpdate]("Location:ctdf.Location;Bearing:float64;Timeframe:string;IdentifyingInformation:map[string]string;TripDelaySeconds:*int32:,omitempty;PositionRecordedAt:*time.Time:,omitempty;AtStop:*vehicletracker.VehicleLocationEventStopUpdate:,omitempty;StopUpdates:[]vehicletracker.VehicleLocationEventStopUpdate;ActualStopUpdates:[]vehicletracker.VehicleLocationEventActualStopUpdate;Occupancy:ctdf.RealtimeJourneyOccupancy;DetailedRailInformation:*ctdf.JourneyDetailedRail;ClearVehicleOccupancy:bool;ClearRailCarriageOccupancy:bool;VehicleIdentifier:string;VehicleDataProvider:string:,omitempty;VehicleRegistration:string:,omitempty") &&
	wireFields[vehicletracker.VehicleLocationEventStopUpdate]("StopID:string;JourneyStopIndex:int;HasJourneyStopIndex:bool;StopSequence:uint32;HasStopSequence:bool;Occupancy:*ctdf.RealtimeJourneyStopOccupancy;ClearOccupancy:bool;ClearOccupancyTiming:string;ClearBoardingRestriction:bool;ArrivalTime:time.Time;DepartureTime:time.Time;ExcludeForecast:bool:,omitempty;ArrivalOffset:int;DepartureOffset:int;HasArrivalOffset:bool;HasDepartureOffset:bool") &&
	wireFields[ctdf.Location]("Type:string:point;Coordinates:[]float64:coordinates") &&
	wireFields[ctdf.RealtimeJourneyOccupancy]("OccupancyAvailable:bool;ActualValues:bool;WheelchairInformation:bool;SeatedInformation:bool;TotalPercentageOccupancy:int;Capacity:int;SeatedCapacity:int;WheelchairCapacity:int;Occupancy:int;SeatedOccupancy:int;WheelchairOccupancy:int") &&
	wireFields[ctdf.RealtimeJourneyStopOccupancy]("Status:string;Percentage:*int:,omitempty;PercentageType:string;Timing:string") &&
	!hasWireMarshaler(reflect.TypeFor[ctdf.JourneyDetailedRail]())

func hasWireMarshaler(t reflect.Type) bool {
	for _, marshaler := range []reflect.Type{reflect.TypeFor[json.Marshaler](), reflect.TypeFor[encoding.TextMarshaler]()} {
		if t.Implements(marshaler) || reflect.PointerTo(t).Implements(marshaler) {
			return true
		}
	}
	return false
}

func wireFields[T any](expected string) bool {
	t := reflect.TypeFor[T]()
	if hasWireMarshaler(t) {
		return false
	}
	var fields []string
	for i := range t.NumField() {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		if !f.IsExported() || tag == "-" {
			continue
		}
		name := f.Name + ":" + f.Type.String()
		if tag != "" {
			name += ":" + tag
		}
		fields = append(fields, name)
	}
	return strings.Join(fields, ";") == expected
}

// Reuse the encoder's scratch space on misses too. Do not keep a large
// backing allocation for an unusually long journey.
var gtfsFingerprintBuffers = sync.Pool{New: func() any {
	return &fingerprintBuffer{b: make([]byte, 0, 4096)}
}}

func typedObservationFingerprint(u *vehicletracker.VehicleLocationUpdate, messageType vehicletracker.VehicleUpdateEventType) ([sha256.Size]byte, bool) {
	if !gtfsTypedFingerprintSupported || u == nil || u.DetailedRailInformation != nil || len(u.ActualStopUpdates) != 0 {
		// JSON for a formation-bearing update is distinct from a nil
		// formation. Actual evidence never takes the suppression path.
		return [sha256.Size]byte{}, false
	}

	out := gtfsFingerprintBuffers.Get().(*fingerprintBuffer)
	defer func() {
		if cap(out.b) <= 16*1024 {
			gtfsFingerprintBuffers.Put(out)
		}
	}()
	// Domain separator: successful JSON for the update would start with '{'.
	out.b, out.valid = append(out.b[:0], 0), true
	out.text(string(messageType))
	out.text(u.Location.Type)
	out.collection(len(u.Location.Coordinates), u.Location.Coordinates == nil)
	for _, v := range u.Location.Coordinates {
		out.float(v)
	}
	out.float(u.Bearing)
	out.text(u.Timeframe)
	out.collection(len(u.IdentifyingInformation), u.IdentifyingInformation == nil)
	var keyScratch [12]string
	keys := keyScratch[:0]
	for key := range u.IdentifyingInformation {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		out.text(key)
		out.text(u.IdentifyingInformation[key])
	}
	if out.flag(u.TripDelaySeconds != nil) {
		out.number(int64(*u.TripDelaySeconds))
	}
	if out.flag(u.PositionRecordedAt != nil) {
		out.clock(*u.PositionRecordedAt)
	}
	if out.flag(u.AtStop != nil) {
		out.stop(u.AtStop)
	}
	out.collection(len(u.StopUpdates), u.StopUpdates == nil)
	for i := range u.StopUpdates {
		out.stop(&u.StopUpdates[i])
	}
	out.collection(0, u.ActualStopUpdates == nil)
	o := &u.Occupancy
	out.flag(o.OccupancyAvailable)
	out.flag(o.ActualValues)
	out.flag(o.WheelchairInformation)
	out.flag(o.SeatedInformation)
	out.number(int64(o.TotalPercentageOccupancy))
	out.number(int64(o.Capacity))
	out.number(int64(o.SeatedCapacity))
	out.number(int64(o.WheelchairCapacity))
	out.number(int64(o.Occupancy))
	out.number(int64(o.SeatedOccupancy))
	out.number(int64(o.WheelchairOccupancy))
	out.flag(u.ClearVehicleOccupancy)
	out.flag(u.ClearRailCarriageOccupancy)
	out.text(u.VehicleIdentifier)
	out.text(u.VehicleDataProvider)
	out.text(u.VehicleRegistration)
	if !out.valid {
		// Let encoding/json return the established error for nonfinite
		// floats or timestamps that cannot be represented on the wire.
		return [sha256.Size]byte{}, false
	}
	return sha256.Sum256(out.b), true
}

type fingerprintBuffer struct {
	b     []byte
	valid bool
}

func (f *fingerprintBuffer) flag(v bool) bool {
	if v {
		f.b = append(f.b, 1)
	} else {
		f.b = append(f.b, 0)
	}
	return v
}

func (f *fingerprintBuffer) number(v int64) {
	f.b = binary.AppendVarint(f.b, v)
}

func (f *fingerprintBuffer) collection(n int, nilValue bool) {
	size := uint64(0) // nil and empty encode differently in JSON
	if !nilValue {
		size = uint64(n) + 1
	}
	f.b = binary.AppendUvarint(f.b, size)
}

func (f *fingerprintBuffer) text(v string) {
	// Invalid UTF-8 can be rendered as escaped replacement bytes, distinct
	// from valid Unicode. Keep the existing JSON identity for those values.
	if !utf8.ValidString(v) {
		f.valid = false
	}
	f.b = binary.AppendUvarint(f.b, uint64(len(v)))
	f.b = append(f.b, v...)
}

func (f *fingerprintBuffer) float(v float64) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		f.valid = false
	}
	f.b = binary.LittleEndian.AppendUint64(f.b, math.Float64bits(v))
}

func (f *fingerprintBuffer) clock(t time.Time) {
	// time.MarshalJSON emits a local date/clock, nanoseconds and the
	// numeric zone (ignoring the zone name and monotonic clock).
	_, offset := t.Zone()
	minutes := offset / 60
	if year := t.Year(); year < 0 || year > 9999 || minutes <= -(24*60) || minutes >= 24*60 {
		f.valid = false
	}
	f.number(t.Unix() + int64(offset))
	f.number(int64(t.Nanosecond()))
	f.number(int64(minutes))
	// Even an odd subminute zone is formatted as an offset rather than
	// Z. Ordinary zero offsets all use Z.
	f.flag(offset == 0)
}

func (f *fingerprintBuffer) stop(s *vehicletracker.VehicleLocationEventStopUpdate) {
	f.text(s.StopID)
	f.number(int64(s.JourneyStopIndex))
	f.flag(s.HasJourneyStopIndex)
	f.number(int64(s.StopSequence))
	f.flag(s.HasStopSequence)
	if o := s.Occupancy; f.flag(o != nil) {
		f.text(o.Status)
		if f.flag(o.Percentage != nil) {
			f.number(int64(*o.Percentage))
		}
		f.text(o.PercentageType)
		f.text(o.Timing)
	}
	f.flag(s.ClearOccupancy)
	f.text(s.ClearOccupancyTiming)
	f.flag(s.ClearBoardingRestriction)
	f.clock(s.ArrivalTime)
	f.clock(s.DepartureTime)
	f.flag(s.ExcludeForecast)
	f.number(int64(s.ArrivalOffset))
	f.number(int64(s.DepartureOffset))
	f.flag(s.HasArrivalOffset)
	f.flag(s.HasDepartureOffset)
}
