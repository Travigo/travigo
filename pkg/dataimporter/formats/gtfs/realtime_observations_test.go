package gtfs

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	gtfsrt "github.com/MobilityData/gtfs-realtime-bindings/golang/gtfs"
	"github.com/adjust/rmq/v5"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"github.com/travigo/travigo/pkg/realtime/vehicledataprovider/dvlaves"
	"github.com/travigo/travigo/pkg/realtime/vehicletracker"
	"google.golang.org/protobuf/proto"
)

type observationTestQueue struct {
	rmq.Queue
	err       error
	published vehicletracker.VehicleUpdateEvent
}

func (q *observationTestQueue) PublishBytes(payloads ...[]byte) error {
	if q.err != nil {
		return q.err
	}
	event, err := vehicletracker.DecodeRealtimeQueueEvent(payloads[0])
	if err != nil {
		return err
	}
	q.published = *event
	return nil
}

func TestGTFSObservationDeduplication(t *testing.T) {
	cache := new(gtfsObservationCache)
	queue := &observationTestQueue{}
	start := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	event := vehicletracker.VehicleUpdateEvent{
		MessageType: vehicletracker.VehicleUpdateEventTypeTrip,
		LocalID:     "trip",
		DataSource:  &ctdf.DataSourceReference{DatasetID: "feed", Timestamp: "first poll"},
		RecordedAt:  start,
		VehicleLocationUpdate: &vehicletracker.VehicleLocationUpdate{
			Timeframe:   "2026-11-15",
			StopUpdates: []vehicletracker.VehicleLocationEventStopUpdate{{StopID: "stop", ArrivalOffset: 15}},
		},
	}
	publish := func(dataset string, elapsed time.Duration, sourceTime, deduplicate, want bool) {
		t.Helper()
		now := start.Add(elapsed)
		got, err := cache.publish(queue, dataset, &event, sourceTime, deduplicate, now)
		if err != nil || got != want {
			t.Fatalf("publish at %v = %v, %v, want %v", elapsed, got, err, want)
		}
		if got && (!queue.published.SubmittedAt.Equal(now) || !queue.published.RecordedAt.Equal(event.RecordedAt) ||
			queue.published.VehicleLocationUpdate.StopUpdates[0].ArrivalOffset != event.VehicleLocationUpdate.StopUpdates[0].ArrivalOffset) {
			t.Fatalf("unexpected payload: %+v", queue.published)
		}
	}
	publish("feed", 0, false, true, true)
	event.RecordedAt = start.Add(2 * time.Minute)
	event.DataSource.Timestamp = "second poll"
	publish("feed", 2*time.Minute, false, true, false)
	publish("other feed", 2*time.Minute, false, true, true)
	event.RecordedAt = start.Add(4 * time.Minute)
	// Earliest due time is just after three minutes; unchanged data
	// should not refresh synchronously for every trip.
	publish("feed", 3*time.Minute, false, true, false)
	event.RecordedAt = start.Add(5 * time.Minute)
	publish("feed", 5*time.Minute, false, true, true)

	// Run the remaining cases after the window has refreshed.
	start = start.Add(5 * time.Minute)

	event.VehicleLocationUpdate.StopUpdates[0].ArrivalOffset++
	publish("feed", 70*time.Second, false, true, true)
	publish("feed", 80*time.Second, false, false, true)
	publish("feed", 81*time.Second, false, false, true)
	publish("feed", 82*time.Second, false, true, true)

	publish("feed", 90*time.Second, true, true, true)
	publish("feed", 91*time.Second, true, true, false)
	event.RecordedAt = event.RecordedAt.Add(time.Second)
	publish("feed", 92*time.Second, true, true, true)

	event.VehicleLocationUpdate.StopUpdates[0].ArrivalOffset++
	queue.err = errors.New("queue unavailable")
	if written, err := cache.publish(queue, "feed", &event, true, true, start.Add(93*time.Second)); written || !errors.Is(err, queue.err) {
		t.Fatalf("failed publish = %v, %v", written, err)
	}
	queue.err = nil
	publish("feed", 94*time.Second, true, true, true)
}

