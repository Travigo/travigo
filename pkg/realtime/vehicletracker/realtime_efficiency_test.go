package vehicletracker

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"strconv"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/realtime/realtimestore"
	"github.com/travigo/travigo/pkg/realtime/vehicletracker/identifiers"
	"go.mongodb.org/mongo-driver/bson"
)

func TestSiriAdmissionOwnershipAndMissExpiry(t *testing.T) {
	r := setupIdentificationTestRedis(t)
	now := time.Now().UTC().Truncate(time.Second)
	day := now.Format("2006-01-02")
	var events []*VehicleUpdateEvent
	for _, id := range []string{"owned", "other", "old", "negative", "missing", "newEvidence"} {
		ev := &VehicleUpdateEvent{LocalID: id, RecordedAt: now, SourceType: "siri-vm", VehicleLocationUpdate: &VehicleLocationUpdate{VehicleIdentifier: id, Timeframe: day, IdentifyingInformation: map[string]string{"LinkedDataset": "schedule"}, Location: ctdf.Location{Type: "Point", Coordinates: []float64{1, 52}}}}
		events = append(events, ev)
		if id == "missing" {
			continue
		}
		key := identifiers.MappingKey(id + "@v1")
		m := identificationAdmission{id: id + "@v1", at: now.Add(-time.Minute), stream: "last_updated"}
		if id == "negative" || id == "newEvidence" {
			evidence := "gps"
			if id == "newEvidence" {
				evidence = ""
			}
			m.store(context.Background(), "N/A", identificationMissTTL, false, evidence)
			continue
		}
		m.store(context.Background(), "trip", suppressedSiriMatchTTL, true, "")
		owner := "trip"
		if id == "other" {
			owner = "second"
		}
		at := now
		if id == "old" {
			at = now.Add(-gtfsPositionWindow - time.Second)
		}
		r.HSet(gtfsJourneyOwnershipKey("schedule", id, day), "journey", owner, "observed_ms", strconv.FormatInt(at.UnixMilli(), 10))
		if r.HGet(key, "journey_id") != "trip" {
			t.Fatal("missing mapping")
		}
	}
	got := SiriAdmission(events, "v1")
	if fmt.Sprint(got) != fmt.Sprint([]string{"owned", "", "", "miss", "", ""}) {
		t.Fatalf("%q", got)
	}
	if SiriAdmission(events, "v1")[0] != "owned" {
		t.Fatal("repeat observation sent to tracker")
	}
	if r.HGet(identifiers.MappingKey("other@v1"), "last_updated") != strconv.FormatInt(now.Add(-time.Minute).UnixNano(), 10) {
		t.Fatal("reserved unrelated event")
	}
	if r.HGet(identifiers.MappingKey("owned@v1"), "last_updated") != strconv.FormatInt(now.UnixNano(), 10) {
		t.Fatal("missing watermark")
	}
	if SiriAdmission(events, "v2")[3] != "" {
		t.Fatal("stale publication")
	}
	r.FastForward(6 * time.Minute)
	if SiriAdmission(events, "v1")[3] != "" {
		t.Fatal("expiry can occur during queue wait")
	}
}

func TestCyprusRegionalStopBinding(t *testing.T) {
	const linked = "cy-motion-*-gtfs-schedule"
	const stop = linked + "-stop-5859"
	for _, dataset := range []string{"cy-motion-npt-gtfs-schedule", "cy-motion-intercity-gtfs-schedule", "cy-motion-npt-other", "us-nyc-mta-bus-bronx-gtfs-schedule"} {
		u := &VehicleLocationUpdate{
			IdentifyingInformation: map[string]string{"LinkedDataset": linked},
			StopUpdates:            []VehicleLocationEventStopUpdate{{StopID: stop}, {StopID: "external-stop-5859"}},
			AtStop:                 &VehicleLocationEventStopUpdate{StopID: stop},
		}
		bindGTFSStops(u, dataset+"-journey-19514384")
		want := stop
		if dataset == "cy-motion-npt-gtfs-schedule" || dataset == "cy-motion-intercity-gtfs-schedule" {
			want = dataset + "-stop-5859"
		}
		if u.StopUpdates[0].StopID != want || u.AtStop.StopID != want || u.StopUpdates[1].StopID != "external-stop-5859" {
			t.Fatalf("dataset %s bound stops incorrectly: %+v", dataset, u)
		}
	}
}

