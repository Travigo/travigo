package journeyperformance

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/redis_client"
)

func timezonePerformanceRun(zone, date string, fromH, fromM, toH, toM int) *ctdf.RealtimeJourney {
	serviceDate, err := time.Parse("2006-01-02", date)
	if err != nil {
		panic(err)
	}
	// The value is a service-date label, not an instant to shift into the
	// operating zone. A UTC clock near midnight makes that distinction visible.
	return &ctdf.RealtimeJourney{
		JourneyRunDate: serviceDate.Add(23 * time.Hour),
		Service: &ctdf.Service{
			PrimaryIdentifier: "service", OperatorRef: "operator", TransportType: ctdf.TransportTypeRail,
		},
		Journey: &ctdf.Journey{
			PrimaryIdentifier: "daily", DepartureTimezone: zone,
			Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{
				OriginStopRef: "start", DestinationStopRef: "terminal",
				OriginDepartureTime:    time.Date(0, 1, 1, fromH, fromM, 0, 0, time.UTC),
				DestinationArrivalTime: time.Date(0, 1, 1, toH, toM, 0, 0, time.UTC),
			}),
		},
	}
}

func TestTimezoneObservationWireParity(t *testing.T) {
	testCases := []struct {
		name, zone, date       string
		fromH, fromM, toH, toM int
		scheduled              string
		provider               *time.Location
	}{
		{"spring transition", "Europe/Berlin", "2026-03-29", 1, 50, 3, 20, "2026-03-29T01:20:00Z", time.UTC},
		{"fall transition", "Europe/Berlin", "2026-10-25", 1, 45, 3, 20, "2026-10-25T02:20:00Z", time.UTC},
		{"fall fold", "Europe/Berlin", "2026-10-25", 1, 45, 2, 20, "2026-10-25T01:20:00Z", time.UTC},
		{"overnight", "Europe/Berlin", "2026-01-14", 23, 40, 0, 25, "2026-01-14T23:25:00Z", time.UTC},
		{"half-hour zone", "Asia/Kolkata", "2026-01-14", 8, 0, 9, 20, "2026-01-14T03:50:00Z", time.UTC},
		{"blank provider fallback", "", "2026-01-14", 8, 0, 9, 20, "2026-01-14T00:50:00Z", time.FixedZone("Provider", 8*3600+30*60)},
		{"invalid provider fallback", "Invalid/Performance-Test", "2026-01-14", 8, 0, 9, 20, "2026-01-14T00:50:00Z", time.FixedZone("Provider", 8*3600+30*60)},
		{"UTC ignores provider fallback", "UTC", "2026-01-14", 8, 0, 9, 20, "2026-01-14T09:20:00Z", time.FixedZone("Provider", 8*3600+30*60)},
	}

	server := miniredis.RunT(t)
	previous := redis_client.Client
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	redis_client.Client = client
	defer func() {
		redis_client.Client = previous
		_ = client.Close()
	}()

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			run := timezonePerformanceRun(tc.zone, tc.date, tc.fromH, tc.fromM, tc.toH, tc.toM)
			at, err := time.Parse(time.RFC3339, tc.scheduled)
			if err != nil {
				t.Fatal(err)
			}
			observedAt := at.Add(3 * time.Minute).In(tc.provider)
			recordedAt := at.Add(time.Second)
			rev := at.Add(-time.Second)
			obs, ok := NewActualObservation(run, 1, EventArrival, observedAt, "fixture", "timezone", "confirmed", "revision", rev, recordedAt)
			if !ok || obs.RunID != "daily:"+tc.date || obs.ServiceDate != tc.date || !obs.ScheduledAt.Equal(at) || obs.ActualAt.Sub(obs.ScheduledAt) != 3*time.Minute {
				t.Fatalf("scheduled time or identity changed: %+v", obs)
			}
			if err := Enqueue(t.Context(), obs); err != nil {
				t.Fatal(err)
			}
			forecast, ok := NewArrivalEstimate(run, 1, observedAt, recordedAt, "fixture", "timezone", EvidenceForecast)
			if !ok || !forecast.ScheduledAt.Equal(obs.ScheduledAt) || forecast.RunID != obs.RunID {
				t.Fatalf("forecast differs from actual date attribution: %+v", forecast)
			}
			if err := Enqueue(t.Context(), forecast); err != nil {
				t.Fatal(err)
			}
		})
	}
	// Compare every field on the actual Redis stream entry against the
	// production e40047d baseline, not just the scheduled-at fields above.
	msgs, err := client.XRange(t.Context(), ObservationStream, "-", "+").Result()
	if err != nil || len(msgs) != 2*len(testCases) {
		t.Fatalf("read %d stream observations: %v", len(msgs), err)
	}
	hash := sha256.New()
	for _, msg := range msgs {
		wire, ok := msg.Values["observation"].(string)
		if !ok || !json.Valid([]byte(wire)) {
			t.Fatalf("invalid wire observation: %v", msg.Values)
		}
		fmt.Fprintln(hash, wire)
	}
	const baseline = "0f03d7629d747136c16878aa28f892ad09aad3d33facb0fa8400d7b1a748981c"
	got := fmt.Sprintf("%x", hash.Sum(nil))
	if got != baseline {
		t.Fatalf("stream observation digest = %s, baseline %s", got, baseline)
	}
}

