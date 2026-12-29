package departuregraph

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sort"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
)

const (
	datasetVersionCheckInterval = time.Minute
	refreshQuietPeriod          = 3 * time.Minute
	refreshMaxWait              = 15 * time.Minute
	transferCatchUpMaxWait      = 90 * time.Minute
)

var errPublicationBusy = errors.New("journey publication changed or is in progress")

type datasetStamp struct {
	Published     int64
	WriteRevision int64
}

type topologyStamp struct {
	Stops           int64
	Transfers       int64
	DirectTransfers int64
}

type publicationVersions struct {
	FullRevision  int64
	EventRevision int64
	Topology      topologyStamp
	Datasets      map[string]datasetStamp
	// Scheduling hint only. The actual transfer version is in Topology.
	TransfersBehind bool
}

type versionedLoader interface {
	publicationVersions(context.Context) (publicationVersions, error)
	scanDatasetJourneys(context.Context, string, []time.Time, func(*ctdf.Journey) error) error
}

func samePublication(a, b publicationVersions) bool {
	return a.FullRevision == b.FullRevision && a.EventRevision == b.EventRevision && a.Topology == b.Topology && maps.Equal(a.Datasets, b.Datasets)
}

// Keep only the latest publication while the serving graph is complete.
// Every scan still diffs against the installed generation, so intervening
// replacements and removals are applied together.
type refreshWindow struct {
	first, changed time.Time
	latest         publicationVersions
}

func (w *refreshWindow) wait(now time.Time, versions publicationVersions, datasets int) bool {
	if w.first.IsZero() {
		w.first = now
		log.Info().Int("datasets", datasets).Bool("transfers_behind", versions.TransfersBehind).Msg("Departure graph waiting for import publications")
	}
	if w.changed.IsZero() || !samePublication(w.latest, versions) {
		w.changed = now
		w.latest = versions
	}
	// The batch runner publishes journeys before refreshing stop services
	// and building transfers. An independent or interrupted import may never
	// advance that checkpoint, so it cannot be a hard publication fence.
	elapsed := now.Sub(w.first)
	if datasets > 1 && versions.TransfersBehind {
		return elapsed < transferCatchUpMaxWait
	}
	return elapsed < refreshMaxWait && now.Sub(w.changed) < refreshQuietPeriod
}

