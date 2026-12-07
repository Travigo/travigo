package departuregraph

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/travigo/travigo/pkg/ctdf"
)

type fakeLoader struct {
	mu            sync.Mutex
	journeys      []*ctdf.Journey
	stopLoads     int
	scans         int
	failScanAfter int
	scanVisits    map[string]int
}

func (l *fakeLoader) LoadStopJourneys(_ context.Context, stopRefs []string, serviceDate time.Time) ([]*ctdf.Journey, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.stopLoads++
	requested := make(map[string]bool, len(stopRefs))
	for _, stopRef := range stopRefs {
		requested[stopRef] = true
	}
	var result []*ctdf.Journey
	for _, journey := range l.journeys {
		if journey.Availability == nil || !journey.Availability.MatchDate(serviceDate) {
			continue
		}
		for origin, _ := range journey.LegCalls() {
			if requested[origin.StopRef] {
				result = append(result, journey)
				break
			}
		}
	}
	return result, nil
}

func (l *fakeLoader) ScanJourneys(_ context.Context, _ []time.Time, after string, visit func(*ctdf.Journey, string) error) error {
	l.mu.Lock()
	l.scans++
	journeys := append([]*ctdf.Journey(nil), l.journeys...)
	failAfter := l.failScanAfter
	l.failScanAfter = 0
	l.mu.Unlock()
	start, _ := strconv.Atoi(after)
	for index := start; index < len(journeys); index++ {
		if failAfter > 0 && index-start == failAfter {
			return errors.New("interrupted scan")
		}
		journey := journeys[index]
		l.mu.Lock()
		if l.scanVisits == nil {
			l.scanVisits = map[string]int{}
		}
		l.scanVisits[journey.PrimaryIdentifier]++
		l.mu.Unlock()
		if err := visit(journey, strconv.Itoa(index+1)); err != nil {
			return err
		}
	}
	return nil
}

func (l *fakeLoader) JourneyCount(_ context.Context, _ []time.Time) (int64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return int64(len(l.journeys)), nil
}

func TestGraphLazilyFillsAndMaterializesDepartureJourneys(t *testing.T) {
	serviceDate := time.Date(2026, time.August, 10, 0, 0, 0, 0, time.UTC)
	loader := &fakeLoader{journeys: []*ctdf.Journey{testJourney()}}
	graph := New(loader, Config{Enabled: true})
	stopA := &ctdf.Stop{PrimaryIdentifier: "stop-a", OtherIdentifiers: []string{"alias-a"}}

	journeys, err := graph.JourneysForStop(context.Background(), stopA, serviceDate)
	if err != nil {
		t.Fatalf("load graph stop: %v", err)
	}
	if len(journeys) != 1 {
		t.Fatalf("journeys = %d, want 1", len(journeys))
	}
	assertMaterializedJourney(t, journeys[0])

	if _, err := graph.JourneysForStop(context.Background(), stopA, serviceDate); err != nil {
		t.Fatalf("load completed graph stop: %v", err)
	}
	if loader.stopLoads != 1 {
		t.Fatalf("stop loads = %d, want 1", loader.stopLoads)
	}

	// The first journey already populated stop-b's departure bucket, but it is
	// not considered complete until stop-b itself has been queried or a full
	// background scan has completed.
	stopB := &ctdf.Stop{PrimaryIdentifier: "stop-b"}
	journeys, err = graph.JourneysForStop(context.Background(), stopB, serviceDate)
	if err != nil {
		t.Fatalf("load propagated graph stop: %v", err)
	}
	if len(journeys) != 1 || loader.stopLoads != 2 {
		t.Fatalf("propagated stop journeys=%d loads=%d, want 1 and 2", len(journeys), loader.stopLoads)
	}
}

func TestGraphColdFillReturnsBeforeAsynchronousInsertionCompletes(t *testing.T) {
	serviceDate := time.Date(2026, time.August, 10, 0, 0, 0, 0, time.UTC)
	graph := New(&fakeLoader{journeys: []*ctdf.Journey{testJourney()}}, Config{Enabled: true})
	fillStarted := make(chan struct{})
	releaseFill := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseFill) }) }
	defer release()
	graph.beforeApplyLazyFill = func() {
		close(fillStarted)
		<-releaseFill
	}

	stop := &ctdf.Stop{PrimaryIdentifier: "stop-a"}
	journeys, err := graph.JourneysForStopWindow(context.Background(), stop, serviceDate, time.Time{}, 1)
	if err != nil {
		t.Fatalf("load cold graph stop: %v", err)
	}
	if len(journeys) != 1 {
		t.Fatalf("cold graph journeys = %d, want 1", len(journeys))
	}
	select {
	case <-fillStarted:
	case <-time.After(time.Second):
		t.Fatal("asynchronous graph insertion did not start")
	}
	if graph.current.Load().stopComplete(makeDayKey(serviceDate), stop.PrimaryIdentifier) {
		t.Fatal("cold request waited for graph insertion to complete")
	}

	release()
	waitForStopComplete(t, graph, stop, serviceDate)
}