func TestGTFSRealtimeImportInterleavedObservations(t *testing.T) {
	dataset := datasets.DataSet{Identifier: t.Name(), LinkedDataset: "schedule"}
	dataset.SupportedObjects.RealtimeJourneys = true
	datasource := &ctdf.DataSourceReference{DatasetID: dataset.Identifier}
	queue := rmq.NewTestQueue("realtime-queue")
	now := time.Now()
	trip := &gtfsrt.TripDescriptor{TripId: proto.String("trip"), StartDate: proto.String(now.Format("20060102"))}
	position := &gtfsrt.VehiclePosition{
		Trip: trip, Timestamp: proto.Uint64(uint64(now.Unix())),
		Position: &gtfsrt.Position{Latitude: proto.Float32(51), Longitude: proto.Float32(0.1)},
	}
	malformed := &gtfsrt.VehiclePosition{
		Trip:     &gtfsrt.TripDescriptor{TripId: proto.String("bad")},
		Position: &gtfsrt.Position{Latitude: proto.Float32(float32(math.NaN())), Longitude: proto.Float32(0.1)},
	}
	feed := &gtfsrt.FeedMessage{
		Header: &gtfsrt.FeedHeader{GtfsRealtimeVersion: proto.String("2.0")},
		Entity: []*gtfsrt.FeedEntity{
			{Id: proto.String("malformed"), Vehicle: malformed},
			{Id: proto.String("position"), Vehicle: position},
			{Id: proto.String("prediction"), TripUpdate: &gtfsrt.TripUpdate{
				Trip: trip,
				StopTimeUpdate: []*gtfsrt.TripUpdate_StopTimeUpdate{{
					StopId: proto.String("stop"), Arrival: &gtfsrt.TripUpdate_StopTimeEvent{Delay: proto.Int32(60)},
				}},
			}},
		},
	}
	run := func(want int) {
		t.Helper()
		raw, err := proto.Marshal(feed)
		if err != nil {
			t.Fatal(err)
		}
		importer := Realtime{reader: bytes.NewReader(raw), queue: queue}
		if _, err = importer.Import(dataset, datasource); err != nil {
			t.Fatal(err)
		}
		if got := len(queue.LastDeliveries); got != want {
			t.Fatalf("submitted %d total updates, want %d", got, want)
		}
	}
	run(2)
	run(2)
	position.Timestamp = proto.Uint64(position.GetTimestamp() + 1)
	position.Position.Longitude = proto.Float32(0.2)
	// A newer GPS update can replace predictions, so submit them again.
	run(4)
}

func TestGTFSObservationOnlyFullNonDeletedSnapshotsCanDeduplicate(t *testing.T) {
	dataset := datasets.DataSet{Identifier: t.Name(), LinkedDataset: "schedule"}
	dataset.SupportedObjects.RealtimeJourneys = true
	datasource := &ctdf.DataSourceReference{DatasetID: dataset.Identifier}
	queue := &observationCountQueue{}
	feed := &gtfsrt.FeedMessage{
		Header: &gtfsrt.FeedHeader{GtfsRealtimeVersion: proto.String("2.0")},
		Entity: []*gtfsrt.FeedEntity{{
			Id: proto.String("trip"),
			TripUpdate: &gtfsrt.TripUpdate{
				Trip: &gtfsrt.TripDescriptor{TripId: proto.String("trip"), StartDate: proto.String("20261216")},
				StopTimeUpdate: []*gtfsrt.TripUpdate_StopTimeUpdate{{
					StopId: proto.String("stop"), Arrival: &gtfsrt.TripUpdate_StopTimeEvent{Delay: proto.Int32(60)},
				}},
			},
		}},
	}
	run := func(want int) {
		t.Helper()
		raw, err := proto.Marshal(feed)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := (&Realtime{reader: bytes.NewReader(raw), queue: queue}).Import(dataset, datasource); err != nil {
			t.Fatal(err)
		}
		if queue.published != want {
			t.Fatalf("sent %d, wanted %d", queue.published, want)
		}
	}
	run(1)
	run(1)
	feed.Header.Incrementality = gtfsrt.FeedHeader_DIFFERENTIAL.Enum()
	run(2)
	run(3)
	feed.Header.Incrementality = gtfsrt.FeedHeader_FULL_DATASET.Enum()
	feed.Entity[0].IsDeleted = proto.Bool(true)
	run(4)
	run(5)
}