// rebuildRolling checks published versions before doing any timetable work.
// A restored checkpoint without version metadata needs one complete scan.
func (g *Graph) rebuildRolling(ctx context.Context, now time.Time) error {
	loader, versioned := g.loader.(versionedLoader)
	if !versioned {
		if err := g.rebuildRollingData(ctx, now); err != nil {
			return err
		}
		g.saveAfterRefresh()
		return nil
	}
	versions, err := loader.publicationVersions(ctx)
	if err != nil {
		// A busy or failed poll is not evidence of a quiet interval.
		g.refresh.changed = time.Time{}
		return err
	}
	data := g.current.Load()
	data.mu.RLock()
	ready := data.VersionsReady
	known := data.DatasetVersions != nil
	sameFull := data.FullRevision == versions.FullRevision
	sameDatasets := maps.Equal(data.DatasetVersions, versions.Datasets)
	validTopology := data.validTopologyLocked()
	serving := validTopology && data.StaticRoutingReady && len(data.Journeys) > 0
	matchingTopology := data.TopologyVersion == versions.Topology && validTopology
	sameTopology := matchingTopology && data.StaticRoutingReady
	resumable := len(data.ScanDays) > 0 && known && sameFull && sameDatasets && matchingTopology
	previousTransfers := len(data.Transfers)
	previous := maps.Clone(data.DatasetVersions)
	data.mu.RUnlock()

	if !ready || !sameFull {
		g.refresh = refreshWindow{}
		fence, err := readTopologyFence(ctx, g.loader)
		if err != nil {
			return err
		}
		if !resumable {
			// Release the old graph before scanning. Board requests use the live
			// timetable until the new graph has a verified version baseline.
			data = newGraphData()
			data.DatasetVersions = maps.Clone(versions.Datasets)
			data.FullRevision = versions.FullRevision
			data.TopologyVersion = versions.Topology
			g.current.Store(data)
			g.snapshotRevision.Add(1)
		}
		if err := g.rebuildRollingData(ctx, now); err != nil {
			return err
		}
		if err := confirmPublication(ctx, loader, versions); err != nil {
			return err
		}
		if err := confirmTopologyFence(ctx, g.loader, fence); err != nil {
			// The partial topology may have overlapped a publication.
			data.mu.Lock()
			data.FullRevision = -1 // An unverified partial scan cannot be resumed.
			data.mu.Unlock()
			return err
		}
		g.markVersionsReady(data, versions)
		g.saveAfterRefresh()
		return nil
	}

	dates := rollingDates(now, g.config.DaysBehind, g.config.DaysAhead)
	missing := data.missingRollingDates(dates)
	if sameDatasets && sameTopology && len(missing) == 0 {
		g.refresh = refreshWindow{}
		return nil
	}

	changed := changedDatasets(previous, versions.Datasets)
	// Never defer a cold build, missing routing indexes or a day rollover.
	if g.config.BackgroundEnabled && serving && len(missing) == 0 {
		// A raw import can add a row before any journeys are published.
		// Missing and zero stamps are equivalent for scheduling only. A
		// retired published dataset still counts, and the scan diff stays intact.
		journeyChanges := 0
		for _, id := range changed {
			if previous[id] != versions.Datasets[id] {
				journeyChanges++
			}
		}
		if g.refresh.wait(now, versions, journeyChanges) {
			return nil
		}
	}
	staged := newGraphData()
	var topology *graphData
	var fence string
	if !sameTopology {
		topologyLoader, ok := g.loader.(TopologyLoader)
		if !ok {
			return errors.New("departure graph topology loader is not configured")
		}
		fence, err = readTopologyFence(ctx, g.loader)
		if err != nil {
			return err
		}
		topology = newGraphData()
		if err := topology.buildTopology(ctx, topologyLoader, previousTransfers, true); err != nil {
			return err
		}
	}
	g.metrics.build.begin(0, 0)
	for _, dataset := range changed {
		if _, exists := versions.Datasets[dataset]; !exists {
			continue // A retired dataset has no replacement.
		}
		err = loader.scanDatasetJourneys(ctx, dataset, dates, func(journey *ctdf.Journey) error {
			if journey == nil || journey.Availability == nil {
				return nil
			}
			for _, date := range dates {
				if journey.Availability.MatchDate(date) && staged.addJourney(makeDayKey(date), journey) {
					g.metrics.build.scanned(1)
				}
			}
			return nil
		})
		if err != nil {
			g.metrics.build.finish(err)
			return fmt.Errorf("stage departure graph dataset %q: %w", dataset, err)
		}
	}
	if len(missing) > 0 {
		// Keep serving the previous generation while the new days are scanned.
		// A concurrent publication discards this staging graph without disturbing
		// the completed days or requiring a fresh full scan.
		processed := 0
		err = g.loader.ScanJourneys(ctx, missing, "", func(journey *ctdf.Journey, _ string) error {
			if journey != nil && journey.Availability != nil {
				for _, date := range missing {
					if journey.Availability.MatchDate(date) && staged.addJourney(makeDayKey(date), journey) {
						g.metrics.build.scanned(1)
					}
				}
			}
			processed++
			if processed%g.config.BatchSize == 0 && g.config.BatchPause > 0 {
				timer := time.NewTimer(g.config.BatchPause)
				select {
				case <-ctx.Done():
					timer.Stop()
					return ctx.Err()
				case <-timer.C:
				}
			}
			return nil
		})
		if err != nil {
			g.metrics.build.finish(err)
			return fmt.Errorf("stage departure graph rolling days: %w", err)
		}
	}
	// The merge resolves stops from the packed string table and never
	// consults the staging template or stop indexes.
	staged.TemplateHashes, staged.StopIDs = nil, nil
	err = confirmPublication(ctx, loader, versions)
	if err == nil && topology != nil {
		err = confirmTopologyFence(ctx, g.loader, fence)
	}
	if err == nil {
		data.replaceDatasets(staged, topology, changed, dates, versions)
	}
	g.metrics.build.finish(err)
	if err != nil {
		return err
	}
	g.refresh = refreshWindow{}
	g.snapshotRevision.Add(1)
	log.Info().Strs("datasets", changed).Bool("topology", !sameTopology).Msg("Departure graph refreshed published versions")
	// The snapshotter coalesces incremental refreshes into its scheduled save.
	return nil
}

func (g *Graph) markVersionsReady(data *graphData, versions publicationVersions) {
	data.checkpointMu.Lock()
	defer data.checkpointMu.Unlock()
	data.mu.Lock()
	defer data.mu.Unlock()
	data.DatasetVersions = maps.Clone(versions.Datasets)
	data.FullRevision = versions.FullRevision
	data.TopologyVersion = versions.Topology
	data.VersionsReady = true
	g.snapshotRevision.Add(1)
}