func TestGraphWindowFiltersAndSortsByDepartureAtRequestedStop(t *testing.T) {
	serviceDate := time.Date(2026, time.August, 10, 0, 0, 0, 0, time.UTC)
	serviceStart := time.Date(0, time.January, 1, 0, 0, 0, 0, time.UTC)
	journeyAt := func(identifier string, departureHour int) *ctdf.Journey {
		return &ctdf.Journey{
			PrimaryIdentifier: identifier,
			Availability: &ctdf.Availability{Match: []ctdf.AvailabilityRule{{
				Type: ctdf.AvailabilityMatchAll,
			}}},
			Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{
				OriginStopRef:          "stop-a",
				DestinationStopRef:     "stop-b",
				OriginDepartureTime:    serviceStart.Add(time.Duration(departureHour) * time.Hour),
				DestinationArrivalTime: serviceStart.Add(time.Duration(departureHour)*time.Hour + 30*time.Minute),
			}),
		}
	}
	graph := New(&fakeLoader{}, Config{Enabled: true})
	data := graph.current.Load()
	data.addJourneys(makeDayKey(serviceDate), []*ctdf.Journey{
		journeyAt("journey-11", 11),
		journeyAt("journey-09", 9),
		journeyAt("journey-10", 10),
	})
	data.markStopComplete(makeDayKey(serviceDate), "stop-a")

	journeys, err := graph.JourneysForStopWindow(
		context.Background(),
		&ctdf.Stop{PrimaryIdentifier: "stop-a"},
		serviceDate,
		serviceDate.Add(9*time.Hour+30*time.Minute),
		1,
	)
	if err != nil {
		t.Fatalf("load graph window: %v", err)
	}
	if len(journeys) != 1 || journeys[0].PrimaryIdentifier != "journey-10" {
		t.Fatalf("window journeys = %#v, want journey-10", journeys)
	}
}

func TestColdFillWindowSkipsNonBoardableActivitiesBeforeLimit(t *testing.T) {
	serviceDate := time.Date(2026, time.August, 10, 0, 0, 0, 0, time.UTC)
	journeyAt := func(identifier string, departure time.Time, activity ctdf.JourneyPathItemActivity) *ctdf.Journey {
		return &ctdf.Journey{
			PrimaryIdentifier: identifier,
			Availability:      &ctdf.Availability{Match: []ctdf.AvailabilityRule{{Type: ctdf.AvailabilityMatchAll}}},
			Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{
				OriginStopRef:          "stop-a",
				DestinationStopRef:     "stop-b",
				OriginDepartureTime:    departure,
				DestinationArrivalTime: departure.Add(30 * time.Minute),
				OriginActivity:         []ctdf.JourneyPathItemActivity{activity},
			}),
		}
	}
	journeys := []*ctdf.Journey{
		journeyAt("passing", serviceTime(8*60*60), ctdf.JourneyPathItemActivityPass),
		journeyAt("setdown-only", serviceTime(8*60*60+30*60), ctdf.JourneyPathItemActivitySetdown),
		journeyAt("boardable", serviceTime(9*60*60), ctdf.JourneyPathItemActivityPickup),
	}

	got := filterJourneyWindow(journeys, []string{"stop-a"}, serviceDate, serviceDate, 1)
	if len(got) != 1 || got[0].PrimaryIdentifier != "boardable" {
		t.Fatalf("cold-fill candidates = %#v, want only boardable journey", got)
	}
}

func TestGraphSnapshotRestoresCompletedLazyFill(t *testing.T) {
	serviceDate := time.Date(2026, time.August, 10, 0, 0, 0, 0, time.UTC)
	loader := &fakeLoader{journeys: []*ctdf.Journey{testJourney()}}
	graph := New(loader, Config{Enabled: true})
	stop := &ctdf.Stop{PrimaryIdentifier: "stop-a"}
	if _, err := graph.JourneysForStop(context.Background(), stop, serviceDate); err != nil {
		t.Fatalf("fill graph: %v", err)
	}
	waitForStopComplete(t, graph, stop, serviceDate)

	path := filepath.Join(t.TempDir(), "departure-graph.gob.zst")
	if err := graph.save(path, graph.current.Load()); err != nil {
		t.Fatalf("save graph: %v", err)
	}

	restoredLoader := &fakeLoader{}
	restored := New(restoredLoader, Config{Enabled: true})
	if err := restored.restore(path); err != nil {
		t.Fatalf("restore graph: %v", err)
	}
	journeys, err := restored.JourneysForStop(context.Background(), stop, serviceDate)
	if err != nil {
		t.Fatalf("read restored graph: %v", err)
	}
	if len(journeys) != 1 || restoredLoader.stopLoads != 0 {
		t.Fatalf("restored journeys=%d loads=%d, want 1 and 0", len(journeys), restoredLoader.stopLoads)
	}
	if restored.Stats().ArrivalBuckets != 0 {
		t.Fatal("restored graph retained its obsolete reverse arrival index")
	}
	assertMaterializedJourney(t, journeys[0])
}

