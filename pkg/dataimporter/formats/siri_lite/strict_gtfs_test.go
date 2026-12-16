package siri_lite

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/adjust/rmq/v5"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"github.com/travigo/travigo/pkg/realtime/vehicletracker"
)

type recordingQueue struct {
	rmq.Queue
	events [][]byte
}

func (q *recordingQueue) PublishBytes(events ...[]byte) error {
	q.events = append(q.events, events...)
	return nil
}

func strictDataset() datasets.DataSet {
	d := datasets.DataSet{
		Identifier: "sky-test", LinkedDataset: "no-entur-gtfs-schedule",
		CustomConfig: map[string]string{
			"requirefullsnapshot": "true", "strictgtfstrip": "true", "maxeventage": "4m",
		},
	}
	d.SupportedObjects.RealtimeJourneys = true
	return d
}

func importStrictFixture(t *testing.T, dataset datasets.DataSet, fixture string) (*recordingQueue, error) {
	t.Helper()
	q := &recordingQueue{}
	s := &SiriLite{}
	s.SetupRealtimeQueue(q)
	if err := s.ParseFile(strings.NewReader(fixture)); err != nil {
		t.Fatal(err)
	}
	_, err := s.Import(dataset, nil)
	return q, err
}

func TestStrictEstimatedTimetablePublishesFreshDatedTripsOnly(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	date := now.AddDate(0, 0, -1)
	frame := fmt.Sprintf(`"FramedVehicleJourneyRef":{"DataFrameRef":{"value":%q},"DatedVehicleJourneyRef":"SKY:ServiceJourney:4-1"},`, date.Format("2006-01-02"))
	entry := func(at time.Time, frame string) string {
		return fmt.Sprintf(`{"RecordedAtTime":%q,%s"LineRef":{"value":"SKY:Line:4"},"EstimatedCalls":{"EstimatedCall":[{"StopPointRef":{"value":"NSR:Quay:123"},"Order":4,"ExpectedArrivalTime":%q}]}}`,
			at.Format(time.RFC3339), frame, now.Add(time.Minute).Format(time.RFC3339))
	}
	payload := func(partial bool) string {
		return fmt.Sprintf(`{"Siri":{"ServiceDelivery":{"ResponseTimestamp":%q,"MoreData":%t,"EstimatedTimetableDelivery":[{"EstimatedJourneyVersionFrame":[{"EstimatedVehicleJourney":[%s,%s,%s]}]}]}}}`,
			now.Format(time.RFC3339), partial, entry(now.Add(-time.Minute), frame), entry(now.Add(-10*time.Minute), frame), entry(now, ""))
	}
	d := strictDataset()
	q, err := importStrictFixture(t, d, payload(false))
	if err != nil || len(q.events) != 1 {
		t.Fatalf("import = %v, submitted = %d, want exactly the fresh dated trip", err, len(q.events))
	}
	event, err := vehicletracker.DecodeRealtimeQueueEvent(q.events[0])
	if err != nil {
		t.Fatal(err)
	}
	u := event.VehicleLocationUpdate
	if event.MessageType != vehicletracker.VehicleUpdateEventTypeTrip || !event.RecordedAt.Equal(now.Add(-time.Minute)) ||
		u.Timeframe != date.Format("2006-01-02") ||
		u.IdentifyingInformation["TripID"] != "SKY:ServiceJourney:4-1" ||
		u.IdentifyingInformation["TripStartDate"] != date.Format("20060102") ||
		u.IdentifyingInformation["StrictGTFSTrip"] != "true" ||
		len(u.StopUpdates) != 1 || u.StopUpdates[0].StopID != "no-entur-gtfs-schedule-stop-NSR:Quay:123" || u.StopUpdates[0].JourneyStopIndex != 3 {
		t.Fatalf("unexpected queued estimate: %+v, update %+v", event, u)
	}
	q, err = importStrictFixture(t, d, payload(true))
	if err == nil || len(q.events) != 0 {
		t.Fatalf("partial response: error = %v, submitted = %d", err, len(q.events))
	}
}