func TestBODSGTFSRealtimePublishesRegistrationForJourneyCreation(t *testing.T) {
	const plate = "AB24XYZ"
	now := time.Now()
	trip := func(startTime string) *gtfsrt.TripDescriptor {
		return &gtfsrt.TripDescriptor{
			TripId: proto.String("trip"), StartDate: proto.String(now.Format("20060102")), StartTime: proto.String(startTime),
		}
	}
	position := func(run, vehicleID, registration string) *gtfsrt.FeedEntity {
		return &gtfsrt.FeedEntity{
			Id: proto.String(vehicleID),
			Vehicle: &gtfsrt.VehiclePosition{
				Trip:     trip(run),
				Vehicle:  &gtfsrt.VehicleDescriptor{Id: proto.String(vehicleID), LicensePlate: proto.String(registration)},
				Position: &gtfsrt.Position{Latitude: proto.Float32(51), Longitude: proto.Float32(0.1)},
			},
		}
	}
	prediction := func(vehicleID, registration string) *gtfsrt.FeedEntity {
		return &gtfsrt.FeedEntity{
			Id: proto.String("prediction"),
			TripUpdate: &gtfsrt.TripUpdate{
				Trip:    trip("12:00:00"),
				Vehicle: &gtfsrt.VehicleDescriptor{Id: proto.String(vehicleID), LicensePlate: proto.String(registration)},
				StopTimeUpdate: []*gtfsrt.TripUpdate_StopTimeUpdate{{
					StopId: proto.String("stop"), Arrival: &gtfsrt.TripUpdate_StopTimeEvent{Delay: proto.Int32(60)},
				}},
			},
		}
	}
	for _, test := range []struct {
		name     string
		entities []*gtfsrt.FeedEntity
		want     string
		disabled bool
	}{
		{"BODS vehicle ID without timestamp", []*gtfsrt.FeedEntity{position("12:00:00", "ABCD-AB24XYZ", "")}, plate, false},
		{"explicit position plate overrides ID", []*gtfsrt.FeedEntity{position("12:00:00", "ABCD-AB24ABC", "ab24 xyz")}, plate, false},
		{"explicit trip plate", []*gtfsrt.FeedEntity{prediction("123", "ab24 xyz")}, plate, false},
		{"BODS trip vehicle ID", []*gtfsrt.FeedEntity{prediction("ABCD-AB24_XYZ", "")}, plate, false},
		{"prediction arrives before separate position", []*gtfsrt.FeedEntity{prediction("", ""), position("12:00:00", "ABCD-AB24XYZ", "")}, plate, false},
		{"separate position for different vehicle", []*gtfsrt.FeedEntity{prediction("ABCD-12345", ""), position("12:00:00", "ABCD-AB24XYZ", "")}, "", false},
		{"separate position for different run", []*gtfsrt.FeedEntity{prediction("", ""), position("13:00:00", "ABCD-AB24XYZ", "")}, "", false},
		{"ambiguous positions", []*gtfsrt.FeedEntity{prediction("", ""), position("12:00:00", "ABCD-AB24XYZ", ""), position("12:00:00", "ABCD-AB25XYZ", "")}, "", false},
		{"fleet identifier", []*gtfsrt.FeedEntity{position("12:00:00", "ABCD-12345", "")}, "", false},
		{"provider disabled", []*gtfsrt.FeedEntity{position("12:00:00", "ABCD-AB24XYZ", "")}, "", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dataset := datasets.DataSet{
				Identifier: t.Name() + now.Format(time.RFC3339Nano), LinkedDataset: "gb-dft-bods-gtfs-schedule-*",
				VehicleDataProvider: dvlaves.ProviderID,
			}
			if test.disabled {
				dataset.VehicleDataProvider = ""
			}
			dataset.SupportedObjects.RealtimeJourneys = true
			raw, err := proto.Marshal(&gtfsrt.FeedMessage{
				Header: &gtfsrt.FeedHeader{GtfsRealtimeVersion: proto.String("2.0")}, Entity: test.entities,
			})
			if err != nil {
				t.Fatal(err)
			}

			queue := rmq.NewTestQueue("realtime-queue")
			importer := Realtime{reader: bytes.NewReader(raw), queue: queue}
			if _, err := importer.Import(dataset, &ctdf.DataSourceReference{DatasetID: dataset.Identifier}); err != nil {
				t.Fatal(err)
			}
			if len(queue.LastDeliveries) == 0 {
				t.Fatal("no realtime message was queued")
			}
			event, err := vehicletracker.DecodeRealtimeQueueEvent([]byte(queue.LastDeliveries[0]))
			if err != nil {
				t.Fatal(err)
			}
			if event.SourceType != "GTFS-RT" || event.MessageType != vehicletracker.VehicleUpdateEventTypeTrip ||
				event.VehicleLocationUpdate == nil || event.VehicleLocationUpdate.VehicleRegistration != test.want ||
				event.VehicleLocationUpdate.VehicleDataProvider != dataset.VehicleDataProvider {
				t.Fatalf("wrong event for journey creation: %+v, update %+v", event, event.VehicleLocationUpdate)
			}
		})
	}
}