func TestBackgroundRebuildCompletesRollingDays(t *testing.T) {
	now := time.Date(2026, time.August, 10, 12, 0, 0, 0, time.UTC)
	loader := &fakeLoader{journeys: []*ctdf.Journey{testJourney()}}
	graph := New(loader, Config{
		Enabled:    true,
		DaysBehind: 1,
		DaysAhead:  1,
		BatchSize:  1000,
	})
	if err := graph.rebuildRolling(context.Background(), now); err != nil {
		t.Fatalf("rebuild graph: %v", err)
	}

	for _, date := range rollingDates(now, 1, 1) {
		journeys, err := graph.JourneysForStop(context.Background(), &ctdf.Stop{PrimaryIdentifier: "stop-a"}, date)
		if err != nil {
			t.Fatalf("read completed day %s: %v", date, err)
		}
		if len(journeys) != 1 {
			t.Fatalf("journeys on %s = %d, want 1", date.Format("2006-01-02"), len(journeys))
		}
	}
	if loader.stopLoads != 0 || loader.scans != 1 {
		t.Fatalf("stop loads=%d scans=%d, want 0 and 1", loader.stopLoads, loader.scans)
	}
	data := graph.current.Load()
	if data.StringIDs != nil || data.JourneyIDs != nil || data.TemplateHashes != nil || data.DayJourneyBits != nil {
		t.Fatalf("completed graph retained build-only indexes: strings=%t journeys=%t templates=%t days=%t", data.StringIDs != nil, data.JourneyIDs != nil, data.TemplateHashes != nil, data.DayJourneyBits != nil)
	}
	if len(data.StopIDs) == 0 {
		t.Fatal("completed graph dropped its request-facing stop index")
	}
	stats := graph.Stats().BackgroundBuild
	if stats.Running || stats.EstimatedJourneys != 1 || stats.ScannedJourneys != 1 || stats.Progress != 1 || stats.SuccessfulBuilds != 1 {
		t.Fatalf("unexpected background build stats: %#v", stats)
	}
}

func TestShiftedRollingRebuildKeepsServingAndCompactsInPlace(t *testing.T) {
	serviceDate := time.Date(2026, time.August, 10, 0, 0, 0, 0, time.UTC)
	loader := &fakeLoader{journeys: []*ctdf.Journey{testJourney()}}
	graph := New(loader, Config{Enabled: true, BatchSize: 1000})
	if err := graph.rebuildRolling(context.Background(), serviceDate); err != nil {
		t.Fatalf("initial rebuild: %v", err)
	}
	first := graph.current.Load()

	if err := graph.rebuildRolling(context.Background(), serviceDate.AddDate(0, 0, 1)); err != nil {
		t.Fatalf("shifted rebuild: %v", err)
	}
	second := graph.current.Load()
	if first != second {
		t.Fatal("shifted rebuild replaced the serving generation")
	}
	if len(second.Journeys) != 1 || len(second.PathTimes) != 2 || len(second.DepartureBuckets) != 2 {
		t.Fatalf("shifted rebuild duplicated graph records: journeys=%d paths=%d departures=%d", len(second.Journeys), len(second.PathTimes), len(second.DepartureBuckets))
	}
}

func TestFailedShiftedRebuildPreservesCompleteServingDay(t *testing.T) {
	serviceDate := time.Date(2026, time.August, 10, 0, 0, 0, 0, time.UTC)
	loader := &fakeLoader{journeys: []*ctdf.Journey{testJourney()}}
	graph := New(loader, Config{Enabled: true, BatchSize: 1})
	if err := graph.rebuildRolling(context.Background(), serviceDate); err != nil {
		t.Fatalf("initial rebuild: %v", err)
	}
	serving := graph.current.Load()
	loader.failScanAfter = 1
	loader.journeys = append(loader.journeys, testJourneyWithID("journey-2"))
	if err := graph.rebuildRolling(context.Background(), serviceDate.AddDate(0, 0, 1)); err == nil {
		t.Fatal("expected interrupted refresh")
	}
	if graph.current.Load() != serving || !serving.CompleteDays[makeDayKey(serviceDate)] {
		t.Fatal("interrupted refresh replaced or invalidated the complete serving day")
	}
	journeys, err := graph.JourneysForStop(context.Background(), &ctdf.Stop{PrimaryIdentifier: "stop-a"}, serviceDate)
	if err != nil || len(journeys) != 1 {
		t.Fatalf("serving day after failed refresh: journeys=%d err=%v", len(journeys), err)
	}
}