func TestStrictVehicleMonitoringOnlyPublishesLocation(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	d := strictDataset()
	d.CustomConfig["locationonly"] = "true"
	payload := fmt.Sprintf(`{"Siri":{"ServiceDelivery":{"ResponseTimestamp":%q,"MoreData":false,"VehicleMonitoringDelivery":[{"VehicleActivity":[{"RecordedAtTime":%q,"MonitoredVehicleJourney":{"FramedVehicleJourneyRef":{"DataFrameRef":{"value":%q},"DatedVehicleJourneyRef":"SKY:ServiceJourney:52-1"},"VehicleLocation":{"Longitude":5.2,"Latitude":60.4},"Bearing":210.7,"Occupancy":"full","VehicleRef":{"value":"abc"},"MonitoredCall":{"StopPointRef":{"value":"NSR:Quay:123"},"ExpectedArrivalTime":%q}}}]}]}}}`,
		now.Format(time.RFC3339), now.Add(-time.Second).Format(time.RFC3339), now.Format("2006-01-02"), now.Add(time.Minute).Format(time.RFC3339))
	q, err := importStrictFixture(t, d, payload)
	if err != nil || len(q.events) != 1 {
		t.Fatalf("import = %v, submitted = %d", err, len(q.events))
	}
	event, err := vehicletracker.DecodeRealtimeQueueEvent(q.events[0])
	if err != nil {
		t.Fatal(err)
	}
	u := event.VehicleLocationUpdate
	if event.MessageType != vehicletracker.VehicleUpdateEventTypeLocationOnly || !event.RecordedAt.Equal(now.Add(-time.Second)) ||
		u.Location.Type != "Point" || u.Bearing != 210.7 || u.PositionRecordedAt != nil || u.VehicleIdentifier != "" ||
		u.Occupancy.OccupancyAvailable || u.TripDelaySeconds != nil || len(u.StopUpdates) != 0 || len(u.ActualStopUpdates) != 0 {
		t.Fatalf("unexpected queued location: %+v, update %+v", event, u)
	}
}

func TestStrictSiriFreshnessUsesImporterClock(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	d := strictDataset()
	for _, c := range []struct {
		name               string
		response, observed time.Duration
		wantErr            bool
		wantEvents         int
	}{
		{"cached response", -15 * time.Minute, -15 * time.Minute, true, 0},
		{"fresh response but old observation", -3 * time.Minute, -5 * time.Minute, false, 0},
		{"future response", 2 * time.Minute, 2 * time.Minute, true, 0},
		{"future observation despite allowed response skew", 35 * time.Second, 80 * time.Second, false, 0},
		{"small allowed skew", 15 * time.Second, 20 * time.Second, false, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			payload := strictEstimatedFixture(now, now.Add(c.response), now.Add(c.observed), "", "")
			q, err := importStrictFixture(t, d, payload)
			if (err != nil) != c.wantErr || len(q.events) != c.wantEvents {
				t.Fatalf("error = %v, events = %d; want error %v, %d events", err, len(q.events), c.wantErr, c.wantEvents)
			}
		})
	}
}

func strictEstimatedFixture(now, response, recorded time.Time, tripFlags, callFlags string) string {
	return fmt.Sprintf(`{"Siri":{"ServiceDelivery":{"ResponseTimestamp":%q,"EstimatedTimetableDelivery":[{"EstimatedJourneyVersionFrame":[{"EstimatedVehicleJourney":[{%s"RecordedAtTime":%q,"FramedVehicleJourneyRef":{"DataFrameRef":{"value":%q},"DatedVehicleJourneyRef":"SKY:ServiceJourney:4-1"},"EstimatedCalls":{"EstimatedCall":[{%s"StopPointRef":{"value":"NSR:Quay:123"},"Order":4,"ExpectedArrivalTime":%q},{"StopPointRef":{"value":"NSR:Quay:456"},"Order":5,"ExpectedArrivalTime":%q}]}}]}]}]}}}`,
		response.Format(time.RFC3339), tripFlags, recorded.Format(time.RFC3339), now.Format("2006-01-02"), callFlags,
		now.Add(time.Minute).Format(time.RFC3339), now.Add(3*time.Minute).Format(time.RFC3339))
}

func TestStrictSiriNeverPublishesCancelledForecasts(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	d := strictDataset()
	q, err := importStrictFixture(t, d, strictEstimatedFixture(now, now, now, `"Cancellation":true,`, ""))
	if err != nil || len(q.events) != 0 {
		t.Fatalf("cancelled journey: error = %v, events = %d", err, len(q.events))
	}
	for _, flag := range []string{`"Cancellation":true,`, `"DepartureStatus":"cancelled",`} {
		q, err = importStrictFixture(t, d, strictEstimatedFixture(now, now, now, "", flag))
		if err != nil || len(q.events) != 1 {
			t.Fatalf("cancelled call: error = %v, events = %d", err, len(q.events))
		}
		ev, err := vehicletracker.DecodeRealtimeQueueEvent(q.events[0])
		if err != nil {
			t.Fatal(err)
		}
		if calls := ev.VehicleLocationUpdate.StopUpdates; len(calls) != 1 || calls[0].StopID != "no-entur-gtfs-schedule-stop-NSR:Quay:456" || calls[0].JourneyStopIndex != 4 {
			t.Fatalf("unaffected call missing or cancelled call retained: %+v", calls)
		}
	}
}

