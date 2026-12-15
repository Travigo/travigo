package gtfs

import (
	"github.com/travigo/travigo/pkg/dataimporter/formats/gtfs/nyct"
	"github.com/travigo/travigo/pkg/realtime/vehicletracker/identifiers"
	"testing"
)

func TestSubwayRealtimeIdentity(t *testing.T) {
	first := identifiers.GTFSLocalID("ace-feed", nyct.SubwayDataset, "2026-11-04", "021150_2..N08R")
	changed := identifiers.GTFSLocalID("other-feed", nyct.SubwayDataset, "2026-11-04", "021150_2..N08R")
	if first != changed {
		t.Fatal("feed change split the run identity")
	}
	for _, other := range []string{
		identifiers.GTFSLocalID("ace-feed", nyct.SubwayDataset, "2026-11-04", "021150_2..N14R"),
		identifiers.GTFSLocalID("ace-feed", nyct.SubwayDataset, "2026-11-04", "021150_2..N"),
		identifiers.GTFSLocalID("ace-feed", nyct.SubwayDataset, "2026-11-05", "021150_2..N"),
		identifiers.GTFSLocalID("ace-feed", nyct.SubwayDataset, "2026-11-04", "021150_2..S"),
		identifiers.GTFSLocalID("ace-feed", nyct.SubwayDataset, "2026-11-04", "021151_2..N"),
	} {
		if other == first {
			t.Fatal("distinct runs share identity")
		}
	}
	if got := identifiers.GTFSLocalID("feed", "ordinary", "2026-11-04", "021150_2..N08R"); got != "feed-realtime-2026-11-04-021150_2..N08R" {
		t.Fatal(got)
	}
}