// The Mongo loader fences topology scans against the stop linker and transfer
// builder. Other loaders can supply an immutable topology without a fence.
func readTopologyFence(ctx context.Context, loader Loader) (string, error) {
	if fenced, ok := loader.(interface {
		topologyFence(context.Context) (string, error)
	}); ok {
		return fenced.topologyFence(ctx)
	}
	return "", nil
}

func confirmTopologyFence(ctx context.Context, loader Loader, before string) error {
	after, err := readTopologyFence(ctx, loader)
	if err != nil {
		return err
	}
	if before != after {
		return errPublicationBusy
	}
	return nil
}

func confirmPublication(ctx context.Context, loader versionedLoader, before publicationVersions) error {
	after, err := loader.publicationVersions(ctx)
	if err != nil {
		return err
	}
	if !samePublication(before, after) {
		return errPublicationBusy
	}
	return nil
}

func changedDatasets(before, after map[string]datasetStamp) []string {
	changed := make(map[string]struct{})
	for id, stamp := range before {
		if other, exists := after[id]; !exists || other != stamp {
			changed[id] = struct{}{}
		}
	}
	for id := range after {
		if _, exists := before[id]; !exists {
			changed[id] = struct{}{}
		}
	}
	result := make([]string, 0, len(changed))
	for id := range changed {
		result = append(result, id)
	}
	sort.Strings(result)
	return result
}

// Replace the changed datasets as one graph transaction. The packed departure
// and routing indexes are shared across datasets, so they are compacted and
// rebuilt once per batch. The unchanged timetables are never read from MongoDB.
func (d *graphData) replaceDatasets(staged, topology *graphData, changed []string, dates []time.Time, versions publicationVersions) {
	discard := make(map[string]struct{}, len(changed))
	for _, id := range changed {
		discard[id] = struct{}{}
	}
	d.checkpointMu.Lock()
	defer d.checkpointMu.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	// A completed off-window stop can also have gained or lost journeys, even
	// when the changed dataset has no journeys in the rolling window.
	if len(changed) > 0 {
		d.fillGeneration.Add(1)
		d.CompleteStops = map[bucketKey]bool{}
	}
	hasOld := false
	for _, record := range d.Journeys {
		if _, hasOld = discard[d.stringView(record.DatasetID)]; hasOld {
			break
		}
	}
	newDays := make(map[dayKey]struct{})
	keep := make(map[dayKey]bool, len(dates))
	for _, date := range dates {
		day := makeDayKey(date)
		keep[day] = true
		if !d.CompleteDays[day] {
			newDays[day] = struct{}{}
		}
	}
	if !hasOld && len(staged.Journeys) == 0 && topology == nil && len(newDays) == 0 {
		// A version can describe a dataset without any journeys.
		d.DatasetVersions = maps.Clone(versions.Datasets)
		d.FullRevision = versions.FullRevision
		d.VersionsReady = true
		return
	}
	// Both readers and checkpoints are excluded. Release the old derived
	// indexes before allocating the string lookup and merging the new data.
	d.clearStaticRoutingIndexesLocked()
	d.ensureStringIndexLocked()
	if topology != nil {
		d.installTopologyLocked(topology)
	}
	if !hasOld && len(staged.Journeys) == 0 && len(newDays) == 0 {
		d.sealBuildIndexesLocked()
		d.buildStaticRoutingIndexesLocked()
		d.DatasetVersions = maps.Clone(versions.Datasets)
		d.FullRevision = versions.FullRevision
		d.TopologyVersion = versions.Topology
		d.VersionsReady = true
		return
	}
	oldCount := len(d.Journeys)
	d.mergeStagedLocked(staged, oldCount, discard)
	for day := range keep {
		d.CompleteDays[day] = true
	}
	for day := range d.CompleteDays {
		if !keep[day] {
			delete(d.CompleteDays, day)
		}
	}
	merged := d.compactRollingDaysExcludingLocked(keep, oldCount, discard)
	d.sortDepartureBucketsLocked(newDays, merged)
	d.sealBuildIndexesLocked()
	d.buildStaticRoutingIndexesLocked()
	d.DatasetVersions = maps.Clone(versions.Datasets)
	d.FullRevision = versions.FullRevision
	d.TopologyVersion = versions.Topology
	d.VersionsReady = true
}

func (g *Graph) saveAfterRefresh() {
	if g.config.SnapshotPath != "" {
		if err := g.saveTracked(g.config.SnapshotPath, g.current.Load()); err != nil {
			log.Error().Err(err).Str("path", g.config.SnapshotPath).Msg("Departure graph snapshot save failed")
		}
	}
}
