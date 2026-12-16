package vehicletracker

import (
	"bytes"
	"encoding/json"
	"math"
	"reflect"
	"testing"
	"time"
)

var queueTestClock = time.Date(2026, 10, 25, 1, 30, 11, 42, time.FixedZone("source-zone", 3600))

// Fill every JSON-visible field recursively. Adding a normalized event field
// without mapping it into the queue DTO makes this parity test fail.
func fillQueueTestValue(v reflect.Value) {
	if v.Type() == reflect.TypeFor[time.Time]() {
		v.Set(reflect.ValueOf(queueTestClock))
		return
	}
	switch v.Kind() {
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			f := v.Type().Field(i)
			if !f.IsExported() || f.Tag.Get("json") == "-" {
				continue
			}
			fillQueueTestValue(v.Field(i))
		}
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fillQueueTestValue(v.Elem())
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fillQueueTestValue(v.Index(0))
	case reflect.Map:
		v.Set(reflect.MakeMap(v.Type()))
		key := reflect.New(v.Type().Key()).Elem()
		value := reflect.New(v.Type().Elem()).Elem()
		fillQueueTestValue(key)
		fillQueueTestValue(value)
		v.SetMapIndex(key, value)
	case reflect.String:
		v.SetString("Test <&> α")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(42)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(7)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(1.75)
	default:
		panic("unknown queue test kind " + v.Kind().String())
	}
}

func TestRealtimeQueueWireParity(t *testing.T) {
	full := new(VehicleUpdateEvent)
	fillQueueTestValue(reflect.ValueOf(full).Elem())
	z := int32(0)
	for _, event := range []*VehicleUpdateEvent{
		full, {}, {LocalID: "bad UTF-8 \xff\xfe", RecordedAt: time.Date(2026, 2, 1, 23, 59, 53, 0, time.FixedZone("subminute", 3607))},
		{VehicleLocationUpdate: &VehicleLocationUpdate{TripDelaySeconds: &z, IdentifyingInformation: map[string]string{}, StopUpdates: []VehicleLocationEventStopUpdate{}, ActualStopUpdates: []VehicleLocationEventActualStopUpdate{{Order: 0, HasOrder: true}}}},
		{MessageType: VehicleUpdateEventTypeServiceAlert, ServiceAlertUpdate: &ServiceAlertUpdate{IdentifyingInformation: []map[string]string{nil, {}, {"Affected": "A"}}}},
	} {
		raw, err := EncodeRealtimeQueueEvent(event)
		if err != nil {
			t.Fatal(err)
		}
		got, err := DecodeRealtimeQueueEvent(raw)
		if err != nil {
			t.Fatal(err)
		}
		before, e := json.Marshal(event)
		if e != nil {
			t.Fatal(e)
		}
		var old VehicleUpdateEvent
		if e = json.Unmarshal(before, &old); e != nil {
			t.Fatal(e)
		}
		before, e = json.Marshal(&old)
		if e != nil {
			t.Fatal(e)
		}
		after, e := json.Marshal(got)
		if e != nil {
			t.Fatal(e)
		}
		if !bytes.Equal(before, after) {
			t.Fatalf("payload mismatch\n old: %s\n got: %s", before, after)
		}
	}
}

func TestRealtimeQueueRejectsInvalid(t *testing.T) {
	for _, x := range []*VehicleUpdateEvent{nil, {RecordedAt: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)}, {VehicleLocationUpdate: &VehicleLocationUpdate{Bearing: math.NaN()}}} {
		if _, err := EncodeRealtimeQueueEvent(x); err == nil {
			t.Fatal("encoded invalid event")
		}
	}
	for _, raw := range [][]byte{nil, []byte("{}"), []byte("TVRT\x02"), []byte(realtimeQueueHeader), []byte(realtimeQueueHeader + "\x98"), make([]byte, maxRealtimeQueueBytes+1)} {
		if _, err := DecodeRealtimeQueueEvent(raw); err == nil {
			t.Fatal("decoded invalid message")
		}
	}
	raw, err := EncodeRealtimeQueueEvent(&VehicleUpdateEvent{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeRealtimeQueueEvent(append(raw, 0)); err == nil {
		t.Fatal("decoded trailing garbage")
	}
}