func TestSealedGraphRehydratesBuildIndexesForLaterLazyFill(t *testing.T) {
	serviceDate := time.Date(2026, time.August, 10, 0, 0, 0, 0, time.UTC)
	loader := &fakeLoader{journeys: []*ctdf.Journey{testJourney()}}
	graph := New(loader, Config{Enabled: true, BatchSize: 1000})
	if err := graph.rebuildRolling(context.Background(), serviceDate); err != nil {
		t.Fatalf("rebuild graph: %v", err)
	}

	laterDate := serviceDate.AddDate(0, 0, 2)
	stop := &ctdf.Stop{PrimaryIdentifier: "stop-a"}
	journeys, err := graph.JourneysForStop(context.Background(), stop, laterDate)
	if err != nil {
		t.Fatalf("lazy fill sealed graph: %v", err)
	}
	if len(journeys) != 1 {
		t.Fatalf("lazy fill journeys = %d, want 1", len(journeys))
	}
	waitForStopComplete(t, graph, stop, laterDate)

	data := graph.current.Load()
	if len(data.Journeys) != 1 || len(data.PathTimes) != 2 {
		t.Fatalf("lazy fill duplicated compact records: journeys=%d paths=%d", len(data.Journeys), len(data.PathTimes))
	}
	// Once the lazy-fill queue drains on a sealed graph, large build-only
	// maps must be released again so off-window lookups do not pin them in RAM.
	deadline := time.Now().Add(time.Second)
	for {
		data.mu.RLock()
		sealed := data.StringIDs == nil && data.JourneyIDs == nil && data.TemplateHashes == nil
		hasBit := data.hasJourneyOnDayLocked(makeDayKey(laterDate), 0)
		data.mu.RUnlock()
		if sealed && hasBit {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("sealed graph did not re-seal build indexes after lazy fill")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestCompactRecordSizes(t *testing.T) {
	if size := unsafe.Sizeof(pathTimeRecord{}); size != 8 {
		t.Fatalf("path time record size = %d bytes, want 8", size)
	}
	if size := unsafe.Sizeof(pathTemplateRecord{}); size != 20 {
		t.Fatalf("path template record size = %d bytes, want 20", size)
	}
	if size := unsafe.Sizeof(journeyRecord{}); size != 60 {
		t.Fatalf("journey record size = %d bytes, want 60", size)
	}
	if size := unsafe.Sizeof(departureBucket{}); size != 16 {
		t.Fatalf("departure bucket size = %d bytes, want 16", size)
	}
}

func TestCompactGraphReconstructsOriginArrivalsWithoutDestinationPlatforms(t *testing.T) {
	serviceDate := time.Date(2026, time.August, 10, 0, 0, 0, 0, time.UTC)
	data := newGraphData()
	data.addJourney(makeDayKey(serviceDate), testJourney())

	journey := data.materializeJourney(0)
	if journey == nil || journey.LegCount() != 2 {
		t.Fatalf("unexpected materialized journey: %#v", journey)
	}
	if journey.Calls[0].Arrival != time.Date(0, time.January, 2, 1, 0, 0, 0, time.UTC) ||
		journey.Calls[1].Arrival != time.Date(0, time.January, 2, 1, 20, 0, 0, time.UTC) {
		t.Fatalf("origin arrivals not reconstructed: %#v", journey.Calls)
	}
	if journey.Calls[1].Platform != "2" {
		t.Fatalf("middle call platform = %q, want incoming fallback 2", journey.Calls[1].Platform)
	}
}

func TestBackgroundBuildRetainsRestoredPartialGeneration(t *testing.T) {
	serviceDate := time.Date(2026, time.August, 10, 0, 0, 0, 0, time.UTC)
	loader := &fakeLoader{journeys: []*ctdf.Journey{testJourney()}}
	graph := New(loader, Config{Enabled: true})
	stop := &ctdf.Stop{PrimaryIdentifier: "stop-a"}
	if _, err := graph.JourneysForStop(context.Background(), stop, serviceDate); err != nil {
		t.Fatalf("fill partial graph: %v", err)
	}
	waitForStopComplete(t, graph, stop, serviceDate)

	path := filepath.Join(t.TempDir(), "departure-graph.gob.zst")
	if err := graph.save(path, graph.current.Load()); err != nil {
		t.Fatalf("save partial graph: %v", err)
	}
	restoredLoader := &fakeLoader{}
	restored := New(restoredLoader, Config{Enabled: true, BatchSize: 1000})
	if err := restored.restore(path); err != nil {
		t.Fatalf("restore partial graph: %v", err)
	}
	if err := restored.rebuildRolling(context.Background(), serviceDate); err != nil {
		t.Fatalf("continue background build: %v", err)
	}

	journeys, err := restored.JourneysForStop(context.Background(), stop, serviceDate)
	if err != nil {
		t.Fatalf("read continued graph: %v", err)
	}
	if len(journeys) != 1 || restoredLoader.stopLoads != 0 {
		t.Fatalf("continued journeys=%d stop loads=%d, want 1 and 0", len(journeys), restoredLoader.stopLoads)
	}
}

func TestBackgroundBuildResumesFromSnapshotCursor(t *testing.T) {
	serviceDate := time.Date(2026, time.August, 10, 0, 0, 0, 0, time.UTC)
	journeys := []*ctdf.Journey{
		testJourneyWithID("journey-1"),
		testJourneyWithID("journey-2"),
		testJourneyWithID("journey-3"),
	}
	loader := &fakeLoader{journeys: journeys, failScanAfter: 2}
	graph := New(loader, Config{Enabled: true, BatchSize: 1})
	if err := graph.rebuildRolling(context.Background(), serviceDate); err == nil {
		t.Fatal("expected interrupted background build")
	}
	if stats := graph.Stats().BackgroundBuild; stats.ScannedJourneys != 2 || stats.FailedBuilds != 1 {
		t.Fatalf("unexpected interrupted build stats: %#v", stats)
	}

	path := filepath.Join(t.TempDir(), "departure-graph.gob.zst")
	if err := graph.save(path, graph.current.Load()); err != nil {
		t.Fatalf("save interrupted graph: %v", err)
	}

	resumedLoader := &fakeLoader{journeys: journeys}
	resumed := New(resumedLoader, Config{Enabled: true, BatchSize: 1})
	if err := resumed.restore(path); err != nil {
		t.Fatalf("restore interrupted graph: %v", err)
	}
	if err := resumed.rebuildRolling(context.Background(), serviceDate); err != nil {
		t.Fatalf("resume background graph: %v", err)
	}

	if resumedLoader.scanVisits["journey-1"] != 0 || resumedLoader.scanVisits["journey-2"] != 0 || resumedLoader.scanVisits["journey-3"] != 1 {
		t.Fatalf("resume revisited checkpointed journeys: %#v", resumedLoader.scanVisits)
	}
	stats := resumed.Stats()
	if stats.Journeys != 3 || stats.CompleteDays != 1 {
		t.Fatalf("unexpected resumed graph stats: %#v", stats)
	}
	if stats.BackgroundBuild.ResumedJourneys != 2 || stats.BackgroundBuild.ScannedJourneys != 3 || stats.BackgroundBuild.SuccessfulBuilds != 1 {
		t.Fatalf("unexpected resumed build stats: %#v", stats.BackgroundBuild)
	}
}

func TestBackgroundBuildFailureUsesRetryInterval(t *testing.T) {
	graph := New(&fakeLoader{}, Config{
		Enabled:         true,
		RefreshInterval: 24 * time.Hour,
		RetryInterval:   2 * time.Minute,
	})
	if wait := graph.waitAfterBuild(errors.New("failed"), 30*time.Minute); wait != 2*time.Minute {
		t.Fatalf("failed build wait = %s, want 2m", wait)
	}
	if wait := graph.waitAfterBuild(nil, 30*time.Minute); wait != 23*time.Hour+30*time.Minute {
		t.Fatalf("successful build wait = %s, want 23h30m", wait)
	}
}

func TestConfigFromEnvironmentReadsRetryInterval(t *testing.T) {
	config := ConfigFromEnvironment(map[string]string{
		"TRAVIGO_DEPARTURE_GRAPH_RETRY_INTERVAL": "3m",
	})
	if config.RetryInterval != 3*time.Minute {
		t.Fatalf("retry interval = %s, want 3m", config.RetryInterval)
	}
}

func TestSnapshotStatsTrackWritesAndRestore(t *testing.T) {
	serviceDate := time.Date(2026, time.August, 10, 0, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "departure-graph.gob.zst")
	graph := New(&fakeLoader{journeys: []*ctdf.Journey{testJourney()}}, Config{
		Enabled:      true,
		SnapshotPath: path,
	})
	if _, err := graph.JourneysForStop(context.Background(), &ctdf.Stop{PrimaryIdentifier: "stop-a"}, serviceDate); err != nil {
		t.Fatalf("fill graph: %v", err)
	}
	waitForStopComplete(t, graph, &ctdf.Stop{PrimaryIdentifier: "stop-a"}, serviceDate)
	if err := graph.Save(); err != nil {
		t.Fatalf("save graph: %v", err)
	}
	written := graph.Stats().Snapshot
	if written.SuccessfulWrites != 1 || written.FailedWrites != 0 || written.FileSizeBytes <= 0 || written.LastWriteAt == nil {
		t.Fatalf("unexpected snapshot write stats: %#v", written)
	}

	restored := New(&fakeLoader{}, Config{Enabled: true, SnapshotPath: path})
	if err := restored.restoreTracked(path); err != nil {
		t.Fatalf("restore graph: %v", err)
	}
	restoreStats := restored.Stats().Snapshot
	if restoreStats.RestoredAt == nil || restoreStats.FileSizeBytes != written.FileSizeBytes || restoreStats.LastRestoreError != "" {
		t.Fatalf("unexpected snapshot restore stats: %#v", restoreStats)
	}
}

func TestUnchangedCompleteRestoredGraphSkipsCheckpoint(t *testing.T) {
	serviceDate := time.Date(2026, 8, 10, 0, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "departure-graph.gob.zst")
	graph := New(nil, Config{Enabled: true, SnapshotPath: path})
	data := graph.current.Load()
	if err := data.loadTopology(context.Background(), planningTopologyLoader{stops: []*ctdf.Stop{
		{PrimaryIdentifier: "origin"}, {PrimaryIdentifier: "destination"},
	}}); err != nil {
		t.Fatal(err)
	}
	data.addJourney(makeDayKey(serviceDate), &ctdf.Journey{PrimaryIdentifier: "journey", Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{
		OriginStopRef: "origin", DestinationStopRef: "destination",
		OriginDepartureTime: serviceTime(10 * 3600), DestinationArrivalTime: serviceTime(11 * 3600),
	})})
	data.completeScan([]time.Time{serviceDate})
	if err := graph.Save(); err != nil {
		t.Fatalf("save graph: %v", err)
	}

	restored := New(nil, Config{Enabled: true, SnapshotPath: path})
	if err := restored.restoreTracked(path); err != nil {
		t.Fatalf("restore graph: %v", err)
	}
	restoredData := restored.current.Load()
	if len(restoredData.JourneyPatterns) == 0 || restoredData.DepartureBuckets == nil || len(restoredData.PatternDepartureGroups) == 0 {
		t.Fatal("restored snapshot did not rebuild the compact pattern departure index")
	}
	if err := restored.Save(); err != nil {
		t.Fatalf("save unchanged restored graph: %v", err)
	}
	stats := restored.Stats().Snapshot
	if stats.SuccessfulWrites != 0 || stats.FailedWrites != 0 {
		t.Fatalf("unchanged restored graph wrote another checkpoint: %#v", stats)
	}

	restored.snapshotRevision.Add(1)
	if err := restored.Save(); err != nil {
		t.Fatalf("save changed restored graph: %v", err)
	}
	stats = restored.Stats().Snapshot
	if stats.SuccessfulWrites != 1 || stats.FailedWrites != 0 {
		t.Fatalf("changed restored graph did not write a checkpoint: %#v", stats)
	}
}

func TestIncompleteCheckpointDoesNotReplaceCompleteSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "departure-graph.gob.zst")
	graph := New(&fakeLoader{}, Config{Enabled: true, SnapshotPath: path})
	complete := graph.current.Load()
	if err := complete.loadTopology(context.Background(), planningTopologyLoader{stops: []*ctdf.Stop{{PrimaryIdentifier: "stop"}}}); err != nil {
		t.Fatal(err)
	}
	complete.mu.Lock()
	complete.TopologyReady = true
	complete.StaticRoutingReady = true
	complete.CompleteDays[makeDayKey(time.Now())] = true
	complete.mu.Unlock()
	if err := graph.Save(); err != nil {
		t.Fatalf("save complete graph: %v", err)
	}
	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read complete snapshot: %v", err)
	}

	graph.current.Store(newGraphData())
	if err := graph.Save(); err != nil {
		t.Fatalf("skip incomplete graph: %v", err)
	}
	remaining, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read preserved snapshot: %v", err)
	}
	if !bytes.Equal(remaining, written) {
		t.Fatal("incomplete checkpoint replaced the complete snapshot")
	}
	stats := graph.Stats().Snapshot
	if stats.SuccessfulWrites != 1 || stats.FailedWrites != 0 {
		t.Fatalf("skipped checkpoint changed snapshot metrics: %#v", stats)
	}
}

