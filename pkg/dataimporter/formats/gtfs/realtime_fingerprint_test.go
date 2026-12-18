package gtfs

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/realtime/vehicletracker"
)

type fingerprintUpdate = vehicletracker.VehicleLocationUpdate

func fingerprintFixture() *fingerprintUpdate {
	at := time.Date(2026, 12, 16, 13, 27, 5, 700, time.FixedZone("London fixture", 0))
	percentage := 33
	return &fingerprintUpdate{
		Location: ctdf.Location{Type: "Point", Coordinates: []float64{0.18, 52.12}},
		Bearing:  177, Timeframe: "2026-12-16",
		IdentifyingInformation: map[string]string{"TripID": "A\u0000B", "DirectionID": "0", "RouteID": "A<&>B"},
		PositionRecordedAt:     &at,
		AtStop:                 &vehicletracker.VehicleLocationEventStopUpdate{StopID: "first", StopSequence: 1, HasStopSequence: true},
		StopUpdates: []vehicletracker.VehicleLocationEventStopUpdate{
			{StopID: "second", StopSequence: 2, HasStopSequence: true, JourneyStopIndex: 1, HasJourneyStopIndex: true,
				ArrivalTime: at.Add(2 * time.Minute), DepartureTime: at.Add(3 * time.Minute), ArrivalOffset: 13, HasArrivalOffset: true,
				Occupancy: &ctdf.RealtimeJourneyStopOccupancy{Status: "FEW_SEATS_AVAILABLE", Percentage: &percentage, PercentageType: "Measured", Timing: "AtStop"}},
			{StopID: "third", StopSequence: 3, HasStopSequence: true, DepartureTime: at.Add(5 * time.Minute), DepartureOffset: 40, HasDepartureOffset: true},
		},
		Occupancy: ctdf.RealtimeJourneyOccupancy{OccupancyAvailable: true, ActualValues: true, SeatedInformation: true, TotalPercentageOccupancy: 33,
			Capacity: 100, Occupancy: 33, SeatedCapacity: 80, SeatedOccupancy: 31, WheelchairInformation: true, WheelchairCapacity: 3, WheelchairOccupancy: 2},
		VehicleIdentifier: "V", VehicleRegistration: "KX21AAA", VehicleDataProvider: "dvla",
	}
}

