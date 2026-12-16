package vehicletracker

import (
	"testing"

	"github.com/travigo/travigo/pkg/ctdf"
)

func TestStrictSiriLiteNeverFallsBackToLocation(t *testing.T) {
	var consumer *BatchConsumer
	info := map[string]string{"StrictGTFSTrip": "true", "LinkedDataset": "no-entur-gtfs-schedule", "LineRef": "SKY:Line:4"}
	event := &VehicleUpdateEvent{VehicleLocationUpdate: &VehicleLocationUpdate{Location: ctdf.Location{Type: "Point", Coordinates: []float64{5.2, 60.4}}}}
	if got, err := consumer.identifyJourneyFromLocation(event, "siri-lite", info); err != nil || got != "" {
		t.Fatalf("strict SIRI Lite offered a location fallback: %q, %v", got, err)
	}
}
