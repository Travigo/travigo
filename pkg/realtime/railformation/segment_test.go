package railformation

import (
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
)

func TestTrainsForSegment(t *testing.T) {
	j := &ctdf.Journey{DepartureTimezone: "UTC"}
	for _, ref := range []string{"a", "b", "c", "d", "e"} {
		j.Calls = append(j.Calls, ctdf.JourneyCall{StopRef: ref})
	}
	trains := []ctdf.RailTrain{
		{ID: "detached", ValidUntilStopRef: "b"},
		{ID: "through"},
		{ID: "joined", ValidFromStopRef: "c"},
		{ID: "later", ValidFromStopRef: "d"},
		{ID: "not aboard", ValidFromStopRef: "e"},
	}
	got := TrainsForSegment(trains, j, time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC), 1, 3)
	if all := TrainsForSegment(trains, j, time.Now(), 0, 4); len(all) != 4 {
		t.Fatalf("full route: %+v", all)
	}
	if len(got) != 2 || got[0].ID != "through" || got[1].ID != "joined" {
		t.Fatalf("unexpected units: %+v", got)
	}
}
