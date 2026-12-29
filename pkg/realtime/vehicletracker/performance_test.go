package vehicletracker

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/realtime/journeyperformance"
	"github.com/travigo/travigo/pkg/redis_client"
)

func TestPerformanceEvidence(t *testing.T) {
	setupIdentificationTestRedis(t)
	now := time.Date(2026, 7, 1, 11, 5, 0, 0, time.UTC)
	point := ctdf.Location{Type: "Point", Coordinates: []float64{0.005, 51}}
	j := &ctdf.Journey{PrimaryIdentifier: "trip", ServiceRef: "route", DepartureTimezone: "Europe/London", Calls: []ctdf.JourneyCall{
		{Start: true, StopRef: "a", Departure: time.Date(0, 1, 1, 12, 0, 0, 0, time.UTC)},
		{End: true, StopRef: "b", Stop: &ctdf.Stop{Location: &point}, Arrival: time.Date(0, 1, 1, 12, 10, 0, 0, time.UTC), HasGTFSStopSequence: true, GTFSStopSequence: 12},
	}}
	cached := &cachedTrackedJourney{Journey: j, journeyID: "trip", StopKeys: journeyDestinationKeys(j), StopOccurrences: journeyStopOccurrences(j), GTFSStopSequences: journeyGTFSStopSequences(j), matching: journeyView{journey: j, expires: time.Now().Add(time.Hour)}}
	consumer := &BatchConsumer{trackedJourneyCache: &trackedJourneyCache{journeyCache: map[string]*cachedTrackedJourney{"trip": cached}}}
	u := &VehicleLocationUpdate{Timeframe: "2026-07-01"}
	event := &VehicleUpdateEvent{SourceType: "GTFS-RT", RecordedAt: now, VehicleLocationUpdate: u}
	record := func() { consumer.recordVehicleArrival("trip", event, cached) }
	u.StopUpdates = []VehicleLocationEventStopUpdate{{StopID: "b"}}
	record()
	u.StopUpdates[0].ArrivalTime = now.Add(-time.Minute)
	record()
	u.StopUpdates[0].ArrivalTime = time.Time{}
	u.StopUpdates[0].HasArrivalOffset = true
	u.StopUpdates[0].ArrivalOffset = 120
	record()
	u.StopUpdates = nil
	delay := int32(60)
	u.TripDelaySeconds = &delay
	record()
	u.TripDelaySeconds = nil
	u.Location = point
	record()
	u.PositionRecordedAt = &now
	record()
	u.AtStop = &VehicleLocationEventStopUpdate{StopID: "b", HasStopSequence: true, StopSequence: 13}
	record()
	u.AtStop.StopSequence = 12
	record()
	entries, err := redis_client.Client.XRange(context.Background(), journeyperformance.ObservationStream, "-", "+").Result()
	if err != nil || len(entries) != 4 {
		t.Fatalf("expected forecast, GPS and at-stop records: %d %v", len(entries), err)
	}
	for i, want := range []string{journeyperformance.EvidenceForecast, journeyperformance.EvidenceForecast, journeyperformance.EvidenceGPS, journeyperformance.EvidenceAtStop} {
		var obs journeyperformance.Observation
		if err := json.Unmarshal([]byte(entries[i].Values["observation"].(string)), &obs); err != nil {
			t.Fatal(err)
		}
		if obs.EvidenceClass != want || obs.CallIndex != 1 || obs.ServiceID != "route" || i < 2 && obs.ActualAt.Sub(obs.ScheduledAt) != time.Duration(2-i)*time.Minute {
			t.Fatalf("unexpected observation %+v", obs)
		}
	}
	j.Calls = append(j.Calls, j.Calls[1])
	j.Calls[1].End = false
	if (journeyView{journey: j}).nearbyArrival(point) != -1 {
		t.Fatal("ambiguous GPS match")
	}
}

func TestArrivalDoesNotLoadGeometry(t *testing.T) {
	setupIdentificationTestRedis(t)
	now := time.Now().UTC().Truncate(time.Second)
	point := ctdf.Location{Type: "Point", Coordinates: []float64{0.005, 51}}
	clock := time.Date(0, 1, 1, now.Hour(), now.Minute(), now.Second(), 0, time.UTC)
	j := &ctdf.Journey{PrimaryIdentifier: "bus", ServiceRef: "route", DepartureTimezone: "UTC", TrackRef: "not-loaded", Calls: []ctdf.JourneyCall{
		{Start: true, StopRef: "A", Departure: clock.Add(-time.Minute)}, {End: true, StopRef: "B", Stop: &ctdf.Stop{Location: &point}, Arrival: clock},
	}}
	entry := &cachedTrackedJourney{Journey: j, StopKeys: journeyDestinationKeys(j), StopOccurrences: journeyStopOccurrences(j)}
	consumer := &BatchConsumer{trackedJourneyCache: &trackedJourneyCache{journeyCache: map[string]*cachedTrackedJourney{"bus": entry}}}
	event := &VehicleUpdateEvent{RecordedAt: now, SourceType: "GTFS-RT", MessageType: VehicleUpdateEventTypeLocationOnly, VehicleLocationUpdate: &VehicleLocationUpdate{Timeframe: now.Format(ctdf.YearMonthDayFormat), Location: point, PositionRecordedAt: &now}}
	if err := consumer.updateRealtimeJourneyLocationOnly("bus", event); err != nil {
		t.Fatal(err)
	}
	if !entry.matching.stopsOnly || redis_client.Client.XLen(t.Context(), journeyperformance.ObservationStream).Val() != 1 {
		t.Fatal("expected location-only evidence without track lookup")
	}
	// A normal trip may also contribute arrival evidence without ever
	// entering GPS matching (for example when the fix is stale).
	entry.matching = journeyView{}
	event.MessageType = VehicleUpdateEventTypeTrip
	consumer.recordVehicleArrival("bus", event, entry)
	if !entry.matching.stopsOnly || redis_client.Client.XLen(t.Context(), journeyperformance.ObservationStream).Val() != 2 {
		t.Fatal("expected GPS evidence without track lookup")
	}
}
