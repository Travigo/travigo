package siri_vm

import (
	"strings"
	"testing"
	"time"

	"github.com/adjust/rmq/v5"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"github.com/travigo/travigo/pkg/realtime/vehicletracker"
)

func TestVehicleUpdatePreservesSIRIJourneyReferencesAndEmptyStops(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	activity := &VehicleActivity{RecordedAtTime: now.Format(time.RFC3339Nano), MonitoredVehicleJourney: &MonitoredVehicleJourney{
		LineRef: "route-1", OperatorRef: "ABC", VehicleJourneyRef: "raw-vj",
		OriginRef: "  ", DestinationRef: "gb-atco-12345678901",
	}}
	activity.MonitoredVehicleJourney.FramedVehicleJourneyRef.DataFrameRef = now.Format("2006-01-02")
	activity.MonitoredVehicleJourney.FramedVehicleJourneyRef.DatedVehicleJourneyRef = "dated-vj"
	activity.Extensions.VehicleJourney.Operational.TicketMachine.JourneyCode = "00042:1"
	event := vehicleUpdate(activity, datasets.DataSet{}, &ctdf.DataSourceReference{DatasetID: "feed"})
	if event == nil {
		t.Fatal("vehicle update was dropped")
	}
	info := event.VehicleLocationUpdate.IdentifyingInformation
	if info["VehicleJourneyRef"] != "raw-vj" || info["DatedVehicleJourneyRef"] != "dated-vj" || info["TicketMachineJourneyCode"] != "00042:1" {
		t.Fatalf("journey identifiers were conflated or lost: %#v", info)
	}
	if info["OriginRef"] != "" || info["DestinationRef"] != "gb-atco-12345678901" {
		t.Fatalf("stop refs = %q, %q; want empty and one normalized ref", info["OriginRef"], info["DestinationRef"])
	}
	if !strings.Contains(event.LocalID, "dated-vj") || !strings.Contains(event.LocalID, "raw-vj") {
		t.Fatalf("local journey key omits one SIRI reference: %q", event.LocalID)
	}
	activity.MonitoredVehicleJourney.DestinationAimedArrivalTime = now.Add(time.Hour).Format(time.RFC3339)
	withArrival := vehicleUpdate(activity, datasets.DataSet{}, &ctdf.DataSourceReference{DatasetID: "feed"})
	if withArrival.LocalID == event.LocalID {
		t.Fatal("aimed arrival reused the observation and mapping key for a missing arrival")
	}
	if event.RecordedAt.Nanosecond() != 0 || event.RecordedAt.Location() != time.UTC {
		t.Fatalf("RFC3339 timestamp parse = %s", event.RecordedAt)
	}
}