var timezoneBenchmarkObservation Observation

func BenchmarkTimezoneObservation(b *testing.B) {
	run := &ctdf.RealtimeJourney{
		JourneyRunDate: time.Date(2026, 4, 14, 23, 0, 0, 0, time.UTC),
		Journey:        &ctdf.Journey{PrimaryIdentifier: "bench", DepartureTimezone: "Europe/Berlin"},
	}
	legs := make([]*ctdf.JourneyPathItem, 24)
	start := time.Date(0, 1, 1, 8, 0, 0, 0, time.UTC)
	for i := range legs {
		legs[i] = &ctdf.JourneyPathItem{
			OriginStopRef: fmt.Sprint(i), DestinationStopRef: fmt.Sprint(i + 1),
			OriginDepartureTime:    start.Add(time.Duration(i) * time.Minute),
			DestinationArrivalTime: start.Add(time.Duration(i+1) * time.Minute),
		}
	}
	run.Journey.Calls = ctdf.JourneyCallsFromLegs(legs...)
	at := time.Date(2026, 4, 14, 6, 26, 0, 0, time.UTC)
	b.ReportAllocs()
	for b.Loop() {
		observation, ok := NewActualObservation(run, 24, EventArrival, at, "fixture", "bench", "confirmed", "", time.Time{}, at)
		if !ok {
			b.Fatal("invalid benchmark observation")
		}
		timezoneBenchmarkObservation = observation
	}
}

func TestObservationAckRetainsServiceHistory(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer client.Close()
	ctx := t.Context()
	if err := client.XGroupCreateMkStream(ctx, ObservationStream, consumerGroup, "0").Err(); err != nil {
		t.Fatal(err)
	}
	key := ObservedServicesKey("station")
	for _, expiry := range []int64{500, 400} {
		id, err := client.XAdd(ctx, &redis.XAddArgs{Stream: ObservationStream, Values: map[string]any{"example": "value"}}).Result()
		if err != nil {
			t.Fatal(err)
		}
		if err = client.XReadGroup(ctx, &redis.XReadGroupArgs{Group: consumerGroup, Consumer: "worker", Streams: []string{ObservationStream, ">"}}).Err(); err != nil {
			t.Fatal(err)
		}
		if err = acknowledgeObservationScript.Run(ctx, client, []string{ObservationStream, key}, consumerGroup, id, "worker", "route", expiry, 100).Err(); err != nil {
			t.Fatal(err)
		}
	}
	if score := client.ZScore(ctx, key, "route").Val(); score != 500 || server.TTL(key) <= 0 || client.XLen(ctx, ObservationStream).Val() != 0 {
		t.Fatalf("history score %v", score)
	}
}