func TestGTFSObservationCollisionAndRefreshDistribution(t *testing.T) {
	cache := new(gtfsObservationCache)
	queue := &observationTestQueue{}
	at := time.Now()
	const setCount = 64 * gtfsObservationSets
	var ids []string
	for i := 0; len(ids) < gtfsObservationWays; i++ {
		id := fmt.Sprintf("collision-%d", i)
		digest := sha256.Sum256([]byte("feed\x00" + id))
		if binary.LittleEndian.Uint32(digest[:4])%setCount == 0 {
			ids = append(ids, id)
		}
	}
	for _, want := range []bool{true, false} {
		for _, id := range ids {
			event := vehicletracker.VehicleUpdateEvent{LocalID: id, MessageType: vehicletracker.VehicleUpdateEventTypeTrip,
				VehicleLocationUpdate: &vehicletracker.VehicleLocationUpdate{Timeframe: "2026-12-16"}}
			if got, err := cache.publish(queue, "feed", &event, false, true, at); err != nil || got != want {
				t.Fatalf("publish %s = %v %v (want %v)", id, got, err, want)
			}
		}
	}
	buckets := map[int64]bool{}
	for i := 0; i < 512; i++ {
		stream := sha256.Sum256([]byte(fmt.Sprint(i)))
		refresh := gtfsRefreshAfter(stream, at) - at.UnixNano()
		if refresh < int64(gtfsObservationRefresh-gtfsObservationRefreshSpread) || refresh > int64(gtfsObservationRefresh) {
			t.Fatalf("unexpected refresh %s", time.Duration(refresh))
		}
		buckets[refresh/int64(30*time.Second)] = true
	}
	if len(buckets) < 4 {
		t.Fatalf("refreshes not spread: %v", buckets)
	}
}

func TestGTFSObservationFeedCannotEvictPeerAtItsLimit(t *testing.T) {
	cache := new(gtfsObservationCache)
	now := time.Now()
	stream := sha256.Sum256([]byte("busy\x00new"))
	idx := binary.LittleEndian.Uint32(stream[:4])
	shard := &cache[idx%64]
	set := &shard.sets[idx/64%gtfsObservationSets]
	feed := gtfsObservationFeed("busy")
	shard.datasetEntries = map[uint64]int{feed: gtfsObservationFeedLimit}
	for i := range set {
		set[i] = gtfsObservationRun{dataset: gtfsObservationFeed("peer"), publishedAt: now.UnixNano(), stream: sha256.Sum256([]byte(fmt.Sprint(i)))}
	}
	before := *set
	queue := &observationTestQueue{}
	event := vehicletracker.VehicleUpdateEvent{LocalID: "new", MessageType: vehicletracker.VehicleUpdateEventTypeTrip, VehicleLocationUpdate: &vehicletracker.VehicleLocationUpdate{}}
	got, err := cache.publish(queue, "busy", &event, false, true, now)
	if err != nil || !got || *set != before {
		t.Fatalf("busy feed must publish without evicting peer: %v, %v", got, err)
	}
}