func testJourney() *ctdf.Journey {
	serviceStart := time.Date(0, time.January, 1, 0, 0, 0, 0, time.UTC)
	return &ctdf.Journey{
		PrimaryIdentifier:   "journey-1",
		OtherIdentifiers:    map[string]string{"BlockNumber": "block-7"},
		DataSource:          &ctdf.DataSourceReference{DatasetID: "dataset-1"},
		ServiceRef:          "service-1",
		OperatorRef:         "operator-1",
		DepartureTime:       serviceStart.Add(25 * time.Hour),
		DepartureTimezone:   "Europe/London",
		DestinationDisplay:  "Central",
		ReplacesJourneyRefs: []string{"journey-old"},
		Availability: &ctdf.Availability{Match: []ctdf.AvailabilityRule{{
			Type: ctdf.AvailabilityMatchAll,
		}}},
		Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{
			OriginStopRef:          "stop-a",
			DestinationStopRef:     "stop-b",
			OriginPlatform:         "1",
			DestinationPlatform:    "2",
			OriginArrivalTime:      serviceStart.Add(25 * time.Hour),
			OriginDepartureTime:    serviceStart.Add(25*time.Hour + 5*time.Minute),
			DestinationArrivalTime: serviceStart.Add(25*time.Hour + 20*time.Minute),
			DestinationDisplay:     "Central",
			OriginActivity:         []ctdf.JourneyPathItemActivity{ctdf.JourneyPathItemActivityPickup},
			DestinationActivity:    []ctdf.JourneyPathItemActivity{ctdf.JourneyPathItemActivitySetdown},
		}, &ctdf.JourneyPathItem{
			OriginStopRef:          "stop-b",
			DestinationStopRef:     "stop-c",
			OriginArrivalTime:      serviceStart.Add(25*time.Hour + 20*time.Minute),
			OriginDepartureTime:    serviceStart.Add(25*time.Hour + 25*time.Minute),
			DestinationArrivalTime: serviceStart.Add(25*time.Hour + 45*time.Minute),
		}),
	}
}