func TestDatedGTFSChangesAndRegionalStopBinding(t *testing.T) {
	setupIdentificationTestRedis(t)
	now := time.Now().UTC().Truncate(time.Second)
	date := now.AddDate(0, 0, 1).Format("2006-01-02")
	id := "us-nyc-mta-bus-manhattan-gtfs-schedule-journey-run"
	ref := "us-nyc-mta-bus-manhattan-gtfs-schedule-stop-403397"
	wildcard := "us-nyc-mta-bus-*-gtfs-schedule-stop-403397"
	clock := time.Date(0, 1, 1, 10, 0, 0, 0, time.UTC)
	journey := &ctdf.Journey{PrimaryIdentifier: id, DepartureTimezone: "UTC", Service: &ctdf.Service{PrimaryIdentifier: "test"}, Calls: []ctdf.JourneyCall{
		{StopRef: "first", Start: true, Departure: clock},
		{StopRef: ref, Arrival: clock.Add(time.Minute), Departure: clock.Add(time.Minute), HasGTFSStopSequence: true, GTFSStopSequence: 30},
		{StopRef: "last", End: true, Arrival: clock.Add(time.Hour)},
	}}
	entry := &cachedTrackedJourney{Journey: journey, journeyID: id, StopOccurrences: journeyStopOccurrences(journey), StopKeys: journeyDestinationKeys(journey), GTFSStopSequences: journeyGTFSStopSequences(journey)}
	tracker := &BatchConsumer{trackedJourneyCache: &trackedJourneyCache{journeyCache: map[string]*cachedTrackedJourney{id: entry}}}
	dataset := "feed"
	send := func(at time.Time, change string, seq uint32) *ctdf.RealtimeJourney {
		t.Helper()
		info := map[string]string{"LinkedDataset": "us-nyc-mta-bus-*-gtfs-schedule", GTFSChange: change}
		u := &VehicleLocationUpdate{IdentifyingInformation: info, Timeframe: date}
		stop := VehicleLocationEventStopUpdate{StopID: wildcard, HasStopSequence: true, StopSequence: seq}
		if change == "skipped" {
			info[GTFSSkippedKey(0)] = "true"
			stop.ExcludeForecast = true
			stop.ArrivalTime = now.Add(25 * time.Hour)
		} else {
			stop.ArrivalTime = now.Add(24 * time.Hour)
		}
		if change != "cancelled" {
			u.StopUpdates = []VehicleLocationEventStopUpdate{stop}
		}
		bindGTFSStops(u, id)
		event := &VehicleUpdateEvent{RecordedAt: at, SourceType: "GTFS-RT", MessageType: VehicleUpdateEventTypeTrip, VehicleLocationUpdate: u, DataSource: &ctdf.DataSourceReference{DatasetID: dataset}}
		if dataset == "siri" {
			event.SourceType = "siri-lite"
			info[SIRILifecycle] = "true"
			info["StrictGTFSTrip"] = "true"
			delete(info, GTFSChange)
			if change == "cancelled" {
				info[SIRIJourneyCancellation] = SIRICancelled
			} else {
				info[SIRIJourneyCancellation] = SIRIReinstated
				u.StopUpdates[0].HasJourneyStopIndex = true
				u.StopUpdates[0].JourneyStopIndex = 1
				key := SIRICallCancellationKey(ref, 1)
				info[key] = SIRIReinstated
				if change == "skipped" {
					info[key] = SIRICancelled
				}
				if change == "arrival" {
					info[SIRIArrivalCancellationKey(ref, 1)] = SIRICancelled
				}
			}
		}
		if err := tracker.updateRealtimeJourney(id, event); err != nil {
			t.Fatal(err)
		}
		snap, err := realtimestore.FindForTrackerUpdate(context.Background(), fmt.Sprintf(ctdf.RealtimeJourneyIDFormat, date, id))
		if err != nil || snap.Journey == nil {
			t.Fatal(err)
		}
		return snap.Journey
	}
	first := send(now, "", 30).RealtimeStop(ref, 1)
	if first == nil || first.ArrivalTime.IsZero() {
		t.Fatal("regional stop did not bind")
	}
	if got := send(now.Add(time.Second), "skipped", 31).RealtimeStop(ref, 1); got.Cancelled || !got.ArrivalTime.Equal(first.ArrivalTime) {
		t.Error("wrong occurrence changed forecast")
	}
	skipped := send(now.Add(2*time.Second), "skipped", 30).RealtimeStop(ref, 1)
	if !skipped.Cancelled || !skipped.ArrivalTime.IsZero() {
		t.Fatal("skipped stop retained prediction")
	}
	if send(now.Add(3*time.Second), "", 30).RealtimeStop(ref, 1).Cancelled {
		t.Fatal("did not reinstate scheduled stop")
	}
	if !send(now.Add(5*time.Second), "cancelled", 0).Cancelled {
		t.Fatal("empty cancellation lost")
	}
	if !send(now.Add(4*time.Second), "", 30).Cancelled {
		t.Fatal("stale reinstatement")
	}
	if send(now.Add(6*time.Second), "", 30).Cancelled {
		t.Fatal("fresh reinstatement failed")
	}
	for _, change := range []string{"cancelled", "skipped"} {
		now = now.Add(time.Minute)
		before := send(now, change, 30)
		// A zero starting offset would hide an unintended reset.
		ctx := context.Background()
		snapshot, err := realtimestore.FindForTrackerUpdate(ctx, before.PrimaryIdentifier)
		if err != nil || snapshot.Journey == nil {
			t.Fatalf("read cancellation: %v", err)
		}
		snapshot.Journey.Offset = 2 * time.Minute
		if err := realtimestore.SaveRealtimeJourneySnapshot(ctx, snapshot); err != nil {
			t.Fatal(err)
		}
		dataset = "other"
		for i := 1; i <= 2; i++ {
			got := send(now.Add(time.Duration(i)*time.Second), "", 30)
			if !got.ModificationDateTime.Equal(before.ModificationDateTime) || got.Offset != 2*time.Minute {
				t.Errorf("unrelated forecast refreshed %s timing", change)
			}
			if change == "cancelled" && !got.Cancelled || change == "skipped" && !got.RealtimeStop(ref, 1).Cancelled {
				t.Fatalf("%s cleared by unrelated feed on update %d", change, i)
			}
		}
		dataset = "feed"
		restored := send(now.Add(3*time.Second), "", 30)
		if restored.Cancelled || restored.RealtimeStop(ref, 1).Cancelled {
			t.Fatalf("%s persisted after originating feed reinstated it", change)
		}
	}
	for _, change := range []string{"cancelled", "skipped"} {
		for _, second := range []string{"other", "siri"} {
			for _, order := range [][2]string{{"feed", second}, {second, "feed"}} {
				now = now.Add(time.Minute)
				dataset = "feed"
				send(now, change, 30)
				dataset = second
				send(now.Add(time.Second), change, 30)
				for i, source := range order {
					dataset = source
					got := send(now.Add(time.Duration(2+i)*time.Second), "", 30)
					active := got.Cancelled
					if change == "skipped" {
						active = got.RealtimeStop(ref, 1).Cancelled
					}
					if active != (i == 0) {
						t.Errorf("%s released in order %v by %s, cancelled=%t", change, order, source, active)
					}
				}
			}
		}
	}
	now = now.Add(time.Minute)
	dataset = "siri"
	send(now, "arrival", 30)
	dataset = "feed"
	send(now.Add(time.Second), "skipped", 30)
	stop := send(now.Add(2*time.Second), "", 30).RealtimeStop(ref, 1)
	if !stop.IsArrivalCancelled() || stop.IsDepartureCancelled() {
		t.Error("GTFS release lost directional SIRI state")
	}
}