func TestTypedObservationFingerprintChangesWithWireFields(t *testing.T) {
	if _, ok := vehicletracker.TypedObservationFingerprint(fingerprintFixture(), vehicletracker.VehicleUpdateEventTypeTrip); !ok {
		t.Fatal("wire layout guard disabled the typed fingerprint")
	}
	for _, tc := range []struct {
		name   string
		modify func(*fingerprintUpdate)
	}{
		{"coordinate", func(u *fingerprintUpdate) { u.Location.Coordinates[0] += 1e-10 }},
		{"point kind", func(u *fingerprintUpdate) { u.Location.Type = "Other" }},
		{"bearing", func(u *fingerprintUpdate) { u.Bearing = 0 }},
		{"signed zero", func(u *fingerprintUpdate) { u.Bearing = math.Copysign(0, -1) }},
		{"route correction", func(u *fingerprintUpdate) { u.IdentifyingInformation["RouteID"] = "A↔B" }},
		{"map keys", func(u *fingerprintUpdate) {
			delete(u.IdentifyingInformation, "TripID")
			u.IdentifyingInformation["OtherID"] = "A\u0000B"
		}},
		{"timeframe", func(u *fingerprintUpdate) { u.Timeframe = "2026-12-17" }},
		{"zero trip delay", func(u *fingerprintUpdate) { delay := int32(0); u.TripDelaySeconds = &delay }},
		{"real position timestamp", func(u *fingerprintUpdate) {
			at := u.PositionRecordedAt.Add(time.Nanosecond)
			u.PositionRecordedAt = &at
		}},
		{"absent position timestamp", func(u *fingerprintUpdate) { u.PositionRecordedAt = nil }},
		{"stop order", func(u *fingerprintUpdate) { u.StopUpdates[0], u.StopUpdates[1] = u.StopUpdates[1], u.StopUpdates[0] }},
		{"stop at marker", func(u *fingerprintUpdate) { u.AtStop.StopID = "third" }},
		{"sequence", func(u *fingerprintUpdate) { u.StopUpdates[0].StopSequence = 3 }},
		{"sequence present", func(u *fingerprintUpdate) { u.StopUpdates[0].HasStopSequence = false }},
		{"path index", func(u *fingerprintUpdate) { u.StopUpdates[0].JourneyStopIndex = 3 }},
		{"path index present", func(u *fingerprintUpdate) { u.StopUpdates[0].HasJourneyStopIndex = false }},
		{"zero/absent offset", func(u *fingerprintUpdate) { u.StopUpdates[0].HasDepartureOffset = true }},
		{"arrival correction", func(u *fingerprintUpdate) {
			u.StopUpdates[0].ArrivalTime = u.StopUpdates[0].ArrivalTime.Add(time.Second)
		}},
		{"time zone preserved", func(u *fingerprintUpdate) {
			u.StopUpdates[0].ArrivalTime = u.StopUpdates[0].ArrivalTime.In(time.FixedZone("BST", 3600))
		}},
		{"departure correction", func(u *fingerprintUpdate) {
			u.StopUpdates[1].DepartureTime = u.StopUpdates[1].DepartureTime.Add(time.Second)
		}},
		{"arrival delay", func(u *fingerprintUpdate) { u.StopUpdates[0].ArrivalOffset++ }},
		{"departure delay", func(u *fingerprintUpdate) { u.StopUpdates[1].DepartureOffset++ }},
		{"stop crowding", func(u *fingerprintUpdate) { *u.StopUpdates[0].Occupancy.Percentage = 15 }},
		{"stop crowding missing", func(u *fingerprintUpdate) { u.StopUpdates[0].Occupancy.Percentage = nil }},
		{"stop crowding type", func(u *fingerprintUpdate) { u.StopUpdates[0].Occupancy.PercentageType = "Estimated" }},
		{"stop crowding timing", func(u *fingerprintUpdate) { u.StopUpdates[0].Occupancy.Timing = "Arrival" }},
		{"stop crowding status", func(u *fingerprintUpdate) { u.StopUpdates[0].Occupancy.Status = "FULL" }},
		{"wheelchair", func(u *fingerprintUpdate) { u.Occupancy.WheelchairOccupancy = 1 }},
		{"vehicle clear", func(u *fingerprintUpdate) { u.ClearVehicleOccupancy = true }},
		{"carriage clear", func(u *fingerprintUpdate) { u.ClearRailCarriageOccupancy = true }},
		{"stop clear", func(u *fingerprintUpdate) { u.StopUpdates[0].ClearOccupancy = true }},
		{"stop clear timing", func(u *fingerprintUpdate) { u.StopUpdates[0].ClearOccupancyTiming = "AtStop" }},
		{"boarding clear", func(u *fingerprintUpdate) { u.StopUpdates[0].ClearBoardingRestriction = true }},
		{"skipped", func(u *fingerprintUpdate) { u.StopUpdates[0].ExcludeForecast = true }},
		{"vehicle identity", func(u *fingerprintUpdate) { u.VehicleIdentifier = "B" }},
		{"registration", func(u *fingerprintUpdate) { u.VehicleRegistration = "" }},
		{"data enrichment", func(u *fingerprintUpdate) { u.VehicleDataProvider = "other" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := fingerprintFixture(), fingerprintFixture()
			tc.modify(b)
			compareTypedFingerprints(t, a, b, false)
		})
	}
	plain, ok := vehicletracker.TypedObservationFingerprint(fingerprintFixture(), vehicletracker.VehicleUpdateEventTypeTrip)
	location, ok2 := vehicletracker.TypedObservationFingerprint(fingerprintFixture(), vehicletracker.VehicleUpdateEventTypeLocationOnly)
	if !ok || !ok2 || plain == location {
		t.Fatal("message kind not distinguished")
	}
}

func compareTypedFingerprints(t *testing.T, a, b *fingerprintUpdate, wantEqual bool) {
	t.Helper()
	wireA, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	wireB, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(wireA, wireB) != wantEqual {
		t.Fatal("incorrect fixture wire equality")
	}
	fpA, okA := vehicletracker.TypedObservationFingerprint(a, vehicletracker.VehicleUpdateEventTypeTrip)
	fpB, okB := vehicletracker.TypedObservationFingerprint(b, vehicletracker.VehicleUpdateEventTypeTrip)
	if !okA || !okB || (fpA == fpB) != wantEqual {
		t.Fatalf("typed equality did not match wire equality: supported %t/%t", okA, okB)
	}
}

