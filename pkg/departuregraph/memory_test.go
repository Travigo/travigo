package departuregraph

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/travigo/travigo/pkg/ctdf"
)

func BenchmarkPatternIndexBuild(b *testing.B) {
	d := newGraphData()
	d.Journeys = make([]journeyRecord, 4)
	d.JourneyPatterns = []uint32{0, 1, 2, 3}
	d.DepartureBuckets = make(map[bucketKey]departureBucket)
	for i := range 10000 {
		count := uint32(40)
		if i%100 == 0 {
			count = 500
		}
		d.DepartureBuckets[bucketKey{StopRef: stringID(i)}] = departureBucket{DepartureStart: uint32(len(d.FlatDepartures)), DepartureCount: count}
		for j := range count {
			entry, _ := packDepartureEntry(journeyID(j%4), 0, int32(j))
			d.FlatDepartures = append(d.FlatDepartures, entry)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		d.buildPatternDepartureIndexesLocked()
	}
}

func TestPatternIndexWidthsAndSnapshot(t *testing.T) {
	d := newGraphData()
	d.Journeys = make([]journeyRecord, 2)
	d.JourneyPatterns = []uint32{0, 1}
	d.DepartureBuckets = make(map[bucketKey]departureBucket)
	for i, count := range []uint32{256, 257, 65536, 65537, 12, 65538} {
		d.DepartureBuckets[bucketKey{StopRef: stringID(i)}] = departureBucket{DepartureStart: uint32(len(d.FlatDepartures)), DepartureCount: count}
		for j := range count {
			entry, _ := packDepartureEntry(journeyID(j%2), 0, int32(j))
			d.FlatDepartures = append(d.FlatDepartures, entry)
		}
	}
	d.buildPatternDepartureIndexesLocked()
	stats := d.stats()
	if stats.PatternIndexEntries != len(d.FlatDepartures) || stats.PatternIndexBytes != 256+12+2*(257+65536)+4*(65537+65538) {
		t.Fatalf("unexpected index sizes: %+v", stats)
	}
	var buf bytes.Buffer
	if err := d.writeSnapshot(&buf); err != nil {
		t.Fatal(err)
	}
	var s snapshotFile
	if err := decodeSnapshot(&buf, &s); err != nil {
		t.Fatal(err)
	}
	decoded := graphData{PatternIndexes8: s.PatternIndexes8, PatternIndexes16: s.PatternIndexes16, PatternDepartureIndexes: s.PatternDepartureIndexes}
	for _, bucket := range s.DepartureBuckets {
		if bucket.GroupCount != 2 {
			t.Fatal("missing pattern groups")
		}
		for _, group := range s.PatternDepartureGroups[bucket.GroupStart : bucket.GroupStart+bucket.GroupCount] {
			if group.IndexCount != (bucket.DepartureCount+1-group.Pattern)/2 {
				t.Fatal("missing departures")
			}
			for i := range group.IndexCount {
				if got, want := decoded.patternPosition(bucket.DepartureCount, group.IndexStart+i), 2*i+group.Pattern; got != want {
					t.Fatalf("bucket %d entry %d got %d want %d", bucket.DepartureCount, i, got, want)
				}
			}
		}
	}
}

func TestRestoreV11PatternIndexes(t *testing.T) {
	d := newGraphData()
	if err := d.loadTopology(context.Background(), planningTopologyLoader{stops: []*ctdf.Stop{{PrimaryIdentifier: "stop-a"}, {PrimaryIdentifier: "stop-b"}, {PrimaryIdentifier: "stop-c"}}}); err != nil {
		t.Fatal(err)
	}
	day := dayKey(20261102)
	d.addJourney(day, testJourney())
	d.completeScan([]time.Time{dayKeyDate(day, time.UTC)})
	var buf bytes.Buffer
	if err := d.writeSnapshot(&buf); err != nil {
		t.Fatal(err)
	}
	var s snapshotFile
	if err := decodeSnapshot(&buf, &s); err != nil {
		t.Fatal(err)
	}
	s.Version = 11
	for _, v := range s.PatternIndexes8 {
		s.PatternDepartureIndexes = append(s.PatternDepartureIndexes, uint32(v))
	}
	s.PatternIndexes8 = nil
	path := filepath.Join(t.TempDir(), "legacy.zst")
	writer, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if err := encodeSnapshot(writer, s); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	graph := New(nil, Config{Enabled: true})
	if err := graph.restore(path); err != nil {
		t.Fatal(err)
	}
	got := graph.current.Load()
	if len(got.PatternIndexes8) == 0 || !slices.Equal(got.PatternIndexes8, d.PatternIndexes8) || len(got.PatternDepartureIndexes) != 0 {
		t.Fatal("legacy positions were not compacted")
	}
}

// Keep the transfer density close to the live graph. A refresh can grow
// beyond the previous edge count while the old generation is serving.
func BenchmarkTopologyRefresh(b *testing.B) {
	const n = 10000
	loader := planningTopologyLoader{}
	for i := range n {
		loader.stops = append(loader.stops, &ctdf.Stop{PrimaryIdentifier: strconv.Itoa(i + 1)})
	}
	for i, stop := range loader.stops {
		for offset := 1; offset <= 7; offset++ {
			loader.transfers = append(loader.transfers, &ctdf.StopTransfer{FromStopRef: stop.PrimaryIdentifier, ToStopRef: loader.stops[(i+offset)%n].PrimaryIdentifier, Type: ctdf.StopTransferTypeNearbyWalk, TotalDurationSeconds: 60})
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		staged := newGraphData()
		if err := staged.buildTopology(b.Context(), loader, 6*n, true); err != nil {
			b.Fatal(err)
		}
		if len(staged.Transfers) != 7*n || staged.StringIDs != nil || len(staged.StopIDs) > 1 {
			b.Fatal("unexpected staged topology")
		}
	}
}
