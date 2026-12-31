package gtfs

import (
	"bytes"
	"testing"
	"time"

	gtfsrt "github.com/MobilityData/gtfs-realtime-bindings/golang/gtfs"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"google.golang.org/protobuf/proto"
)

func TestRealtimeImportServiceDate(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct{ name, raw, want string }{
		{"standard", "20261216", "2026-12-16"},
		{"entur-dashed", "2026-12-16", "2026-12-16"},
		{"malformed", "2026-02-30", ""},
		{"zero-year", "00010101", ""},
		{"undated", "", now.UTC().Format("2006-01-02")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entity := &gtfsrt.FeedEntity{Id: proto.String(tc.name), TripUpdate: &gtfsrt.TripUpdate{
				Trip:      &gtfsrt.TripDescriptor{TripId: proto.String(tc.name), StartDate: proto.String(tc.raw)},
				Timestamp: proto.Uint64(uint64(now.Unix())),
				StopTimeUpdate: []*gtfsrt.TripUpdate_StopTimeUpdate{{
					StopSequence:       proto.Uint32(3),
					StopTimeProperties: &gtfsrt.TripUpdate_StopTimeUpdate_StopTimeProperties{AssignedStopId: proto.String("platform-b")},
					Departure:          &gtfsrt.TripUpdate_StopTimeEvent{Delay: proto.Int32(120)},
				}},
			}}
			payload, err := proto.Marshal(&gtfsrt.FeedMessage{Header: &gtfsrt.FeedHeader{GtfsRealtimeVersion: proto.String("2.0")}, Entity: []*gtfsrt.FeedEntity{entity}})
			if err != nil {
				t.Fatal(err)
			}
			dataset := datasets.DataSet{Identifier: "date-test-" + tc.name, LinkedDataset: "static", CustomConfig: map[string]string{"matchplatformchanges": "true"}}
			dataset.SupportedObjects.RealtimeJourneys = true
			q := &observationTestQueue{}
			r := &Realtime{}
			r.SetupRealtimeQueue(q)
			if err := r.ParseFile(bytes.NewReader(payload)); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Import(dataset, &ctdf.DataSourceReference{DatasetID: dataset.Identifier}); err != nil {
				t.Fatal(err)
			}
			update := q.published.VehicleLocationUpdate
			if tc.want == "" {
				if update != nil {
					t.Fatalf("invalid date enqueued: %+v", update)
				}
				return
			}
			if update == nil || update.Timeframe != tc.want {
				t.Fatalf("got %+v, want timeframe %s", update, tc.want)
			}
			if tc.raw != "" && update.IdentifyingInformation["TripStartDate"] != "20261216" {
				t.Fatalf("date not normalized: %v", update.IdentifyingInformation)
			}
			if len(update.StopUpdates) != 1 || update.StopUpdates[0].StopID != "static-stop-platform-b" {
				t.Fatalf("assigned stop lost: %+v", update.StopUpdates)
			}
		})
	}
}

func TestGTFSRealtimeServiceWindowLocalMidnight(t *testing.T) {
	oslo, err := time.LoadLocation("Europe/Oslo")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 16, 23, 30, 0, 0, time.UTC).In(oslo)
	for day, want := range map[int]bool{15: false, 16: true, 17: true, 18: false} {
		date := time.Date(2026, 12, day, 0, 0, 0, 0, time.UTC)
		if got := gtfsTripDateInLiveWindow(date, now); got != want {
			t.Errorf("service day %d: got %v, want %v", day, got, want)
		}
	}
}

func TestGTFSRealtimeRouteAlias(t *testing.T) {
	d := datasets.DataSet{GTFSRealtimeRouteAliases: map[string]string{"806990": "80"}}
	if got := gtfsRealtimeRouteID(d, "806990"); got != "80" {
		t.Fatalf("route alias = %q", got)
	}
	if got := gtfsRealtimeRouteID(d, "unknown"); got != "unknown" {
		t.Fatalf("unknown route altered = %q", got)
	}
}