func TestGTFSObservationOperationsAreNeverSuppressed(t *testing.T) {
	cache := new(gtfsObservationCache)
	queue := &observationTestQueue{}
	now := time.Now()
	for _, test := range []struct {
		name   string
		change func(*vehicletracker.VehicleLocationUpdate)
	}{
		{"actual", func(u *vehicletracker.VehicleLocationUpdate) {
			u.ActualStopUpdates = []vehicletracker.VehicleLocationEventActualStopUpdate{{StopID: "stop", ArrivalTime: now}}
		}},
		{"skipped stop", func(u *vehicletracker.VehicleLocationUpdate) { u.StopUpdates[0].ExcludeForecast = true }},
		{"stop occupancy clear", func(u *vehicletracker.VehicleLocationUpdate) { u.StopUpdates[0].ClearOccupancy = true }},
		{"boarding restriction clear", func(u *vehicletracker.VehicleLocationUpdate) { u.StopUpdates[0].ClearBoardingRestriction = true }},
		{"vehicle occupancy clear", func(u *vehicletracker.VehicleLocationUpdate) { u.ClearVehicleOccupancy = true }},
		{"carriage occupancy clear", func(u *vehicletracker.VehicleLocationUpdate) { u.ClearRailCarriageOccupancy = true }},
	} {
		t.Run(test.name, func(t *testing.T) {
			event := vehicletracker.VehicleUpdateEvent{LocalID: test.name, MessageType: vehicletracker.VehicleUpdateEventTypeTrip,
				VehicleLocationUpdate: &vehicletracker.VehicleLocationUpdate{StopUpdates: []vehicletracker.VehicleLocationEventStopUpdate{{StopID: "stop"}}},
			}
			if wrote, err := cache.publish(queue, "feed", &event, false, true, now); err != nil || !wrote {
				t.Fatalf("initial state %v %v", wrote, err)
			}
			test.change(event.VehicleLocationUpdate)
			for pass := range 2 {
				if wrote, err := cache.publish(queue, "feed", &event, false, true, now.Add(time.Duration(pass+1)*time.Second)); err != nil || !wrote {
					t.Fatalf("operation suppressed %v %v", wrote, err)
				}
			}
		})
	}
}

type observationCountQueue struct {
	rmq.Queue
	published int
}

func (q *observationCountQueue) PublishBytes(payloads ...[]byte) error {
	q.published += len(payloads)
	return nil
}

// Optional real public snapshot replay. The same entry point as the importer
// runs with a counting queue, avoiding Redis writes or retained payloads.
func TestGTFSObservationSnapshotReplay(t *testing.T) {
	files := strings.Fields(os.Getenv("TRAVIGO_GTFS_REPLAY_FILES"))
	if len(files) < 2 {
		t.Skip("set TRAVIGO_GTFS_REPLAY_FILES to two or more captured public GTFS-RT snapshots")
	}
	queue := &observationCountQueue{}
	dataset := datasets.DataSet{Identifier: "de-gtfs-gtfs-realtime-replay", LinkedDataset: "de-gtfs-gtfs-schedule"}
	dataset.SupportedObjects.RealtimeJourneys = true
	dataset.SupportedObjects.ServiceAlerts = true
	datasource := &ctdf.DataSourceReference{DatasetID: dataset.Identifier}
	for i, name := range files {
		f, err := os.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		before := queue.published
		started := time.Now()
		_, err = (&Realtime{reader: f, queue: queue}).Import(dataset, datasource)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("poll %d: published %d deliveries in %s", i+1, queue.published-before, time.Since(started))
	}
}