func waitForStopComplete(t *testing.T, graph *Graph, stop *ctdf.Stop, serviceDate time.Time) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for !graph.current.Load().stopComplete(makeDayKey(serviceDate), stop.PrimaryIdentifier) {
		if time.Now().After(deadline) {
			t.Fatalf("graph stop %s did not complete", stop.PrimaryIdentifier)
		}
		time.Sleep(time.Millisecond)
	}
}

func testJourneyWithID(identifier string) *ctdf.Journey {
	journey := testJourney()
	journey.PrimaryIdentifier = identifier
	return journey
}

func assertMaterializedJourney(t *testing.T, journey *ctdf.Journey) {
	t.Helper()
	if journey.PrimaryIdentifier != "journey-1" || journey.ServiceRef != "service-1" || journey.OperatorRef != "operator-1" {
		t.Fatalf("unexpected materialized identity: %#v", journey)
	}
	if journey.OtherIdentifiers["BlockNumber"] != "block-7" || journey.DataSource == nil || journey.DataSource.DatasetID != "dataset-1" {
		t.Fatalf("materialized block metadata missing: %#v", journey)
	}
	if journey.LegCount() != 2 || journey.Calls[0].Departure.Hour() != 1 || journey.Calls[0].Departure.Day() != 2 {
		t.Fatalf("service-day overflow not preserved: %#v", journey.Calls)
	}
	if len(journey.Calls[0].Activity) != 1 || journey.Calls[0].Activity[0] != ctdf.JourneyPathItemActivityPickup {
		t.Fatalf("pickup activity not preserved: %#v", journey.Calls[0].Activity)
	}
	if !journey.Availability.MatchDate(time.Now()) {
		t.Fatal("materialized journey should be active for its already-selected service day")
	}
}

