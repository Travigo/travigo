package ctdf

import (
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/bsontype"
	"go.mongodb.org/mongo-driver/x/bsonx/bsoncore"
)

// LegacyTime and ServiceTimeFromLegacy are the boundary for existing JSON,
// BSON and Redis timetable fields. Only the wire encoding has a base year.
func (t ServiceTime) LegacyTime() time.Time {
	if t.IsZero() {
		return time.Time{}
	}
	return time.Date(0, 1, 1, 0, 0, 0, 0, time.UTC).Add(t.offset)
}

func ServiceTimeFromLegacy(t time.Time) ServiceTime {
	if t.IsZero() {
		return ServiceTime{}
	}
	// Some older Darwin snapshots used year one. A dated value in a
	// timetable field contributes its local clock, never a UTC conversion.
	days := 0
	if t.Year() <= 1 {
		days = t.YearDay() - 1
	}
	return ServiceTimeAt(days*24+t.Hour(), t.Minute(), t.Second()).Add(time.Duration(t.Nanosecond()))
}

func (t ServiceTime) MarshalJSON() ([]byte, error) { return t.LegacyTime().MarshalJSON() }

func (t *ServiceTime) UnmarshalJSON(data []byte) error {
	var wire time.Time
	if err := wire.UnmarshalJSON(data); err != nil {
		return err
	}
	*t = ServiceTimeFromLegacy(wire)
	return nil
}

func (t ServiceTime) MarshalBSONValue() (bsontype.Type, []byte, error) {
	return bsontype.DateTime, bsoncore.AppendDateTime(nil, t.LegacyTime().UnixMilli()), nil
}

func (t *ServiceTime) UnmarshalBSONValue(kind bsontype.Type, data []byte) error {
	if kind == bsontype.DateTime {
		if ms, _, ok := bsoncore.ReadDateTime(data); ok {
			*t = ServiceTimeFromLegacy(time.UnixMilli(ms).UTC())
			return nil
		}
	}
	// Preserve other encodings accepted by the old time.Time decoder.
	var wire time.Time
	if err := bson.UnmarshalValue(kind, data, &wire); err != nil {
		return err
	}
	*t = ServiceTimeFromLegacy(wire)
	return nil
}

func (d ServiceDate) MarshalText() ([]byte, error) { return []byte(d.String()), nil }

func (d *ServiceDate) UnmarshalText(data []byte) error {
	if len(data) == 0 {
		*d = ServiceDate{}
		return nil
	}
	// Old realtime records carried a timestamp. Read the label before
	// changing zones, including for positive UTC offsets.
	layout := time.DateOnly
	if len(data) > len(time.DateOnly) {
		layout = time.RFC3339Nano
	}
	t, err := time.Parse(layout, string(data))
	if err == nil {
		*d = DateOf(t)
	}
	return err
}

func (d ServiceDate) MarshalBSONValue() (bsontype.Type, []byte, error) {
	return bsontype.String, bsoncore.AppendString(nil, d.String()), nil
}

func (d *ServiceDate) UnmarshalBSONValue(kind bsontype.Type, data []byte) error {
	switch kind {
	case bsontype.Null:
		*d = ServiceDate{}
		return nil
	case bsontype.String:
		if s, _, ok := bsoncore.ReadString(data); ok {
			return d.UnmarshalText([]byte(s))
		}
	case bsontype.DateTime:
		if ms, _, ok := bsoncore.ReadDateTime(data); ok {
			*d = DateOf(time.UnixMilli(ms).UTC())
			return nil
		}
	}
	return fmt.Errorf("invalid service date BSON value %s", kind)
}

// RealtimeTime reads predictions from older snapshots which
// could carry a local clock instead of a dated instant.
func (date ServiceDate) RealtimeTime(scheduled, prediction time.Time) time.Time {
	if prediction.IsZero() {
		return scheduled
	}
	if prediction.Year() <= 1 {
		clock := ServiceTimeFromLegacy(prediction)
		if clock.Offset() >= 24*time.Hour && !date.IsZero() {
			return date.Resolve(clock, scheduled.Location(), LocalClock)
		}
		return clock.Nearest(scheduled)
	}
	return prediction.In(scheduled.Location())
}
