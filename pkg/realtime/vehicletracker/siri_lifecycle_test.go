package vehicletracker

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/realtime/realtimestore"
)

func TestSkyssCancellationLifecycleKeepsDatedBoardState(t *testing.T) {
	redis := setupIdentificationTestRedis(t)
	ctx := context.Background()
	// Use a future service day so the cancellation is valid regardless of
	// when this test runs, and tests an announcement well before departure.
	now := time.Now().UTC().Truncate(time.Second)
	serviceDate, _ := time.Parse("2006-01-02", now.AddDate(0, 0, 1).Format("2006-01-02"))
	localClock := time.Date(0, 1, 1, 9, 0, 0, 0, time.UTC)
	service := &ctdf.Service{PrimaryIdentifier: "SKY:Line:4", ServiceName: "4"}
	schedule := &ctdf.Journey{PrimaryIdentifier: "no-entur-gtfs-schedule-journey-SKY:ServiceJourney:lifecycle", DepartureTimezone: "UTC", Service: service,
		Availability: &ctdf.Availability{Match: []ctdf.AvailabilityRule{{Type: ctdf.AvailabilityMatchAll}}},
		Calls: ctdf.JourneyCallsFromLegs(
			&ctdf.JourneyPathItem{OriginStopRef: "a", DestinationStopRef: "b", OriginArrivalTime: localClock, OriginDepartureTime: localClock, DestinationArrivalTime: localClock.Add(10 * time.Minute)},
			&ctdf.JourneyPathItem{OriginStopRef: "b", DestinationStopRef: "c", OriginArrivalTime: localClock.Add(10 * time.Minute), OriginDepartureTime: localClock.Add(11 * time.Minute), DestinationArrivalTime: localClock.Add(20 * time.Minute)},
		),
	}
	tracker := &BatchConsumer{trackedJourneyCache: &trackedJourneyCache{journeyCache: map[string]*cachedTrackedJourney{
		schedule.PrimaryIdentifier: {Journey: schedule, journeyID: schedule.PrimaryIdentifier, StopOccurrences: journeyStopOccurrences(schedule), StopKeys: journeyDestinationKeys(schedule)},
	}}}
	source := &ctdf.DataSourceReference{DatasetID: "siri-lite-estimated-timetable-sky"}
	run := fmt.Sprintf(ctdf.RealtimeJourneyIDFormat, serviceDate.Format("2006-01-02"), schedule.PrimaryIdentifier)
	send := func(at time.Time, day time.Time, whole, call string, predictions bool, sides ...string) {
		t.Helper()
		info := map[string]string{SIRILifecycle: "true", "StrictGTFSTrip": "true"}
		if at.Before(now.Add(-10*time.Minute)) && (whole != "" || call != "" || len(sides) > 0) {
			info[SIRICancellationOnly] = "true"
		}
		if whole != "" {
			info[SIRIJourneyCancellation] = whole
		}
		if call != "" {
			info[SIRICallCancellationKey("b", 1)] = call
		}
		if len(sides) == 2 {
			info[SIRIArrivalCancellationKey("b", 1)] = sides[0]
			info[SIRIDepartureCancellationKey("b", 1)] = sides[1]
		}
		b := VehicleLocationEventStopUpdate{StopID: "b", HasJourneyStopIndex: true, JourneyStopIndex: 1}
		var stops []VehicleLocationEventStopUpdate
		if predictions {
			b.DepartureTime = day.Add(11 * time.Hour)
			stops = append(stops, VehicleLocationEventStopUpdate{StopID: "a", HasJourneyStopIndex: true, JourneyStopIndex: 0, DepartureTime: day.Add(10 * time.Hour)})
		}
		if predictions || call != "" || len(sides) > 0 {
			stops = append(stops, b)
		}
		ev := &VehicleUpdateEvent{SourceType: "siri-lite", MessageType: VehicleUpdateEventTypeTrip, DataSource: source, RecordedAt: at,
			VehicleLocationUpdate: &VehicleLocationUpdate{Timeframe: day.Format("2006-01-02"), IdentifyingInformation: info, StopUpdates: stops}}
		if err := tracker.updateRealtimeJourney(schedule.PrimaryIdentifier, ev); err != nil {
			t.Fatal(err)
		}
	}
	read := func() *ctdf.RealtimeJourney {
		t.Helper()
		r, err := realtimestore.FindForTrackerUpdate(ctx, run)
		if err != nil || r.Journey == nil {
			t.Fatalf("read %v, %v", r, err)
		}
		return r.Journey
	}
	board := func(day time.Time, stop string, kinds ...ctdf.BoardType) *ctdf.DepartureBoard {
		t.Helper()
		runs, err := realtimestore.FindBoardRealtimeForJourneyIDsOn(ctx, []string{schedule.PrimaryIdentifier}, day)
		if err != nil {
			t.Fatal(err)
		}
		// No Mongo connection in this Redis/board integration test. Provide
		// the terminal stop IsActive normally hydrates from the stop store.
		for _, live := range runs {
			if calls := live.Journey.Calls; len(calls) > 0 {
				calls[len(calls)-1].Stop = &ctdf.Stop{PrimaryIdentifier: calls[len(calls)-1].StopRef}
			}
		}
		copy := *schedule
		kind := ctdf.BoardTypeDeparture
		if len(kinds) > 0 {
			kind = kinds[0]
		}

		entries := ctdf.GenerateBoardFromJourneysForServiceDate([]*ctdf.Journey{&copy}, []string{stop}, day, day, false,
			&ctdf.DepartureBoardRealtimeLookup{ByJourneyID: runs}, kind)
		if len(entries) != 1 {
			t.Fatalf("want one board row for %s, got %d, %v", stop, len(entries), runs)
		}
		return entries[0]
	}

	base := now.Add(-20 * time.Minute)
	send(base, serviceDate, "", "", true)
	send(base.Add(time.Second), serviceDate, "", SIRICancelled, false)
	s := read()
	if !s.RealtimeStop("b", 1).Cancelled || !s.RealtimeStop("b", 1).DepartureTime.IsZero() || s.RealtimeStop("a", 0).DepartureTime.IsZero() {
		t.Fatal("call cancellation did not clear just the affected time")
	}
	if !s.DatedCancellationDeadline().After(serviceDate.Add(9 * time.Hour)) {
		t.Fatalf("cancellation expires before dated calls: %v", s.DatedCancellationDeadline())
	}
	redis.FastForward(30 * time.Minute)
	// A different run overwrites the single undated mapping; the board must
	// still read the earlier run by its date.
	send(now, serviceDate.AddDate(0, 0, 1), "", "", true)
	if got := board(serviceDate, "b"); got.Type != ctdf.DepartureBoardRecordTypeCancelled {
		t.Fatalf("dated cancelled row = %+v", got)
	}
	if got := board(serviceDate, "a"); got.Type != ctdf.DepartureBoardRecordTypeScheduled || got.Time.Hour() != 9 {
		t.Fatalf("stale forecast still visible: %+v", got)
	}
	if got := board(serviceDate.AddDate(0, 0, 1), "b"); got.Type == ctdf.DepartureBoardRecordTypeCancelled {
		t.Fatalf("cancellation leaked to another service day: %+v", got)
	}
	send(base, serviceDate, "", SIRIReinstated, true) // do not reinstate from a stale delivery
	if !read().RealtimeStop("b", 1).Cancelled {
		t.Fatal("stale update reinstated a later cancellation")
	}
	send(now.Add(-time.Second), serviceDate, "", SIRIReinstated, true)
	if b := read().RealtimeStop("b", 1); b.Cancelled || b.DepartureTime.IsZero() {
		t.Fatalf("explicit fresh reinstatement did not restore prediction: %+v", b)
	}
	send(now, serviceDate, SIRICancelled, "", false)
	if s := read(); !s.Cancelled || s.ActivelyTracked || !s.RealtimeStop("a", 0).DepartureTime.IsZero() {
		t.Fatalf("whole cancellation retained live values: %+v", s)
	}
	if got := board(serviceDate, "a"); got.Type != ctdf.DepartureBoardRecordTypeCancelled {
		t.Fatalf("whole cancellation absent from board: %+v", got)
	}
	send(now, serviceDate, SIRIReinstated, "", true)
	if !read().Cancelled {
		t.Fatal("equal-time duplicate reinstated the journey")
	}
	send(now.Add(time.Second), serviceDate, SIRIReinstated, "", true)
	if s := read(); s.Cancelled || !s.ActivelyTracked || s.RealtimeStop("a", 0).DepartureTime.IsZero() {
		t.Fatalf("whole reinstatement did not restore timed forecasts: %+v", s)
	}
	send(now.Add(2*time.Second), serviceDate, "", SIRIReinstated, true, SIRIReinstated, SIRICancelled)
	if b := read().RealtimeStop("b", 1); b.Cancelled || b.IsArrivalCancelled() || !b.IsDepartureCancelled() || !b.DepartureTime.IsZero() || b.ArrivalTime.IsZero() {
		t.Fatalf("departure-only cancellation lost a served arrival or leaked a cancelled departure: %+v", b)
	}
	if got := board(serviceDate, "b"); got.Type != ctdf.DepartureBoardRecordTypeCancelled {
		t.Fatalf("departure board did not show cancellation: %+v", got)
	}
	if got := board(serviceDate, "b", ctdf.BoardTypeArrival); got.Type == ctdf.DepartureBoardRecordTypeCancelled {
		t.Fatalf("arrival was cancelled by a departure-only flag: %+v", got)
	}
	send(now.Add(3*time.Second), serviceDate, "", "", false, SIRICancelled, "")
	if b := read().RealtimeStop("b", 1); !b.Cancelled || !b.IsArrivalCancelled() || !b.IsDepartureCancelled() {
		t.Fatalf("two cancelled sides must be a legacy full cancellation: %+v", b)
	}
	send(now.Add(4*time.Second), serviceDate, "", "", true, "", SIRIReinstated)
	if b := read().RealtimeStop("b", 1); b.Cancelled || !b.IsArrivalCancelled() || b.IsDepartureCancelled() || !b.ArrivalTime.IsZero() || b.DepartureTime.IsZero() {
		t.Fatalf("reinstating the departure must leave the arrival cancelled: %+v", b)
	}

}
