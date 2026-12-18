package departuregraph

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
)

type versionedTestLoader struct {
	*fakeLoader
	planningTopologyLoader
	versions       publicationVersions
	byDataset      map[string][]*ctdf.Journey
	readDatasets   []string
	duringScan     func()
	scanErr        error
	topologyReads  int
	fenceVersion   string
	duringTopology func()
	duringFullScan func()
}

func (l *versionedTestLoader) ScanJourneys(ctx context.Context, dates []time.Time, after string, visit func(*ctdf.Journey, string) error) error {
	if l.duringFullScan != nil {
		l.duringFullScan()
	}
	return l.fakeLoader.ScanJourneys(ctx, dates, after, visit)
}

func (l *versionedTestLoader) topologyFence(context.Context) (string, error) {
	return l.fenceVersion, nil
}

func (l *versionedTestLoader) ScanStops(ctx context.Context, visit func(*ctdf.Stop) error) error {
	l.topologyReads++
	err := l.planningTopologyLoader.ScanStops(ctx, visit)
	if l.duringTopology != nil {
		l.duringTopology()
	}
	return err
}

func (l *versionedTestLoader) publicationVersions(context.Context) (publicationVersions, error) {
	v := l.versions
	v.Datasets = maps.Clone(v.Datasets)
	return v, nil
}

func (l *versionedTestLoader) scanDatasetJourneys(_ context.Context, dataset string, _ []time.Time, visit func(*ctdf.Journey) error) error {
	l.readDatasets = append(l.readDatasets, dataset)
	if l.duringScan != nil {
		l.duringScan()
	}
	if l.scanErr != nil {
		return l.scanErr
	}
	for _, journey := range l.byDataset[dataset] {
		if err := visit(journey); err != nil {
			return err
		}
	}
	return nil
}

func versionTestJourney(id, dataset string, hour int) *ctdf.Journey {
	return &ctdf.Journey{
		PrimaryIdentifier: id,
		DataSource:        &ctdf.DataSourceReference{DatasetID: dataset, OriginalFormat: "gtfs-schedule"},
		DepartureTime:     serviceTime(int32(hour * 3600)),
		Availability:      &ctdf.Availability{Match: []ctdf.AvailabilityRule{{Type: ctdf.AvailabilityMatchAll}}},
		Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{
			OriginStopRef: "stop-a", DestinationStopRef: "stop-c",
			OriginDepartureTime: serviceTime(int32(hour * 3600)), DestinationArrivalTime: serviceTime(int32(hour*3600 + 1800)),
		}),
	}
}

func newVersionedTestLoader() *versionedTestLoader {
	a, b := versionTestJourney("a", "feed-a", 10), versionTestJourney("b", "feed-b", 11)
	return &versionedTestLoader{
		fakeLoader:             &fakeLoader{journeys: []*ctdf.Journey{a, b}},
		planningTopologyLoader: planningTopologyLoader{stops: []*ctdf.Stop{{PrimaryIdentifier: "stop-a"}, {PrimaryIdentifier: "stop-c"}}},
		versions:               publicationVersions{Datasets: map[string]datasetStamp{"feed-a": {Published: 1}, "feed-b": {Published: 1}}},
		byDataset:              map[string][]*ctdf.Journey{"feed-a": {a}, "feed-b": {b}},
	}
}