func TestPackedCallActivityBoardingAndAlighting(t *testing.T) {
	for _, test := range []struct {
		name       string
		activities []ctdf.JourneyPathItemActivity
		board      bool
		alight     bool
	}{
		{name: "unspecified", board: true, alight: true},
		{name: "pickup", activities: []ctdf.JourneyPathItemActivity{ctdf.JourneyPathItemActivityPickup}, board: true},
		{name: "setdown", activities: []ctdf.JourneyPathItemActivity{ctdf.JourneyPathItemActivitySetdown}, alight: true},
		{name: "both", activities: []ctdf.JourneyPathItemActivity{ctdf.JourneyPathItemActivityPickup, ctdf.JourneyPathItemActivitySetdown}, board: true, alight: true},
		{name: "pass", activities: []ctdf.JourneyPathItemActivity{ctdf.JourneyPathItemActivityPass}},
	} {
		t.Run(test.name, func(t *testing.T) {
			packed := packActivities(test.activities)
			if got := canBoardAt(packed); got != test.board {
				t.Fatalf("canBoardAt(%v) = %v, want %v", test.activities, got, test.board)
			}
			if got := canAlightAt(packed); got != test.alight {
				t.Fatalf("canAlightAt(%v) = %v, want %v", test.activities, got, test.alight)
			}
		})
	}
}

func TestServiceWindowThresholdAcrossClockChange(t *testing.T) {
	location, err := time.LoadLocation("Europe/London")
	if err != nil {
		t.Fatal(err)
	}
	date := time.Date(2026, 10, 25, 0, 0, 0, 0, location)
	for _, test := range []struct {
		instant string
		want    int32
	}{
		{"2026-10-25T00:30:00Z", 30 * 60},
		{"2026-10-25T01:30:00Z", 90 * 60},
	} {
		instant, err := time.Parse(time.RFC3339, test.instant)
		if err != nil {
			t.Fatal(err)
		}
		got, ok := serviceWindowThreshold(date, instant.In(location))
		if !ok || got != test.want {
			t.Errorf("%s: got %d, %t; want %d", test.instant, got, ok, test.want)
		}
	}
}

func TestRollingCompactionSweepsExpiredStringsAndDeduplicatesTemplates(t *testing.T) {
	day1 := time.Date(2026, time.August, 10, 0, 0, 0, 0, time.UTC)
	day2 := day1.AddDate(0, 0, 1)

	makeDayOnlyJourney := func(id string, date time.Time, offsetMinutes int) *ctdf.Journey {
		j := testJourneyWithID(id)
		j.OtherIdentifiers = map[string]string{"BlockNumber": "block-" + id}
		j.DestinationDisplay = "Display-" + id
		j.ReplacesJourneyRefs = []string{"replaced-" + id}
		j.Availability = &ctdf.Availability{Match: []ctdf.AvailabilityRule{{
			Type:  ctdf.AvailabilityDate,
			Value: date.Format(ctdf.YearMonthDayFormat),
		}}}
		dep := serviceTime(int32(9*3600 + offsetMinutes*60))
		j.Calls[0].Departure = dep
		j.Calls[1].Arrival = dep.Add(15 * time.Minute)
		j.Calls[1].Departure = dep.Add(20 * time.Minute)
		j.Calls[2].Arrival = dep.Add(40 * time.Minute)
		return j
	}

	journeys := make([]*ctdf.Journey, 0, 40)
	for i := 0; i < 20; i++ {
		journeys = append(journeys, makeDayOnlyJourney(fmt.Sprintf("d1-%02d", i), day1, i))
	}
	for i := 0; i < 10; i++ {
		journeys = append(journeys, makeDayOnlyJourney(fmt.Sprintf("d2-%02d", i), day2, i))
	}

	loader := &fakeLoader{journeys: journeys}
	graph := New(loader, Config{Enabled: true, DaysBehind: 0, DaysAhead: 0, BatchSize: 1000})
	if err := graph.rebuildRolling(context.Background(), day1); err != nil {
		t.Fatalf("build day 1: %v", err)
	}
	data := graph.current.Load()
	stringsAfterDay1 := data.stringCount()
	// All 20 day-1 journeys share the exact same stop/platform/display/activity template (2 legs).
	if len(data.PathTemplates) != 2 || len(data.PathTimes) != 40 {
		t.Fatalf("day 1 template deduplication failed: templates=%d times=%d", len(data.PathTemplates), len(data.PathTimes))
	}

	if err := graph.rebuildRolling(context.Background(), day2); err != nil {
		t.Fatalf("roll to day 2: %v", err)
	}
	data = graph.current.Load()
	if data.stringCount() >= stringsAfterDay1 {
		t.Fatalf("expired day-1 strings were not swept: before=%d after=%d", stringsAfterDay1, data.stringCount())
	}
	if len(data.Journeys) != 10 || len(data.PathTemplates) != 2 || len(data.PathTimes) != 20 {
		t.Fatalf("compacted day 2 counts unexpected: journeys=%d templates=%d times=%d", len(data.Journeys), len(data.PathTemplates), len(data.PathTimes))
	}
	if len(data.Departures) != 0 || len(data.FlatDepartures) != 20 {
		t.Fatalf("sealed departures not flattened: mutable=%d flat=%d", len(data.Departures), len(data.FlatDepartures))
	}
	got, err := graph.JourneysForStop(context.Background(), &ctdf.Stop{PrimaryIdentifier: "stop-a"}, day2)
	if err != nil || len(got) != 10 || got[0].PrimaryIdentifier != "d2-00" || got[0].OtherIdentifiers["BlockNumber"] != "block-d2-00" {
		t.Fatalf("day 2 materialization mismatch after string compaction: len=%d err=%v", len(got), err)
	}
}