func TestSIRIDateTimeAndStopRefNormalization(t *testing.T) {
	for _, value := range []string{
		"2026-11-30T10:15:30Z",
		"2026-11-30T10:15:30.123456789+00:00",
	} {
		if _, err := parseSiriDateTime(value); err != nil {
			t.Errorf("parseSiriDateTime(%q): %v", value, err)
		}
	}
	for input, want := range map[string]string{
		"":                      "",
		"  ":                    "",
		"gb-atco-":              "",
		"12345678901":           "gb-atco-12345678901",
		"gb-atco-12345678901":   "gb-atco-12345678901",
		" gb-atco-12345678901 ": "gb-atco-12345678901",
	} {
		if got := formatGBStopRef(input); got != want {
			t.Errorf("formatGBStopRef(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestObservationBatchPreservesChangesAndPublishesLatestPosition(t *testing.T) {
	now := time.Now().UTC()
	makeEvent := func(recordedAt time.Time, longitude float64, occupancy int, timestamp string) *vehicletracker.VehicleUpdateEvent {
		return &vehicletracker.VehicleUpdateEvent{
			LocalID: now.String(), SourceType: "siri-vm", MessageType: vehicletracker.VehicleUpdateEventTypeTrip,
			RecordedAt: recordedAt,
			DataSource: &ctdf.DataSourceReference{DatasetID: "feed", Timestamp: timestamp},
			VehicleLocationUpdate: &vehicletracker.VehicleLocationUpdate{
				Location:  ctdf.Location{Type: "Point", Coordinates: []float64{longitude, 51}},
				Occupancy: ctdf.RealtimeJourneyOccupancy{TotalPercentageOccupancy: occupancy},
			},
		}
	}

	batch := observationBatch{latest: make(map[observationRun]int)}
	queue := rmq.NewTestQueue("realtime")
	add := func(event *vehicletracker.VehicleUpdateEvent) {
		t.Helper()
		if err := batch.add(event); err != nil {
			t.Fatal(err)
		}
	}
	add(makeEvent(now, 1, 10, "first"))
	add(makeEvent(now.Add(time.Second), 2, 10, "first"))
	add(makeEvent(now, 1, 10, "first")) // Out of order, same observation fields.
	add(makeEvent(now.Add(2*time.Second), 3, 20, "first"))
	if err := batch.flush(queue); err != nil {
		t.Fatal(err)
	}

	// A later poll can repeat the last observation with a new import timestamp.
	add(makeEvent(now.Add(2*time.Second), 3, 20, "second"))
	if err := batch.flush(queue); err != nil {
		t.Fatal(err)
	}
	if len(queue.LastDeliveries) != 2 || batch.repeated != 1 || batch.replaced != 2 {
		t.Fatalf("published=%d repeated=%d replaced=%d, want 2, 1, 2", len(queue.LastDeliveries), batch.repeated, batch.replaced)
	}
	for i, payload := range queue.LastDeliveries {
		event, err := vehicletracker.DecodeRealtimeQueueEvent([]byte(payload))
		if err != nil {
			t.Fatal(err)
		}
		wantLongitude := float64(i + 2)
		wantOccupancy := (i + 1) * 10
		if event.SubmittedAt.IsZero() || event.DataSource.Timestamp != "first" ||
			event.VehicleLocationUpdate.Location.Coordinates[0] != wantLongitude ||
			event.VehicleLocationUpdate.Occupancy.TotalPercentageOccupancy != wantOccupancy {
			t.Fatalf("unexpected queued event: %s", payload)
		}
	}
}

func TestSiriVMStreamSkipsStaleJourneyAndRetainsFreshExtensions(t *testing.T) {
	now := time.Now().UTC()
	stale := now.Add(-time.Hour).Format(time.RFC3339)
	fresh := now.Format(time.RFC3339)
	xml := "<Siri><VehicleActivity><RecordedAtTime>" + stale + "</RecordedAtTime><MonitoredVehicleJourney><Bearing>invalid</Bearing></MonitoredVehicleJourney></VehicleActivity><VehicleActivity><MonitoredVehicleJourney><DestinationAimedArrivalTime>" + fresh + "</DestinationAimedArrivalTime><VehicleRef>123</VehicleRef><VehicleLocation><Longitude>1</Longitude><Latitude>52</Latitude></VehicleLocation></MonitoredVehicleJourney><RecordedAtTime>" + fresh + "</RecordedAtTime><Extensions><VehicleJourney><SeatedCapacity>50</SeatedCapacity><SeatedOccupancy>30</SeatedOccupancy></VehicleJourney></Extensions></VehicleActivity></Siri>"
	dataset := datasets.DataSet{Identifier: t.Name()}
	dataset.SupportedObjects.RealtimeJourneys = true
	q := rmq.NewTestQueue("test")
	_, err := (&SiriVM{queue: q, reader: strings.NewReader(xml)}).Import(dataset, &ctdf.DataSourceReference{DatasetID: t.Name()})
	if err != nil || len(q.LastDeliveries) != 1 {
		t.Fatalf("got %d deliveries: %v", len(q.LastDeliveries), err)
	}
	event, err := vehicletracker.DecodeRealtimeQueueEvent([]byte(q.LastDeliveries[0]))
	if err != nil || event.VehicleLocationUpdate.Occupancy.SeatedOccupancy != 30 || event.VehicleLocationUpdate.VehicleIdentifier != "123" {
		t.Fatal(event, err)
	}
	if got := event.VehicleLocationUpdate.IdentifyingInformation["DestinationAimedArrivalTime"]; got != fresh {
		t.Fatalf("queued destination aimed arrival = %q, want %q", got, fresh)
	}
}