func TestPublishedDatasetRefreshReplacesOnlyChangedJourneys(t *testing.T) {
	ctx := context.Background()
	date := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	loader := newVersionedTestLoader()
	path := filepath.Join(t.TempDir(), "graph.zst")
	graph := New(loader, Config{Enabled: true, BatchSize: 1000, SnapshotPath: path})
	if err := graph.rebuildRolling(ctx, date); err != nil {
		t.Fatal(err)
	}
	if err := graph.rebuildRolling(ctx, date); err != nil || loader.scans != 1 || len(loader.readDatasets) != 0 {
		t.Fatalf("unchanged versions triggered a scan: scans=%d datasets=%v err=%v", loader.scans, loader.readDatasets, err)
	}
	// The new feed retains one identifier with a changed time and replaces
	// another. The other feed must remain untouched.
	loader.versions.Datasets["feed-a"] = datasetStamp{Published: 2}
	loader.byDataset["feed-a"] = []*ctdf.Journey{versionTestJourney("a", "feed-a", 9), versionTestJourney("new-a", "feed-a", 12)}
	if err := graph.rebuildRolling(ctx, date); err != nil {
		t.Fatal(err)
	}
	if loader.scans != 1 || len(loader.readDatasets) != 1 || loader.readDatasets[0] != "feed-a" {
		t.Fatalf("unexpected scans: full=%d datasets=%v", loader.scans, loader.readDatasets)
	}
	board, err := graph.JourneysForStop(ctx, &ctdf.Stop{PrimaryIdentifier: "stop-a"}, date)
	if err != nil || len(board) != 3 || board[0].PrimaryIdentifier != "a" || board[0].Calls[0].Departure != serviceTime(9*3600) || board[1].PrimaryIdentifier != "b" || board[2].PrimaryIdentifier != "new-a" {
		t.Fatalf("refreshed board = %+v, err=%v", board, err)
	}
	plan, err := graph.Plan(ctx, PlanRequest{OriginRefs: []string{"stop-a"}, DestinationRefs: []string{"stop-c"}, StartDateTime: date.Add(8 * time.Hour), Count: 1})
	if err != nil || len(plan.Plans) != 1 || len(plan.Plans[0].Legs) != 1 || plan.Plans[0].Legs[0].JourneyRef != "a" {
		t.Fatalf("refreshed plan = %+v, err=%v", plan, err)
	}
	// A restored checkpoint retains the versions and avoids a full rescan.
	if err := graph.Save(); err != nil {
		t.Fatal(err)
	}
	restored := New(loader, Config{Enabled: true, BatchSize: 1000, SnapshotPath: path})
	if err := restored.restore(path); err != nil {
		t.Fatal(err)
	}
	if err := restored.rebuildRolling(ctx, date); err != nil || loader.scans != 1 || len(loader.readDatasets) != 1 {
		t.Fatalf("restored versions not reused: scans=%d datasets=%v err=%v", loader.scans, loader.readDatasets, err)
	}
	delete(loader.versions.Datasets, "feed-a")
	if err := restored.rebuildRolling(ctx, date); err != nil {
		t.Fatal(err)
	}
	board, err = restored.JourneysForStop(ctx, &ctdf.Stop{PrimaryIdentifier: "stop-a"}, date)
	if err != nil || len(board) != 1 || board[0].PrimaryIdentifier != "b" {
		t.Fatalf("retired dataset remains: %+v, %v", board, err)
	}
}

func TestPublicationChangeOrFailureDoesNotPublishStagedGraph(t *testing.T) {
	ctx := context.Background()
	date := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	loader := newVersionedTestLoader()
	graph := New(loader, Config{Enabled: true, BatchSize: 1000})
	if err := graph.rebuildRolling(ctx, date); err != nil {
		t.Fatal(err)
	}
	loader.versions.Datasets["feed-a"] = datasetStamp{Published: 2}
	loader.byDataset["feed-a"] = []*ctdf.Journey{versionTestJourney("new-a", "feed-a", 9)}
	loader.duringScan = func() { loader.versions.EventRevision++ }
	if err := graph.rebuildRolling(ctx, date); !errors.Is(err, errPublicationBusy) {
		t.Fatalf("expected publication fence, got %v", err)
	}
	loader.duringScan = nil
	loader.scanErr = errors.New("scan failed")
	if err := graph.rebuildRolling(ctx, date); !errors.Is(err, loader.scanErr) {
		t.Fatalf("expected scan failure, got %v", err)
	}
	board, err := graph.JourneysForStop(ctx, &ctdf.Stop{PrimaryIdentifier: "stop-a"}, date)
	if err != nil || len(board) != 2 || board[0].PrimaryIdentifier != "a" {
		t.Fatalf("failed refresh altered serving graph: %+v, %v", board, err)
	}
	loader.scanErr = nil
	if err := graph.rebuildRolling(ctx, date); err != nil {
		t.Fatal(err)
	}
}

