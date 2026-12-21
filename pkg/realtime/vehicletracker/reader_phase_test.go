package vehicletracker

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestReaderPhaseKeepsOldHistoryWriterLimit(t *testing.T) {
	b, e := encodeVehicleHistory(vehicleJourneyHistory{RecordedAt: time.Now().UTC(), JourneyID: "x", Block: strings.Repeat("x", 1<<20)}, true)
	if e != nil || !json.Valid(b) {
		t.Fatalf("phase-one history format changed %v", e)
	}
}
