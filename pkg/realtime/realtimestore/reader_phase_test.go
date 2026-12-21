package realtimestore

import (
	"encoding/json"
	"github.com/travigo/travigo/pkg/ctdf"
	"strings"
	"testing"
)

// Rollout invariant: the first release must not emit any new payload even for inputs that trigger it in phase two.
func TestReaderPhaseKeepsOldWriterFormats(t *testing.T) {
	checkJSON := func(b []byte, e error) {
		t.Helper()
		if e != nil || !json.Valid(b) {
			t.Fatalf("phase-one writer emitted incompatible record, bytes=%d err=%v", len(b), e)
		}
	}
	checkJSON(encodeFullDetails(&storedRealtimeJourney{PrimaryIdentifier: "rail", DetailedRail: &ctdf.JourneyDetailedRail{CateringDescription: "water"}}))
	checkJSON(encodeFullDetails(&storedRealtimeJourney{PrimaryIdentifier: "large", SourceTripID: strings.Repeat("x", (16<<20)+1)}))
	checkJSON(marshalCacheAllocation(storedRailAllocation{ReceivedAtOrder: strings.Repeat("z", 65536)}))
	checkJSON(marshalCacheLocation(storedVehicleLocation{Position: &RailObservation{Source: strings.Repeat("x", (16<<20)+1)}}))
}
