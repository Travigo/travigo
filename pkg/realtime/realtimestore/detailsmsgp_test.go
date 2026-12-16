package realtimestore

import (
	"bytes"
	"encoding/json"
	"fmt"
	"github.com/travigo/travigo/pkg/ctdf"
	"reflect"
	"testing"
	"time"
)

var detailsTestClock = time.Date(2026, 10, 25, 1, 30, 11, 42, time.FixedZone("source-zone", 3600))

// Fill every JSON-visible field recursively. Adding a normalized event field
// without mapping it into the queue DTO makes this parity test fail.
func fillDetailsTestValue(v reflect.Value) {
	if v.Type() == reflect.TypeFor[time.Time]() {
		v.Set(reflect.ValueOf(detailsTestClock))
		return
	}
	switch v.Kind() {
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			f := v.Type().Field(i)
			if !f.IsExported() || f.Tag.Get("json") == "-" {
				continue
			}
			fillDetailsTestValue(v.Field(i))
		}
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fillDetailsTestValue(v.Elem())
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fillDetailsTestValue(v.Index(0))
	case reflect.Map:
		v.Set(reflect.MakeMap(v.Type()))
		key := reflect.New(v.Type().Key()).Elem()
		value := reflect.New(v.Type().Elem()).Elem()
		fillDetailsTestValue(key)
		fillDetailsTestValue(value)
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

func TestMsgpDetailsRoundTrip(t *testing.T) {
	st := new(storedRealtimeJourney)
	fillDetailsTestValue(reflect.ValueOf(st).Elem())
	if _, err := encodeMsgpDetails(st, nil); err == nil {
		t.Fatal("missing fallback for rail or non-separated schedule")
	}
	journey := st.Journey
	st.Journey = nil
	st.DetailedRail = nil
	st.Stops["explicit-null"] = nil
	st.VehicleRefObservedAt["zero"] = time.Time{}
	for _, tt := range []*storedJourney{nil, journey} {
		schedule, err := encodeMsgpTimetable(tt)
		if err != nil {
			t.Fatal(err)
		}
		payload, err := encodeMsgpDetails(st, schedule)
		if err != nil {
			t.Fatal(err)
		}
		if !isMsgpDetails(payload) {
			t.Fatal("bad prefix")
		}
		timeout, err := decodeMsgpDetailsTimeout(payload)
		if err != nil || timeout != st.TimeoutDurationMinutes {
			t.Fatalf("timeout=%d: %v", timeout, err)
		}
		backup := bytes.Clone(payload)
		got, raw, err := decodeMsgpDetails(payload)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(raw, schedule) || !bytes.Equal(backup, payload) {
			t.Fatal("timetable or raw bytes changed")
		}
		nested, err := decodeMsgpTimetable(raw)
		if err != nil {
			t.Fatal(err)
		}
		got.Journey = nested
		want := *st
		want.Journey = tt
		a, _ := json.Marshal(&want)
		b, _ := json.Marshal(got)
		if !bytes.Equal(a, b) {
			t.Fatalf("legacy parity:\n%s\n%s", a, b)
		}
	}
	if _, _, err := decodeMsgpDetails([]byte("TVDS\x02")); err == nil {
		t.Fatal("allowed future version")
	}
	if _, _, err := decodeMsgpDetails([]byte("TVDS\x01")); err == nil {
		t.Fatal("allowed truncated header")
	}
	if isMsgpDetails([]byte("{}")) {
		t.Fatal("legacy misclassified")
	}
}

func BenchmarkMsgpDetails(b *testing.B) {
	for _, n := range []int{23, 101} {
		b.Run(fmt.Sprintf("calls%d", n), func(b *testing.B) {
			stamp := detailsTestClock
			service := &storedService{PrimaryIdentifier: "service-426", TransportType: ctdf.TransportTypeBus, OperatorRef: "operator-123"}
			journey := &storedJourney{PrimaryIdentifier: "scheduled-GTFS-2018-ABCD", DepartureTimezone: "Europe/Berlin", Service: service}
			st := &storedRealtimeJourney{PrimaryIdentifier: "realtime-GTFS-2018-ABCD", Service: service, ModificationDateTime: stamp, CreationDateTime: stamp, JourneyRunDate: stamp, TimeoutDurationMinutes: 30, Stops: map[string]*storedRealtimeStop{}}
			for i := 0; i < n; i++ {
				key := fmt.Sprintf("stop:DE:4051525:%d", i)
				timeAt := stamp.Add(time.Duration(i) * time.Minute)
				journey.Calls = append(journey.Calls, storedJourneyCall{StopRef: key, Arrival: &timeAt, Departure: &timeAt, TrackRef: "route:DE:station-path"})
				st.Stops[key] = &storedRealtimeStop{StopRef: key, JourneyStopIndex: i, ArrivalTime: timeAt.Add(20 * time.Second), DepartureTime: timeAt.Add(20 * time.Second)}
			}
			j, _ := json.Marshal(journey)
			m, err := encodeMsgpTimetable(journey)
			if err != nil {
				b.Fatal(err)
			}
			jsonWrite := func() ([]byte, error) {
				return json.Marshal(storedTrackerSnapshot{storedRealtimeJourney: st, Timetable: j})
			}
			msgpWrite := func() ([]byte, error) { return encodeMsgpDetails(st, m) }
			jsonRaw, _ := jsonWrite()
			msgpRaw, _ := msgpWrite()
			for _, c := range []struct {
				name string
				fn   func() error
				size int
			}{
				{"json_encode", func() error { _, err := jsonWrite(); return err }, len(jsonRaw)},
				{"msgp_encode", func() error { _, err := msgpWrite(); return err }, len(msgpRaw)},
				{"json_read_schedule_hit", func() error {
					s := storedTrackerSnapshot{storedRealtimeJourney: &storedRealtimeJourney{}}
					if err := json.Unmarshal(jsonRaw, &s); err != nil {
						return err
					}
					if !bytes.Equal(s.Timetable, j) {
						return fmt.Errorf("wrong timetable")
					}
					return nil
				}, len(jsonRaw)},
				{"msgp_read_schedule_hit", func() error {
					_, s, err := decodeMsgpDetails(msgpRaw)
					if err != nil {
						return err
					}
					if !bytes.Equal(s, m) {
						return fmt.Errorf("wrong timetable")
					}
					return nil
				}, len(msgpRaw)},
			} {
				b.Run(c.name, func(b *testing.B) {
					b.ReportAllocs()
					b.ReportMetric(float64(c.size), "wire-B")
					for i := 0; i < b.N; i++ {
						if err := c.fn(); err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		})
	}
}