func TestRolloverKeepsServingAndRetriesOnlyMissingDays(t *testing.T) {
	ctx := context.Background()
	date := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	loader := newVersionedTestLoader()
	graph := New(loader, Config{Enabled: true, BatchSize: 1000})
	if err := graph.rebuildRolling(ctx, date); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	loader.duringFullScan = func() {
		close(entered)
		<-release
	}
	done := make(chan error, 1)
	go func() { done <- graph.rebuildRolling(ctx, date.AddDate(0, 0, 1)) }()
	<-entered
	plan, err := graph.Plan(ctx, PlanRequest{OriginRefs: []string{"stop-a"}, DestinationRefs: []string{"stop-c"}, StartDateTime: date.Add(8 * time.Hour), Count: 1})
	if err != nil || len(plan.Plans) != 1 || !graph.Stats().VersionsReady {
		t.Errorf("previous generation unavailable during rollover: plan=%+v err=%v", plan, err)
	}
	loader.versions.EventRevision++
	close(release)
	if err := <-done; !errors.Is(err, errPublicationBusy) {
		t.Fatalf("expected publication fence, got %v", err)
	}
	data := graph.current.Load()
	if len(data.missingRollingDates([]time.Time{date, date.AddDate(0, 0, 1)})) != 1 {
		t.Fatal("failed rollover changed completed days")
	}
	loader.duringFullScan = nil
	if err := graph.rebuildRolling(ctx, date.AddDate(0, 0, 1)); err != nil {
		t.Fatal(err)
	}
	if len(data.missingRollingDates([]time.Time{date.AddDate(0, 0, 1)})) != 0 || loader.scans != 3 {
		t.Fatalf("rollover was not retried: scans=%d", loader.scans)
	}
	board, err := graph.JourneysForStop(ctx, &ctdf.Stop{PrimaryIdentifier: "stop-a"}, date.AddDate(0, 0, 1))
	if err != nil || len(board) != 2 {
		t.Fatalf("new day board = %+v, %v", board, err)
	}
}

func TestInvalidTopologyIsReloadedEvenWhenVersionsMatch(t *testing.T) {
	ctx := context.Background()
	date := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	loader := newVersionedTestLoader()
	graph := New(loader, Config{Enabled: true, BatchSize: 1000})
	if err := graph.rebuildRolling(ctx, date); err != nil {
		t.Fatal(err)
	}
	data := graph.current.Load()
	data.mu.Lock()
	data.TopologyReady = false
	data.StaticRoutingReady = false
	data.mu.Unlock()
	if err := graph.rebuildRolling(ctx, date); err != nil {
		t.Fatal(err)
	}
	if loader.topologyReads != 2 || loader.scans != 1 || !graph.Stats().StaticRoutingReady {
		t.Fatalf("topology not recovered: reads=%d scans=%d stats=%+v", loader.topologyReads, loader.scans, graph.Stats())
	}
}

func TestVersionedPartialSnapshotResumesAtCursor(t *testing.T) {
	ctx := context.Background()
	date := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	loader := newVersionedTestLoader()
	loader.failScanAfter = 1
	config := Config{Enabled: true, BatchSize: 1, SnapshotPath: filepath.Join(t.TempDir(), "partial.zst")}
	graph := New(loader, config)
	if err := graph.rebuildRolling(ctx, date); err == nil {
		t.Fatal("expected interrupted baseline")
	}
	if err := graph.save(config.SnapshotPath, graph.current.Load()); err != nil {
		t.Fatal(err)
	}
	loader.scanVisits = nil
	restored := New(loader, config)
	if err := restored.restore(config.SnapshotPath); err != nil {
		t.Fatal(err)
	}
	if err := restored.rebuildRolling(ctx, date); err != nil {
		t.Fatal(err)
	}
	if loader.scanVisits["a"] != 0 || loader.scanVisits["b"] != 1 || !restored.Stats().VersionsReady {
		t.Fatalf("partial baseline was restarted: visits=%v stats=%+v", loader.scanVisits, restored.Stats())
	}
}