func TestTypedObservationFingerprintPreservesJSONEquivalence(t *testing.T) {
	a, b := fingerprintFixture(), fingerprintFixture()
	b.IdentifyingInformation = map[string]string{"RouteID": "A<&>B", "DirectionID": "0", "TripID": "A\u0000B"}
	b.Occupancy.DataSourceID = "not encoded"
	b.StopUpdates[0].Occupancy.VehicleID = "also not encoded"
	at := b.PositionRecordedAt.In(time.UTC)
	b.PositionRecordedAt = &at
	compareTypedFingerprints(t, a, b, true)
	compareTypedFingerprints(t, &fingerprintUpdate{}, &fingerprintUpdate{StopUpdates: []vehicletracker.VehicleLocationEventStopUpdate{}}, false)
	compareTypedFingerprints(t, &fingerprintUpdate{}, &fingerprintUpdate{ActualStopUpdates: []vehicletracker.VehicleLocationEventActualStopUpdate{}}, false)
	compareTypedFingerprints(t, &fingerprintUpdate{}, &fingerprintUpdate{IdentifyingInformation: map[string]string{}}, false)
	compareTypedFingerprints(t, &fingerprintUpdate{}, &fingerprintUpdate{Location: ctdf.Location{Coordinates: []float64{}}}, false)
	compareTypedFingerprints(t, &fingerprintUpdate{}, &fingerprintUpdate{Bearing: math.Copysign(0, -1)}, false)
	// Odd historical zone seconds are truncated in the encoded offset.
	aTime := time.Date(1900, 1, 1, 10, 0, 0, 0, time.FixedZone("odd A", 30))
	bTime := time.Date(1900, 1, 1, 10, 0, 0, 0, time.FixedZone("odd B", -15))
	compareTypedFingerprints(t, &fingerprintUpdate{PositionRecordedAt: &aTime}, &fingerprintUpdate{PositionRecordedAt: &bTime}, true)
}

func TestTypedObservationPreservesJSONFallback(t *testing.T) {
	cache := new(gtfsObservationCache)
	queue := &observationTestQueue{}
	now := time.Now()
	u := fingerprintFixture()
	event := &vehicletracker.VehicleUpdateEvent{LocalID: "malformed", MessageType: vehicletracker.VehicleUpdateEventTypeTrip, VehicleLocationUpdate: u}
	u.VehicleRegistration = "\xff"
	if _, ok := vehicletracker.TypedObservationFingerprint(u, event.MessageType); ok {
		t.Fatal("invalid UTF-8 must fall back to JSON")
	}
	if wrote, err := cache.publish(queue, "feed", event, false, true, now); !wrote || err != nil {
		t.Fatalf("first publish: %v %v", wrote, err)
	}
	u.VehicleRegistration = "\xfe" // the old JSON key sees the same replacement
	if wrote, err := cache.publish(queue, "feed", event, false, true, now); wrote || err != nil {
		t.Fatalf("legacy duplicate: %v %v", wrote, err)
	}
	u.VehicleRegistration = "�" // valid UTF-8 is rendered differently by JSON
	if wrote, err := cache.publish(queue, "feed", event, false, true, now); !wrote || err != nil {
		t.Fatalf("different JSON encoding: %v %v", wrote, err)
	}
	u.Location.Coordinates[0] = math.Inf(1)
	if wrote, err := cache.publish(queue, "feed", event, false, true, now); wrote || err == nil {
		t.Fatalf("nonfinite coordinate: %v %v", wrote, err)
	}
	u.Location.Coordinates[0] = 1
	badTime := time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
	u.PositionRecordedAt = &badTime
	if wrote, err := cache.publish(queue, "feed", event, false, true, now); wrote || err == nil {
		t.Fatalf("unencodable time: %v %v", wrote, err)
	}
	u.PositionRecordedAt = nil
	u.DetailedRailInformation = &ctdf.JourneyDetailedRail{Trains: []ctdf.RailTrain{{ID: "setup"}}}
	if _, ok := vehicletracker.TypedObservationFingerprint(u, event.MessageType); ok {
		t.Fatal("formation must fall back to JSON")
	}
	if wrote, err := cache.publish(queue, "feed", event, false, true, now); !wrote || err != nil {
		t.Fatalf("valid formation: %v %v", wrote, err)
	}
	if wrote, err := cache.publish(queue, "feed", event, false, true, now); wrote || err != nil {
		t.Fatalf("duplicate formation: %v %v", wrote, err)
	}
}

func BenchmarkObservationFingerprints(b *testing.B) {
	u := fingerprintFixture()
	b.Run("typed", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			vehicletracker.TypedObservationFingerprint(u, vehicletracker.VehicleUpdateEventTypeTrip)
		}
	})
	b.Run("json", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			wire, _ := json.Marshal(u)
			_ = sha256.Sum256(append(wire, vehicletracker.VehicleUpdateEventTypeTrip...))
		}
	})
}
