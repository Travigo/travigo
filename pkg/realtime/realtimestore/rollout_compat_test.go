package realtimestore

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/redis_client"
)

// The fixture was encoded with the complete Redis writer, not with the current reader's writer.
func TestForwardRailWriterFixture(t *testing.T) {
	setupDetailsMigrationRedis(t)
	ctx := context.Background()
	fixture, err := os.ReadFile("testdata/rollout-rail-v2.msgp")
	if err != nil {
		t.Fatal(err)
	}
	key := realtimeJourneyDetailsKey("rollout-golden")
	input := migrationDetailsFixture("rollout-golden", time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	for _, mode := range []string{"merge", "tracker", "enrichment"} {
		t.Run(mode, func(t *testing.T) {
			if err := redis_client.Client.Set(ctx, key, fixture, time.Minute).Err(); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "enrichment":
				err = UpdateBusDetails(ctx, "rollout-golden", input.CreationDateTime, ctdf.JourneyDetailedBus{RegistrationNumber: input.VehicleRegistration, VehicleMake: "Volvo"})
			case "tracker":
				sched := PrepareTrackerSchedule(input.Journey)
				s, e := FindForVehicleTrackerUpdate(ctx, "rollout-golden", sched)
				if e != nil || s == nil || s.Journey == nil {
					t.Fatalf("tracker read failed: %v", e)
				}
				s.Journey.NextStopRef = "new-stop"
				err = SaveVehicleTrackerSnapshot(ctx, s, sched)
			case "merge":
				s, e := FindForMergeUpdate(ctx, "rollout-golden")
				if e != nil || s == nil || s.Journey == nil {
					t.Fatalf("merge read failed: %v", e)
				}
				s.Journey.NextStopRef = "new-stop"
				err = SaveRealtimeJourneyMerged(ctx, s)
			}
			if err != nil {
				t.Fatal(err)
			}
			raw, e := redis_client.Client.Get(ctx, key).Bytes()
			if e != nil {
				t.Fatal(e)
			}
			var stored storedRealtimeJourney
			if json.Valid(raw) {
				e = json.Unmarshal(raw, &stored)
			} else {
				var s *storedRealtimeJourney
				var tt []byte
				s, tt, e = decodeMsgpDetails(raw)
				if e == nil {
					e = readSnapshotTimetable(s, tt)
					stored = *s
				}
			}
			if e != nil || stored.Journey == nil || stored.Journey.PrimaryIdentifier != "scheduled-bus" || stored.DetailedRail == nil || len(stored.DetailedRail.Trains) != 1 || stored.DetailedRail.Trains[0].ID != "unit42" {
				t.Fatalf("lost timetable or inline rail on %s (%v)", mode, e)
			}
			if bytes.Equal(raw, fixture) || (mode == "enrichment" && (stored.DetailedBus == nil || stored.DetailedBus.VehicleMake != "Volvo")) || (mode != "enrichment" && stored.NextStopRef != "new-stop") {
				t.Fatal("requested change missing")
			}
		})
	}
}