func TestNewDatasetAndFullPublication(t *testing.T) {
	ctx := context.Background()
	date := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	loader := newVersionedTestLoader()
	graph := New(loader, Config{Enabled: true, BatchSize: 1000})
	if err := graph.rebuildRolling(ctx, date); err != nil {
		t.Fatal(err)
	}
	loader.versions.Datasets["feed-c"] = datasetStamp{Published: 1}
	loader.byDataset["feed-c"] = []*ctdf.Journey{versionTestJourney("c", "feed-c", 12)}
	if err := graph.rebuildRolling(ctx, date); err != nil || len(loader.readDatasets) != 1 || loader.readDatasets[0] != "feed-c" {
		t.Fatalf("new dataset: reads=%v err=%v", loader.readDatasets, err)
	}
	// A full collection publication changes the full revision even if no
	// individual published checkpoint is available.
	loader.versions.FullRevision++
	loader.fakeLoader.journeys = []*ctdf.Journey{versionTestJourney("full", "feed-a", 8)}
	if err := graph.rebuildRolling(ctx, date); err != nil || loader.scans != 2 {
		t.Fatalf("full publication: scans=%d err=%v", loader.scans, err)
	}
	board, err := graph.JourneysForStop(ctx, &ctdf.Stop{PrimaryIdentifier: "stop-a"}, date)
	if err != nil || len(board) != 1 || board[0].PrimaryIdentifier != "full" {
		t.Fatalf("full publication board=%+v err=%v", board, err)
	}
}

func TestRefreshRejectsEarlierLazyFill(t *testing.T) {
	ctx := context.Background()
	date := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	loader := newVersionedTestLoader()
	graph := New(loader, Config{Enabled: true, BatchSize: 1000})
	if err := graph.rebuildRolling(ctx, date); err != nil {
		t.Fatal(err)
	}
	data := graph.current.Load()
	oldFill := &pendingStopFill{data: data, generation: data.fillGeneration.Load(), day: makeDayKey(date.AddDate(0, 0, 10)), canonical: "stop-a", journeys: loader.byDataset["feed-a"]}
	loader.versions.Datasets["feed-a"] = datasetStamp{Published: 2}
	loader.byDataset["feed-a"] = nil
	if err := graph.rebuildRolling(ctx, date); err != nil {
		t.Fatal(err)
	}
	graph.applyPendingStopFill(oldFill)
	if data.stopComplete(oldFill.day, oldFill.canonical) {
		t.Fatal("a fill from the previous publication was applied")
	}
}

func TestEmptyRollingUpdateInvalidatesOffWindowStopCompleteness(t *testing.T) {
	ctx := context.Background()
	date := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	outside := date.AddDate(0, 0, 5)
	loader := newVersionedTestLoader()
	graph := New(loader, Config{Enabled: true, BatchSize: 1000})
	if err := graph.rebuildRolling(ctx, date); err != nil {
		t.Fatal(err)
	}
	data := graph.current.Load()
	data.markStopComplete(makeDayKey(outside), "stop-a")
	journey := versionTestJourney("new-c", "feed-c", 12)
	journey.Availability = &ctdf.Availability{Match: []ctdf.AvailabilityRule{{Type: ctdf.AvailabilityDate, Value: outside.Format(ctdf.YearMonthDayFormat)}}}
	loader.versions.Datasets["feed-c"] = datasetStamp{Published: 1}
	loader.byDataset["feed-c"] = []*ctdf.Journey{journey}
	loader.fakeLoader.journeys = []*ctdf.Journey{journey}
	if err := graph.rebuildRolling(ctx, date); err != nil {
		t.Fatal(err)
	}
	if data.stopComplete(makeDayKey(outside), "stop-a") {
		t.Fatal("off-window stop remained complete after an empty rolling update")
	}
	board, err := graph.JourneysForStop(ctx, &ctdf.Stop{PrimaryIdentifier: "stop-a"}, outside)
	if err != nil || len(board) != 1 || board[0].PrimaryIdentifier != "new-c" {
		t.Fatalf("off-window board = %+v, %v", board, err)
	}
}