func TestStrictSIRILifecycleWire(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	d := strictDataset()
	d.CustomConfig["cancellationlifecycle"] = "true"
	for _, tc := range []struct {
		name, trip, call, wantTrip, wantCall, wantDeparture string
	}{
		{"whole cancellation", `"Cancellation":true,`, "", vehicletracker.SIRICancelled, "", ""},
		{"whole reinstatement", `"Cancellation":false,`, "", vehicletracker.SIRIReinstated, "", ""},
		{"full call cancellation", "", `"Cancellation":true,`, "", vehicletracker.SIRICancelled, ""},
		{"explicit false reinstates", "", `"Cancellation":false,`, "", vehicletracker.SIRIReinstated, ""},
		{"directional cancellation not whole-call cancellation", "", `"Cancellation":false,"DepartureStatus":"cancelled",`, "", vehicletracker.SIRIReinstated, vehicletracker.SIRICancelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, err := importStrictFixture(t, d, strictEstimatedFixture(now, now, now, tc.trip, tc.call))
			if err != nil || len(q.events) != 1 {
				t.Fatalf("import: %v, events=%d", err, len(q.events))
			}
			event, err := vehicletracker.DecodeRealtimeQueueEvent(q.events[0])
			if err != nil {
				t.Fatal(err)
			}
			u := event.VehicleLocationUpdate
			ref := "no-entur-gtfs-schedule-stop-NSR:Quay:123"
			if u.IdentifyingInformation[vehicletracker.SIRILifecycle] != "true" ||
				u.IdentifyingInformation[vehicletracker.SIRIJourneyCancellation] != tc.wantTrip ||
				u.IdentifyingInformation[vehicletracker.SIRICallCancellationKey(ref, 3)] != tc.wantCall ||
				u.IdentifyingInformation[vehicletracker.SIRIDepartureCancellationKey(ref, 3)] != tc.wantDeparture {
				t.Fatalf("incorrect queue metadata: %v", u.IdentifyingInformation)
			}
			if tc.wantTrip == vehicletracker.SIRICancelled && len(u.StopUpdates) != 0 {
				t.Fatal("cancelled journey emitted positive stop updates")
			}
			for _, call := range u.StopUpdates {
				if call.StopID == ref && tc.wantCall == vehicletracker.SIRICancelled &&
					(!call.ArrivalTime.IsZero() || !call.DepartureTime.IsZero()) {
					t.Fatal("cancelled call emitted a forecast")
				}
			}
		})
	}
}

func TestStrictSIRIRecoversOldCancellationWithoutForecasts(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	d := strictDataset()
	d.CustomConfig["cancellationlifecycle"] = "true"
	from := now.Add(-2 * time.Hour)
	q, err := importStrictFixture(t, d, strictEstimatedFixture(now, now, from, "", `"Cancellation":true,`))
	if err != nil || len(q.events) != 1 {
		t.Fatalf("older cancellation: error=%v, submitted=%d", err, len(q.events))
	}
	event, err := vehicletracker.DecodeRealtimeQueueEvent(q.events[0])
	if err != nil {
		t.Fatal(err)
	}
	u := event.VehicleLocationUpdate
	if !event.RecordedAt.Equal(from) || u.IdentifyingInformation[vehicletracker.SIRICancellationOnly] != "true" ||
		len(u.StopUpdates) != 1 || !u.StopUpdates[0].ArrivalTime.IsZero() || !u.StopUpdates[0].DepartureTime.IsZero() ||
		len(u.ActualStopUpdates) != 0 || u.Location.Type != "" {
		t.Fatalf("old cancellation acquired fresh timing: %+v, %+v", event, u)
	}
	q, err = importStrictFixture(t, d, strictEstimatedFixture(now, now, from, `"Cancellation":false,`, `"Cancellation":false,`))
	if err != nil || len(q.events) != 0 {
		t.Fatalf("stale positive data: error=%v, submitted=%d", err, len(q.events))
	}
	q, err = importStrictFixture(t, d, strictEstimatedFixture(now, now, now.Add(-49*time.Hour), `"Cancellation":true,`, ""))
	if err != nil || len(q.events) != 0 {
		t.Fatalf("unbounded old cancellation: error=%v, submitted=%d", err, len(q.events))
	}
}
