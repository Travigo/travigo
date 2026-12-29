package vehicletracker

import (
	"container/list"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/realtime/realtimestore"
)

func TestResolveGTFSPlatformChanges(t *testing.T) {
	stop := func(ref, group, code string) *trackedStop {
		return &trackedStop{PrimaryIdentifier: ref, PlatformCode: code, Associations: []*ctdf.Association{{Type: "stop_group", AssociatedIdentifier: group}}}
	}
	stops := map[string]*trackedStop{
		"a":   stop("a", "train-station", "1"),
		"b":   stop("b", "train-station", "2"),
		"bus": stop("bus", "bus-stand", "3"),
	}
	journey := &ctdf.Journey{Calls: []ctdf.JourneyCall{{StopRef: "a"}, {StopRef: "b"}, {StopRef: "a"}}}
	cache := &cachedTrackedJourney{Journey: journey,
		StopOccurrences:   map[string][]int{"a": {0, 2}, "b": {1}},
		GTFSStopSequences: map[uint32]int{10: 0, 20: 1, 30: 2}}
	for _, tc := range []struct {
		name, stop, platform string
		seq                  uint32
		index                int
		wantLookup           bool
	}{
		{"exact repeated stop", "a", "", 30, 2, false},
		{"another platform even if used on another call", "b", "2", 30, 2, true},
		{"different stop group", "bus", "", 10, -1, true},
		{"unknown stop", "missing", "", 10, -1, true},
		{"bad sequence even if exact id occurs once", "b", "", 15, -1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := 0
			got := resolveStopUpdates(cache, []VehicleLocationEventStopUpdate{{StopID: tc.stop, StopSequence: tc.seq, HasStopSequence: true}}, func(refs []string) (map[string]*trackedStop, error) {
				called++
				if len(refs) != 2 || refs[1] != tc.stop {
					t.Fatalf("unexpected lookup: %v", refs)
				}
				return stops, nil
			})[0]
			if got.journeyStopIndex != tc.index || got.platform != tc.platform || (called != 0) != tc.wantLookup {
				t.Fatalf("resolved to %+v after %d calls", got, called)
			}
		})
	}
}

func TestTrackerPersistsPlatformOnlyReinstatementAndRejectsStaleUpdates(t *testing.T) {
	setupIdentificationTestRedis(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	date, _ := time.Parse("2006-01-02", now.Format("2006-01-02"))
	a, b, end := "test-platform-a", "test-platform-b", "test-platform-end"
	journey := &ctdf.Journey{PrimaryIdentifier: "platform-test", DepartureTimezone: "UTC",
		Calls: []ctdf.JourneyCall{
			{StopRef: a, Platform: "1", GTFSStopSequence: 10, HasGTFSStopSequence: true},
			{StopRef: end, End: true, GTFSStopSequence: 20, HasGTFSStopSequence: true},
		},
	}
	cache := &cachedTrackedJourney{Journey: journey, journeyID: journey.PrimaryIdentifier,
		StopOccurrences: journeyStopOccurrences(journey), StopKeys: journeyDestinationKeys(journey),
		GTFSStopSequences: map[uint32]int{10: 0, 20: 1},
	}
	tracker := &BatchConsumer{trackedJourneyCache: &trackedJourneyCache{journeyCache: map[string]*cachedTrackedJourney{journey.PrimaryIdentifier: cache}}}
	stopLocations.Lock()
	if stopLocations.entries == nil {
		stopLocations.entries = make(map[string]*list.Element)
	}
	for i, ref := range []string{a, b} {
		stop := &trackedStop{PrimaryIdentifier: ref, PlatformCode: fmt.Sprint(i + 1),
			Associations: []*ctdf.Association{{Type: "stop_group", AssociatedIdentifier: "test-platform-station"}},
		}
		stopLocations.entries[ref] = stopLocations.recent.PushFront(stopLocationEntry{ref, stop, now.Add(time.Hour)})
	}
	stopLocations.Unlock()
	t.Cleanup(func() {
		stopLocations.Lock()
		defer stopLocations.Unlock()
		for _, ref := range []string{a, b} {
			stopLocations.recent.Remove(stopLocations.entries[ref])
			delete(stopLocations.entries, ref)
		}
	})
	ds := &ctdf.DataSourceReference{DatasetID: "vyg-platform-test"}
	id := fmt.Sprintf(ctdf.RealtimeJourneyIDFormat, date.Format("2006-01-02"), journey.PrimaryIdentifier)
	send := func(offset time.Duration, update VehicleLocationEventStopUpdate) *ctdf.RealtimeJourney {
		t.Helper()
		ev := &VehicleUpdateEvent{
			RecordedAt: now.Add(offset), DataSource: ds, SourceType: "GTFS-RT",
			MessageType: VehicleUpdateEventTypeTrip,
			VehicleLocationUpdate: &VehicleLocationUpdate{
				Timeframe:              date.Format("2006-01-02"),
				IdentifyingInformation: map[string]string{"MatchPlatformChanges": "true"},
				StopUpdates:            []VehicleLocationEventStopUpdate{update},
			},
		}
		if err := tracker.updateRealtimeJourney(journey.PrimaryIdentifier, ev); err != nil {
			t.Fatal(err)
		}
		saved, err := realtimestore.FindByIdentifier(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return saved
	}
	platform := func(ref string) VehicleLocationEventStopUpdate {
		return VehicleLocationEventStopUpdate{StopID: ref, StopSequence: 10, HasStopSequence: true}
	}
	// A reset arriving first must be saved as an ordering barrier without
	// inventing vehicle tracking or a departure time.
	saved := send(-time.Minute, platform(a))
	if saved.ActivelyTracked || saved.RealtimeStop(a, 0) != nil || !saved.VehicleRefObservedAt[ds.DatasetID].Equal(now.Add(-time.Minute)) {
		t.Fatalf("untracked assignment did not persist its source watermark: %+v", saved)
	}
	if old := send(-2*time.Minute, platform(b)); old.RealtimeStop(a, 0) != nil {
		t.Fatalf("older assignment overrode first reset: %+v", old.RealtimeStop(a, 0))
	}

	timing := now.Add(10 * time.Minute)
	saved = send(0, VehicleLocationEventStopUpdate{StopID: a, StopSequence: 10, HasStopSequence: true,
		DepartureTime: timing, Occupancy: &ctdf.RealtimeJourneyStopOccupancy{Status: "STANDING_ROOM_ONLY"}})
	if !saved.ActivelyTracked || saved.RealtimeStop(a, 0) == nil || saved.RealtimeStop(a, 0).Occupancy == nil {
		t.Fatal("test did not seed occupancy and departure time")
	}
	check := func(saved *ctdf.RealtimeJourney, want string) {
		t.Helper()
		call := saved.RealtimeStop(a, 0)
		if call == nil || call.Platform != want || call.Occupancy == nil || !call.DepartureTime.Equal(timing) || !saved.ModificationDateTime.Equal(now) {
			t.Fatalf("platform want %q, got call %+v, timing updated at %s", want, call, saved.ModificationDateTime)
		}
	}
	check(send(2*time.Minute, platform(b)), "2")
	check(send(time.Minute, platform(a)), "2")    // an older reset must not undo the change
	check(send(3*time.Minute, platform(a)), "")   // platform-only reset restores scheduled platform
	check(send(150*time.Second, platform(b)), "") // an older change must not undo the reset
	check(send(3*time.Minute, platform(b)), "")   // no ordering for conflicting equal-time observations
}