func TestUnversionedSnapshotRequiresVerifiedBaseline(t *testing.T) {
	ctx := context.Background()
	date := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	loader := newVersionedTestLoader()
	path := filepath.Join(t.TempDir(), "legacy.zst")
	legacy := New(loader.fakeLoader, Config{Enabled: true, BatchSize: 1000, SnapshotPath: path})
	if err := legacy.current.Load().loadTopology(ctx, loader.planningTopologyLoader); err != nil {
		t.Fatal(err)
	}
	if err := legacy.rebuildRolling(ctx, date); err != nil {
		t.Fatal(err)
	}
	graph := New(loader, Config{Enabled: true, BatchSize: 1000, SnapshotPath: path})
	if err := graph.restore(path); err != nil {
		t.Fatal(err)
	}
	if graph.Stats().VersionsReady {
		t.Fatal("unversioned snapshot was accepted as current")
	}
	if err := graph.rebuildRolling(ctx, date); err != nil || loader.scans != 2 || !graph.Stats().VersionsReady {
		t.Fatalf("baseline not rebuilt: scans=%d stats=%+v err=%v", loader.scans, graph.Stats(), err)
	}
}

func TestPublishedTopologyRefreshAndFence(t *testing.T) {
	ctx := context.Background()
	date := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	loader := newVersionedTestLoader()
	path := filepath.Join(t.TempDir(), "graph.zst")
	graph := New(loader, Config{Enabled: true, BatchSize: 1000, SnapshotPath: path})
	if err := graph.rebuildRolling(ctx, date); err != nil {
		t.Fatal(err)
	}
	loader.stops = []*ctdf.Stop{{PrimaryIdentifier: "stop-a", OtherIdentifiers: []string{"alias-a"}}, {PrimaryIdentifier: "stop-c"}, {PrimaryIdentifier: "stop-d"}}
	loader.transfers = []*ctdf.StopTransfer{{FromStopRef: "stop-c", ToStopRef: "stop-d", Type: ctdf.StopTransferTypeNearbyWalk, TotalDurationSeconds: 60, FromTripRef: "a"}}
	loader.versions.Topology = topologyStamp{Stops: 2, Transfers: 3}
	loader.duringTopology = func() { loader.fenceVersion = "changed" }
	if err := graph.rebuildRolling(ctx, date); !errors.Is(err, errPublicationBusy) {
		t.Fatalf("expected topology fence, got %v", err)
	}
	data := graph.current.Load()
	data.mu.RLock()
	oldAlias := data.resolveStopSet([]string{"alias-a"})
	data.mu.RUnlock()
	if len(oldAlias) != 0 {
		t.Fatal("failed refresh changed the serving topology")
	}
	loader.duringTopology = nil
	if err := graph.rebuildRolling(ctx, date); err != nil {
		t.Fatal(err)
	}
	if len(loader.readDatasets) != 0 || loader.scans != 1 || loader.topologyReads != 3 {
		t.Fatalf("unexpected scans full=%d datasets=%v topology=%d", loader.scans, loader.readDatasets, loader.topologyReads)
	}
	data.mu.RLock()
	aliases := data.resolveStopSet([]string{"alias-a"})
	newStop := data.resolveStopSet([]string{"stop-d"})
	transfers, restrictions := len(data.Transfers), len(data.TransferRestrictions)
	data.mu.RUnlock()
	if len(aliases) != 1 || len(newStop) != 1 || transfers != 1 || restrictions != 1 {
		t.Fatalf("topology not installed aliases=%v new=%v transfers=%d restrictions=%d", aliases, newStop, transfers, restrictions)
	}
	if err := graph.Save(); err != nil {
		t.Fatal(err)
	}
	restored := New(loader, Config{Enabled: true, BatchSize: 1000, SnapshotPath: path})
	if err := restored.restore(path); err != nil {
		t.Fatal(err)
	}
	if err := restored.rebuildRolling(ctx, date); err != nil || loader.topologyReads != 3 {
		t.Fatalf("restored topology rescanned: %d, %v", loader.topologyReads, err)
	}
}