func TestCompleteDayWindowMergeAcrossAliasesRespectsLimitAndDedup(t *testing.T) {
	serviceDate := time.Date(2026, time.August, 10, 0, 0, 0, 0, time.UTC)
	graph := New(&fakeLoader{}, Config{Enabled: true})
	data := graph.current.Load()
	day := makeDayKey(serviceDate)

	add := func(id, stopA string, depSec int32, secondStop string, secondDepSec int32) {
		legs := []*ctdf.JourneyPathItem{{
			OriginStopRef: stopA, DestinationStopRef: "stop-end",
			OriginDepartureTime: serviceTime(depSec), DestinationArrivalTime: serviceTime(depSec + 300),
		}}
		if secondStop != "" {
			legs = []*ctdf.JourneyPathItem{
				{OriginStopRef: stopA, DestinationStopRef: secondStop, OriginDepartureTime: serviceTime(depSec), DestinationArrivalTime: serviceTime(depSec + 120)},
				{OriginStopRef: secondStop, DestinationStopRef: "stop-end", OriginDepartureTime: serviceTime(secondDepSec), DestinationArrivalTime: serviceTime(secondDepSec + 300)},
			}
		}
		data.addJourney(day, &ctdf.Journey{PrimaryIdentifier: id, Calls: ctdf.JourneyCallsFromLegs(legs...)})
	}
	// Interleaved departures across platform-1 and platform-2, plus j-loop visiting both.
	add("j-loop", "p1", 10*3600+60, "p2", 10*3600+300)
	add("j-p2-early", "p2", 10*3600+120, "", 0)
	add("j-p1-late", "p1", 10*3600+240, "", 0)
	data.completeScan([]time.Time{serviceDate})

	stop := &ctdf.Stop{PrimaryIdentifier: "parent", OtherIdentifiers: []string{"p1", "p2"}}
	gotLimited, err := graph.JourneysForStopWindow(context.Background(), stop, serviceDate, serviceDate.Add(10*time.Hour), 2)
	if err != nil {
		t.Fatalf("window query failed: %v", err)
	}
	if len(gotLimited) != 2 || gotLimited[0].PrimaryIdentifier != "j-loop" || gotLimited[1].PrimaryIdentifier != "j-p2-early" {
		t.Fatalf("k-way merge limit=2 got %#v", gotLimited)
	}
	gotAll, err := graph.JourneysForStopWindow(context.Background(), stop, serviceDate, serviceDate.Add(10*time.Hour), 0)
	if err != nil {
		t.Fatalf("full window query failed: %v", err)
	}
	if len(gotAll) != 3 || gotAll[2].PrimaryIdentifier != "j-p1-late" {
		t.Fatalf("full window got %#v", gotAll)
	}
}

func TestOffWindowLazyFillDoesNotDirtyCompleteSnapshotRevision(t *testing.T) {
	day1 := time.Date(2026, time.August, 10, 0, 0, 0, 0, time.UTC)
	offWindow := day1.AddDate(0, 0, 5)
	path := filepath.Join(t.TempDir(), "snapshot.zst")
	loader := &recoveringTopologyLoader{
		fakeLoader: fakeLoader{journeys: []*ctdf.Journey{testJourney()}},
		planningTopologyLoader: planningTopologyLoader{stops: []*ctdf.Stop{
			{PrimaryIdentifier: "stop-a"}, {PrimaryIdentifier: "stop-b"}, {PrimaryIdentifier: "stop-c"},
		}},
	}
	graph := New(loader, Config{Enabled: true, SnapshotPath: path, DaysBehind: 0, DaysAhead: 0})
	if err := graph.rebuildRolling(context.Background(), day1); err != nil {
		t.Fatalf("initial rebuild: %v", err)
	}
	if !graph.completeSnapshot.Load() {
		t.Fatal("expected initial rebuild to save a complete snapshot")
	}
	savedRev := graph.snapshotRevision.Load()
	stop := &ctdf.Stop{PrimaryIdentifier: "stop-a"}
	if _, err := graph.JourneysForStop(context.Background(), stop, offWindow); err != nil {
		t.Fatalf("off-window fill: %v", err)
	}
	waitForStopComplete(t, graph, stop, offWindow)
	if graph.snapshotRevision.Load() != savedRev {
		t.Fatalf("off-window lazy fill dirtied complete snapshot revision: got %d want %d", graph.snapshotRevision.Load(), savedRev)
	}
}