func TestLocationScreenMatchesSchedule(t *testing.T) {
	date := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	start := time.Date(0, 1, 1, 23, 45, 0, 0, time.UTC)
	j := &ctdf.Journey{DepartureTimezone: "Europe/London", Calls: []ctdf.JourneyCall{{Departure: start}, {Arrival: start.Add(time.Hour)}}}
	raw, err := bson.Marshal(j)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []int{0, 1414, 1415, 1425, 1500, 1545, 1546} {
		at := date.Add(time.Duration(m) * time.Minute)
		if outsideLocationWindow(raw, date, at) == plausibleRun(j, date, at) {
			t.Fatal(m)
		}
	}
	if outsideLocationWindow(raw, time.Time{}, date) {
		t.Fatal("discarded undated candidate")
	}
}

func TestTrackBoundsMatchExhaustiveProjection(t *testing.T) {
	random := rand.New(rand.NewPCG(21, 8))
	for _, base := range [][2]float64{{0, 52}, {150, 79}, {179.99, 1}, {0, -59}} {
		for range 80 {
			point := ctdf.Location{Coordinates: base[:]}
			track := make([]ctdf.Location, 60)
			for i := range track {
				x := base[0] + (random.Float64()-.5)*.1
				if x > 180 {
					x -= 360
				}
				track[i].Coordinates = []float64{x, base[1] + (random.Float64()-.5)*.1}
			}
			track[50] = track[0]
			lengths := cachedTrackLengths(trackPoints{legacy: track})
			best, along := math.Inf(1), 0.
			for i := 0; i < len(track)-1; i++ {
				a, b := track[i], track[i+1]
				f := projectOntoTrackSegment(point, a, b)
				projected := ctdf.Location{Coordinates: []float64{a.Coordinates[0] + f*(b.Coordinates[0]-a.Coordinates[0]), a.Coordinates[1] + f*(b.Coordinates[1]-a.Coordinates[1])}}
				if d := point.Distance(&projected); d < best {
					best = d
					along = lengths[i] + f*(lengths[i+1]-lengths[i])
				}
			}
			d, p, ok := closestTrackPosition(point, trackPoints{legacy: track})
			if !ok || d != best || p != along/lengths[len(track)-1] {
				t.Fatalf("projection changed at %v", base)
			}
		}
	}
}

func TestDepartureOnlyPredictionRemainsVisible(t *testing.T) {
	// SIRI Lite excludes a call without ExpectedArrivalTime from arrival statistics.
	stop := VehicleLocationEventStopUpdate{DepartureTime: time.Now(), ExcludeForecast: true}
	if !stopUpdateHasTimePrediction(stop) {
		t.Fatal("lost passenger departure time")
	}
	if hasArrivalEvidence(&VehicleLocationUpdate{StopUpdates: []VehicleLocationEventStopUpdate{stop}}) {
		t.Fatal("departure counted as arrival evidence")
	}
}
