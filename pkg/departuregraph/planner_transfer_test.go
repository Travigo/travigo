package departuregraph

import (
	"context"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
)

func TestGraphChangeMargin(t *testing.T) {
	tests := []struct {
		name         string
		outStop      string
		transfer     *ctdf.StopTransfer
		gap          int
		want         bool
		changeMargin int // -1 means a separate transfer leg carries the timing.
	}{
		{name: "reject ordinary simultaneous arrival and departure"},
		{name: "reject just under the limit", gap: 119},
		{name: "accept at the limit", gap: 120, want: true, changeMargin: 120},
		{name: "use station requirement instead of default", gap: 120,
			transfer: &ctdf.StopTransfer{Type: ctdf.StopTransferTypeMinimumTime, MinChangeDurationSeconds: 180}},
		{name: "accept the station requirement exactly", gap: 180, want: true, changeMargin: 180,
			transfer: &ctdf.StopTransfer{Type: ctdf.StopTransferTypeMinimumTime, MinChangeDurationSeconds: 180}},
		{name: "accept explicit timed connection", want: true,
			transfer: &ctdf.StopTransfer{Type: ctdf.StopTransferTypeTimed, FromTripRef: "incoming", ToTripRef: "outgoing"}},
		{name: "reject timed exception for another journey",
			transfer: &ctdf.StopTransfer{Type: ctdf.StopTransferTypeTimed, FromTripRef: "incoming", ToTripRef: "other"}},
		{name: "accept explicit stay on board continuation", want: true,
			transfer: &ctdf.StopTransfer{Type: ctdf.StopTransferTypeInSeat, FromTripRef: "incoming", ToTripRef: "outgoing"}},
		{name: "respect distinct platform path without adding another margin", outStop: "other-platform", gap: 60, want: true, changeMargin: -1,
			transfer: &ctdf.StopTransfer{Type: ctdf.StopTransferTypeNearbyWalk, WalkDurationSeconds: 60}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			graph := New(nil, Config{Enabled: true})
			data := graph.current.Load()
			date := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
			stops := []*ctdf.Stop{{PrimaryIdentifier: "origin"}, {PrimaryIdentifier: "hub"}, {PrimaryIdentifier: "dest"}}
			outStop := tt.outStop
			if outStop == "" {
				outStop = "hub"
			} else {
				stops = append(stops, &ctdf.Stop{PrimaryIdentifier: outStop})
			}
			var transfers []*ctdf.StopTransfer
			if tt.transfer != nil {
				tt.transfer.FromStopRef = "hub"
				tt.transfer.ToStopRef = outStop
				transfers = append(transfers, tt.transfer)
			}
			if err := data.loadTopology(context.Background(), planningTopologyLoader{stops: stops, transfers: transfers}); err != nil {
				t.Fatal(err)
			}
			add := func(id, origin, dest string, dep, arr int) {
				data.addJourney(makeDayKey(date), &ctdf.Journey{PrimaryIdentifier: id,
					Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{OriginStopRef: origin, DestinationStopRef: dest,
						OriginDepartureTime: serviceTime(int32(dep)), DestinationArrivalTime: serviceTime(int32(arr))})})
			}
			add("incoming", "origin", "hub", 18*3600+300, 18*3600+1200)
			add("outgoing", outStop, "dest", 18*3600+1200+tt.gap, 19*3600)
			data.completeScan([]time.Time{date})
			result, err := graph.Plan(context.Background(), PlanRequest{
				OriginRefs: []string{"origin"}, DestinationRefs: []string{"dest"},
				StartDateTime: date.Add(18 * time.Hour), Count: 1, MaxChanges: 1,
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := len(result.Plans) > 0; got != tt.want {
				t.Fatalf("plan found = %t, want %t: %+v", got, tt.want, result)
			}
			if tt.want {
				legs := result.Plans[0].Legs
				margin := legs[len(legs)-1].SameStopChangeSeconds
				if tt.changeMargin == -1 {
					if len(legs) != 3 || legs[1].TotalDurationSeconds != 60 || margin != nil {
						t.Fatalf("expected only the explicit transfer duration: %+v", legs)
					}
				} else if len(legs) != 2 || margin == nil || *margin != tt.changeMargin {
					t.Fatalf("expected a %d-second vehicle connection margin: %+v", tt.changeMargin, legs)
				}
			}
		})
	}
}

// An earlier arrival at hub isn't necessarily earlier to board than an
// arrival that includes a station's explicit transfer time.
func TestGraphDoesNotPruneReadyPlatformTransfer(t *testing.T) {
	graph := New(nil, Config{Enabled: true})
	data := graph.current.Load()
	date := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	if err := data.loadTopology(context.Background(), planningTopologyLoader{
		stops: []*ctdf.Stop{{PrimaryIdentifier: "origin"}, {PrimaryIdentifier: "platform"}, {PrimaryIdentifier: "hub"}, {PrimaryIdentifier: "dest"}},
		transfers: []*ctdf.StopTransfer{{
			FromStopRef: "platform", ToStopRef: "hub", Type: ctdf.StopTransferTypePlatformAlias, TotalDurationSeconds: 30,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	add := func(id, origin, dest string, dep, arr int32) {
		data.addJourney(makeDayKey(date), &ctdf.Journey{PrimaryIdentifier: id,
			Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{OriginStopRef: origin, DestinationStopRef: dest,
				OriginDepartureTime: serviceTime(dep), DestinationArrivalTime: serviceTime(arr)})})
	}
	add("earlier", "origin", "hub", 18*3600+200, 18*3600+1200)
	add("via-platform", "origin", "platform", 18*3600+300, 18*3600+1205)
	add("outgoing", "hub", "dest", 18*3600+1260, 19*3600)
	data.completeScan([]time.Time{date})
	result, err := graph.Plan(context.Background(), PlanRequest{
		OriginRefs: []string{"origin"}, DestinationRefs: []string{"dest"},
		StartDateTime: date.Add(18 * time.Hour), Count: 1, MaxChanges: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Plans) != 1 || len(result.Plans[0].Legs) != 3 || result.Plans[0].Legs[0].JourneyRef != "via-platform" {
		t.Fatalf("expected a viable change via the explicit platform transfer: %+v", result)
	}
}