func TestGTFSRealtimeQueueBinaryAlertsAndLifecycle(t *testing.T) {
	now := time.Now()
	dataset := datasets.DataSet{Identifier: t.Name(), LinkedDataset: "schedule"}
	dataset.SupportedObjects.RealtimeJourneys = true
	dataset.SupportedObjects.ServiceAlerts = true
	datasource := &ctdf.DataSourceReference{DatasetID: dataset.Identifier}
	trip := func(id string) *gtfsrt.TripDescriptor {
		return &gtfsrt.TripDescriptor{TripId: proto.String(id), StartDate: proto.String(now.Format("20060102"))}
	}
	cancel := trip("cancelled")
	cancel.ScheduleRelationship = gtfsrt.TripDescriptor_CANCELED.Enum()
	position := &gtfsrt.VehiclePosition{
		Trip: trip("occupancy"), Timestamp: proto.Uint64(uint64(now.Unix())), StopId: proto.String("clear"),
		CurrentStopSequence: proto.Uint32(4), OccupancyStatus: gtfsrt.VehiclePosition_NO_DATA_AVAILABLE.Enum(),
		CurrentStatus: gtfsrt.VehiclePosition_STOPPED_AT.Enum(),
	}
	text := func(value string) *gtfsrt.TranslatedString {
		return &gtfsrt.TranslatedString{Translation: []*gtfsrt.TranslatedString_Translation{{Text: proto.String(value)}}}
	}
	feed := &gtfsrt.FeedMessage{Header: &gtfsrt.FeedHeader{GtfsRealtimeVersion: proto.String("2.0")}, Entity: []*gtfsrt.FeedEntity{
		{Id: proto.String("notice"), Alert: &gtfsrt.Alert{
			ActivePeriod:   []*gtfsrt.TimeRange{{Start: proto.Uint64(uint64(now.Add(-time.Minute).Unix())), End: proto.Uint64(uint64(now.Add(time.Hour).Unix()))}},
			InformedEntity: []*gtfsrt.EntitySelector{{StopId: proto.String("clear")}},
			HeaderText:     text("Cancellation"), DescriptionText: text("Replacement is running"),
		}},
		{Id: proto.String("cancelled"), TripUpdate: &gtfsrt.TripUpdate{Trip: cancel, StopTimeUpdate: []*gtfsrt.TripUpdate_StopTimeUpdate{{
			StopId: proto.String("skipped"), ScheduleRelationship: gtfsrt.TripUpdate_StopTimeUpdate_SKIPPED.Enum(),
			Arrival: &gtfsrt.TripUpdate_StopTimeEvent{Delay: proto.Int32(0)},
		}}}},
		{Id: proto.String("occupancy"), Vehicle: position},
	}}
	raw, err := proto.Marshal(feed)
	if err != nil {
		t.Fatal(err)
	}
	queue := rmq.NewTestQueue("realtime-queue")
	for range 2 {
		if _, err := (&Realtime{reader: bytes.NewReader(raw), queue: queue}).Import(dataset, datasource); err != nil {
			t.Fatal(err)
		}
	}
	if len(queue.LastDeliveries) != 6 {
		t.Fatalf("binary switch dropped or deduplicated cancellation, alert or occupancy clear: %d deliveries", len(queue.LastDeliveries))
	}
	for i, wire := range queue.LastDeliveries {
		event, err := vehicletracker.DecodeRealtimeQueueEvent([]byte(wire))
		if err != nil {
			t.Fatal(err)
		}
		if event.SubmittedAt.IsZero() || event.SourceType != "GTFS-RT" {
			t.Fatalf("lost GTFS queue timestamp/source: %#v", event)
		}
		switch i % 3 {
		case 0:
			if a := event.ServiceAlertUpdate; event.MessageType != vehicletracker.VehicleUpdateEventTypeServiceAlert || a == nil || a.Title != "Cancellation" || len(a.IdentifyingInformation) != 1 {
				t.Fatalf("alert lost payload or publish order: %+v", event)
			}
		case 1:
			u := event.VehicleLocationUpdate
			if u == nil || u.IdentifyingInformation["TripID"] != "cancelled" || len(u.StopUpdates) != 1 ||
				!u.StopUpdates[0].ExcludeForecast || !u.StopUpdates[0].HasArrivalOffset || u.StopUpdates[0].ArrivalOffset != 0 {
				t.Fatalf("cancellation/skipped-stop lifecycle payload changed: %+v", event)
			}
		case 2:
			u := event.VehicleLocationUpdate
			if u == nil || !u.ClearVehicleOccupancy || len(u.StopUpdates) != 1 || !u.StopUpdates[0].ClearOccupancy ||
				u.StopUpdates[0].ClearOccupancyTiming != "AtStop" || !u.StopUpdates[0].HasStopSequence || u.StopUpdates[0].StopSequence != 4 {
				t.Fatalf("stop/vehicle occupancy clear changed: %+v", event)
			}
		}
	}
}

func TestGTFSRealtimeAlertsOnlySuppressesTripAndVehicleUpdates(t *testing.T) {
	now := time.Now()
	trip := &gtfsrt.TripDescriptor{TripId: proto.String("trip")}
	raw, err := proto.Marshal(&gtfsrt.FeedMessage{
		Header: &gtfsrt.FeedHeader{GtfsRealtimeVersion: proto.String("2.0")},
		Entity: []*gtfsrt.FeedEntity{
			{Id: proto.String("trip"), TripUpdate: &gtfsrt.TripUpdate{Trip: trip, Delay: proto.Int32(60)}},
			{Id: proto.String("position"), Vehicle: &gtfsrt.VehiclePosition{
				Trip: trip, Timestamp: proto.Uint64(uint64(now.Unix())),
				Position: &gtfsrt.Position{Latitude: proto.Float32(48.2), Longitude: proto.Float32(16.3)},
			}},
			{Id: proto.String("alert"), Alert: &gtfsrt.Alert{
				ActivePeriod:   []*gtfsrt.TimeRange{{Start: proto.Uint64(uint64(now.Add(-time.Minute).Unix())), End: proto.Uint64(uint64(now.Add(time.Hour).Unix()))}},
				InformedEntity: []*gtfsrt.EntitySelector{{RouteId: proto.String("route")}},
				HeaderText:     &gtfsrt.TranslatedString{Translation: []*gtfsrt.TranslatedString_Translation{{Text: proto.String("Disruption")}}},
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	dataset := datasets.DataSet{Identifier: t.Name(), LinkedDataset: "schedule", CustomConfig: map[string]string{"alertsonly": "true"}}
	dataset.SupportedObjects.ServiceAlerts = true
	q := rmq.NewTestQueue("realtime-queue")
	r := Realtime{reader: bytes.NewReader(raw), queue: q}
	if _, err := r.Import(dataset, &ctdf.DataSourceReference{DatasetID: dataset.Identifier}); err != nil {
		t.Fatal(err)
	}
	if len(q.LastDeliveries) != 1 {
		t.Fatalf("queued %d events; want the alert only", len(q.LastDeliveries))
	}
	event, err := vehicletracker.DecodeRealtimeQueueEvent([]byte(q.LastDeliveries[0]))
	if err != nil || event.ServiceAlertUpdate == nil || event.VehicleLocationUpdate != nil {
		t.Fatalf("decoded event = %+v, %v; want an alert without vehicle updates", event, err)
	}
}

type batchTestQueue struct {
	rmq.Queue
	calls []int
	fail  bool
}

func (q *batchTestQueue) PublishBytes(ps ...[]byte) error {
	q.calls = append(q.calls, len(ps))
	if q.fail {
		return errors.New("unavailable")
	}
	return nil
}

func TestGTFSBatchCommitAfterSuccess(t *testing.T) {
	q := &batchTestQueue{fail: true}
	cache := new(gtfsObservationCache)
	now := time.Now()
	run := func() error {
		b := gtfsBatch{cache: cache, queue: q, feed: gtfsObservationFeed("feed")}
		for i := range 130 {
			e := vehicletracker.VehicleUpdateEvent{MessageType: vehicletracker.VehicleUpdateEventTypeTrip, LocalID: fmt.Sprint(i), VehicleLocationUpdate: &vehicletracker.VehicleLocationUpdate{VehicleIdentifier: "test"}}
			if _, err := b.add("feed", &e, false, true, now); err != nil {
				return err
			}
		}
		return b.flush()
	}
	if run() == nil {
		t.Fatal("publish failure ignored")
	}
	q.fail = false
	for range 2 {
		if err := run(); err != nil {
			t.Fatal(err)
		}
	}
	if fmt.Sprint(q.calls) != "[128 128 2]" {
		t.Fatal(q.calls)
	}
}

func TestGTFSRetainsUntimedServiceChanges(t *testing.T) {
	d := datasets.DataSet{Identifier: t.Name(), LinkedDataset: "schedule"}
	d.SupportedObjects.RealtimeJourneys = true
	trip := func(id string) *gtfsrt.TripDescriptor {
		return &gtfsrt.TripDescriptor{TripId: proto.String(id), StartDate: proto.String(time.Now().Format("20060102"))}
	}
	c := trip("cancel")
	c.ScheduleRelationship = gtfsrt.TripDescriptor_CANCELED.Enum()
	feed := &gtfsrt.FeedMessage{Header: &gtfsrt.FeedHeader{GtfsRealtimeVersion: proto.String("2.0")}, Entity: []*gtfsrt.FeedEntity{
		{Id: proto.String("1"), TripUpdate: &gtfsrt.TripUpdate{Trip: c}},
		{Id: proto.String("2"), TripUpdate: &gtfsrt.TripUpdate{Trip: trip("skip"), StopTimeUpdate: []*gtfsrt.TripUpdate_StopTimeUpdate{{StopSequence: proto.Uint32(7), ScheduleRelationship: gtfsrt.TripUpdate_StopTimeUpdate_SKIPPED.Enum()}}}},
	}}
	raw, err := proto.Marshal(feed)
	if err != nil {
		t.Fatal(err)
	}
	q := rmq.NewTestQueue("queue")
	for range 2 {
		if _, err := (&Realtime{reader: bytes.NewReader(raw), queue: q}).Import(d, &ctdf.DataSourceReference{DatasetID: d.Identifier}); err != nil {
			t.Fatal(err)
		}
	}
	if len(q.LastDeliveries) != 4 {
		t.Fatal(len(q.LastDeliveries))
	}
	for i, p := range q.LastDeliveries {
		e, err := vehicletracker.DecodeRealtimeQueueEvent([]byte(p))
		if err != nil {
			t.Fatal(err)
		}
		u := e.VehicleLocationUpdate
		if i%2 == 0 {
			if u.IdentifyingInformation[vehicletracker.GTFSChange] != "cancelled" {
				t.Fatal(u)
			}
		} else if len(u.StopUpdates) != 1 || !u.StopUpdates[0].ExcludeForecast || u.StopUpdates[0].StopSequence != 7 || u.IdentifyingInformation[vehicletracker.GTFSSkippedKey(0)] != "true" {
			t.Fatal(u)
		} else if !u.StopUpdates[0].ArrivalTime.IsZero() || !u.StopUpdates[0].DepartureTime.IsZero() {
			t.Fatal("untimed stop acquired a timestamp")
		}
	}
}

func (cache *gtfsObservationCache) publish(queue rmq.Queue, dataset string, event *vehicletracker.VehicleUpdateEvent, sourceTime, deduplicate bool, now time.Time) (bool, error) {
	b := gtfsBatch{cache: cache, queue: queue, feed: gtfsObservationFeed(dataset)}
	lock := &gtfsPollLocks[b.feed%256]
	lock.Lock()
	defer lock.Unlock()
	sent, err := b.add(dataset, event, sourceTime, deduplicate, now)
	if err != nil {
		return false, err
	}
	if err = b.flush(); err != nil {
		return false, err
	}
	return sent, nil
}
