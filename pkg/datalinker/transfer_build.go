package datalinker

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/datasetversion"
	"github.com/travigo/travigo/pkg/stopservices"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const transferReadBatch = 512

// Only values that affect the generated graph participate in its fingerprint.
func transferRules(config StopTransferBuildConfig) string {
	return fmt.Sprintf("v2/%d/%d/%g/%d/%d", config.MaxDistanceMetres, config.MinChangeSeconds, config.WalkSpeedMetresPerSec, config.MaxNearbyTransfersPerStop, config.SameStopGroupMultiplier)
}

type transferBuildCheckpoint struct {
	FullRepair      bool              `bson:"fullrepair"`
	Rules           string            `bson:"transferrules"`
	Linked          string            `bson:"linkedrevision"`
	Services        map[string]string `bson:"servicegenerations"`
	ServiceRevision int64             `bson:"stopservicesrevision"`
	FilterActive    bool              `bson:"servicefilteractive"`
	RebuildAfter    time.Time         `bson:"rebuildafter"`
}

func BuildStopTransfers(config StopTransferBuildConfig) (err error) {
	config = config.withDefaults()
	if config.MaxNearbyTransfersPerStop > transferRepairMaxNearbyPerStop {
		return fmt.Errorf("max nearby transfers per stop must not exceed %d", transferRepairMaxNearbyPerStop)
	}
	ctx := context.Background()
	db := database.Instance.Database
	// Standalone servers do not support the transaction used to fence a writer
	// against a replacement worker. Keep the existing full-build path there.
	var hello struct {
		SetName string `bson:"setName"`
		Msg     string `bson:"msg"`
	}
	if err = db.RunCommand(ctx, bson.D{{Key: "hello", Value: 1}}).Decode(&hello); err != nil {
		return err
	}
	if hello.SetName == "" && hello.Msg != "isdbgrid" {
		return buildStandaloneStopTransfers(config)
	}
	lease, err := acquireTransferBuild(ctx)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lease.Release(ctx)) }()
	if err := lease.CleanupExpiredRepairStages(ctx); err != nil {
		return fmt.Errorf("clean prior stop-transfer repair stages: %w", err)
	}
	return buildIncrementalTransfers(ctx, lease, config, stopProvidingDatasetIDs())
}

func buildIncrementalTransfers(ctx context.Context, lease *transferBuildLease, config StopTransferBuildConfig, sourceIDs []string) error {
	start := time.Now()
	versions := database.GetCollection("dataset_versions")
	filter := bson.M{"dataset": datasetversion.StopTransfersDataset}
	var cp transferBuildCheckpoint
	if err := versions.FindOne(ctx, filter).Decode(&cp); err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return err
	}
	changedSources, err := datasetversion.ChangedDatasets(ctx, datasetversion.StopTransfersDataset, sourceIDs)
	if err != nil {
		return err
	}
	if err = ensureStopLinksCurrent(ctx, changedSources); err != nil {
		return err
	}
	if !cp.RebuildAfter.IsZero() {
		var linked ctdf.DatasetVersion
		if err = versions.FindOne(ctx, bson.M{"dataset": datasetversion.LinkerDataset("stop")}).Decode(&linked); err != nil {
			return err
		}
		if !linked.LastModified.After(cp.RebuildAfter) {
			return errors.New("link stops after dataset retirement before rebuilding stop transfers")
		}
	}
	ids, linkRevision, full, err := ReadLinkedStopChanges(ctx, cp.Linked)
	if err != nil {
		return err
	}
	view, err := stopservices.CurrentTransferMembershipView(ctx, lease.db)
	if err != nil {
		return err
	}
	if !view.Current {
		return errors.New("cannot build transfers until stop services are current")
	}
	serviceRevision := view.Revision
	hasPending, err := lease.HasPending(ctx)
	if err != nil {
		return err
	}
	rules := transferRules(config)
	bootstrap := cp.Rules == ""
	rebuildAll := rules != cp.Rules || cp.FullRepair
	// A pre-journal linker can only be consumed through a full snapshot diff.
	if linkRevision == "" && cp.Linked == "" && !bootstrap && len(changedSources) == 0 && cp.RebuildAfter.IsZero() {
		full = false
	}
	serviceViewChanged := serviceRevision != cp.ServiceRevision || !maps.Equal(view.Generations, cp.Services) || view.Active != cp.FilterActive
	var refChanges map[string]bool
	membershipOverflow := false
	if serviceViewChanged && !full && !rebuildAll && !hasPending && cp.RebuildAfter.IsZero() && view.Active == cp.FilterActive {
		refChanges, membershipOverflow, err = stopservices.TransferMembershipChanges(ctx, lease.db, view, cp.Services, 20000)
		if err != nil {
			return err
		}
	}
	fullRepair := full || rebuildAll || hasPending || membershipOverflow || view.Active != cp.FilterActive || !cp.RebuildAfter.IsZero()
	repair := func(reason string) error {
		log.Info().Str("reason", reason).Bool("journal_gap", full).
			Bool("rules_changed", rules != cp.Rules).Bool("prior_repair", cp.FullRepair).
			Bool("dirty", hasPending).Bool("membership_overflow", membershipOverflow).
			Bool("filter_changed", view.Active != cp.FilterActive).Bool("retirement", !cp.RebuildAfter.IsZero()).
			Msg("Staging stop-transfer repair")
		// Retirement requires a fresh global snapshot, but its diff includes
		// removed stops and both sides of changed neighbourhoods.
		canDiff := !rebuildAll && !hasPending && view.Active == cp.FilterActive
		return buildStreamingTransferRepair(ctx, lease, config, start, cp, linkRevision, changedSources, rules, view, canDiff)
	}
	if fullRepair {
		return repair("checkpoint")
	}
	if len(ids) == 0 && len(refChanges) == 0 && !serviceViewChanged && linkRevision == cp.Linked && len(changedSources) == 0 && cp.RebuildAfter.IsZero() {
		return nil
	}
	inputsStarted := time.Now()
	old := make(map[string]transferSnapshot)
	fresh, err := readTransferInputs(ctx, ids, refChanges, view)
	if errors.Is(err, errTransferRepairLimit) {
		return repair("input limit")
	}
	if err != nil {
		return err
	}
	keys := append(slices.Clone(ids), slices.Collect(maps.Keys(fresh))...)
	remainingSnapshotCount := maxTransferIncrementalNeighborhood - len(fresh)
	remainingSnapshotBudget := transferRepairMaxCandidateBytes - transferSnapshotMapMemoryEstimate(fresh)
	err = loadTransferSnapshotIDs(ctx, keys, old, remainingSnapshotCount, remainingSnapshotBudget)
	if errors.Is(err, errTransferRepairLimit) {
		return repair("snapshot limit")
	}
	if err != nil {
		return err
	}
	changed := changedTransferInputs(old, fresh, ids, false)
	inputsDuration := time.Since(inputsStarted)
	planStarted := time.Now()
	ix, affected, err := planTransferOrigins(ctx, config, old, fresh, changed, nil, false, false, false, remainingSnapshotCount, remainingSnapshotBudget)
	if err != nil {
		if errors.Is(err, errTransferRepairLimit) {
			return repair("neighbourhood limit")
		}
		return err
	}
	origins := slices.Sorted(maps.Keys(affected))
	planDuration := time.Since(planStarted)
	// Record affected origins before mutating edges so a crashed incremental
	// batch is replayed by the next full repair.
	err = lease.MarkDirty(ctx, origins)
	if err != nil {
		return err
	}
	hasPending = len(origins) > 0
	var inserted, updated, deleted int64
	var computeDuration, writeDuration time.Duration
	maxBatch := min(config.BatchSize, transferRepairOriginBatch)
	for offset, size := 0, maxBatch; offset < len(origins); {
		batch := origins[offset:min(len(origins), offset+size)]
		computeStarted := time.Now()
		edges, err := ix.edgesForOriginsBounded(batch, transferRepairMaxEdges)
		if err == nil && transferEdgeReferenceBytes(edges) > transferRepairQueryBytes {
			err = errTransferRepairLimit
		}
		computeDuration += time.Since(computeStarted)
		var i, u, d int64
		if err == nil {
			writeStarted := time.Now()
			err = lease.WithBatch(ctx, func(tx context.Context) error {
				var writeErr error
				i, u, d, writeErr = reconcileTransferEdges(tx, batch, edges, config)
				return writeErr
			})
			writeDuration += time.Since(writeStarted)
		}
		if errors.Is(err, errTransferRepairLimit) {
			if len(batch) == 1 {
				return repair("single origin edge limit")
			}
			size = len(batch) / 2
			continue
		}
		if err != nil {
			return err
		}
		offset += len(batch)
		size = min(maxBatch, size*2)
		inserted += i
		updated += u
		deleted += d
	}
	for batch := range slices.Chunk(slices.Collect(maps.Keys(changed)), transferReadBatch) {
		var add []transferSnapshot
		var drop []string
		for _, id := range batch {
			if s, ok := fresh[id]; ok {
				add = append(add, s)
			} else {
				drop = append(drop, id)
			}
		}
		if err = lease.WithBatch(ctx, func(tx context.Context) error { return lease.SaveSnapshots(tx, add, drop) }); err != nil {
			return err
		}
	}
	// Use the observed revisions. An import that completes later remains pending.
	err = lease.WithBatch(ctx, func(tx context.Context) error {
		_, latest, _, err := ReadLinkedStopChanges(tx, linkRevision)
		if err != nil {
			return err
		}
		rev, stable, err := stopservices.CurrentRevision(tx, lease.db)
		if err != nil {
			return err
		}
		if latest != linkRevision || !stable || rev != serviceRevision {
			return errors.New("stop transfer inputs changed during generation")
		}
		if err := stopservices.ConfirmTransferMembershipView(tx, lease.db, view); err != nil {
			return err
		}
		checkpointFilter := maps.Clone(filter)
		if !cp.RebuildAfter.IsZero() {
			checkpointFilter["rebuildafter"] = cp.RebuildAfter
		}
		fields := bson.M{"lastmodified": start.Add(-time.Millisecond), "transferrules": rules, "linkedrevision": linkRevision, "servicegenerations": view.Generations, "stopservicesrevision": view.Revision, "servicefilteractive": view.Active}
		unset := bson.M{"servicestoprefshash": "", "standalonerules": "", "fullrepair": ""}
		if !cp.RebuildAfter.IsZero() {
			unset["rebuildafter"] = ""
		}
		res, err := versions.UpdateOne(tx, checkpointFilter, bson.M{"$set": fields, "$unset": unset}, options.Update().SetUpsert(cp.RebuildAfter.IsZero()))
		if err == nil && res.MatchedCount+res.UpsertedCount != 1 {
			return errors.New("stop transfer rebuild request changed during build")
		}
		return err
	})
	if err != nil {
		return err
	}
	for batch := range slices.Chunk(origins, transferReadBatch) {
		if err = lease.WithBatch(ctx, func(tx context.Context) error { return lease.ClearDirty(tx, batch) }); err != nil {
			return err
		}
	}
	log.Info().
		Bool("full_input_scan", full).
		Int("changed_datasets", len(changedSources)).
		Int("live_stops_read", len(fresh)).
		Int("changed_stops", len(changed)).
		Int("affected_origins", len(origins)).
		Int64("inserted", inserted).Int64("updated", updated).Int64("deleted", deleted).
		Dur("read_inputs", inputsDuration).Dur("plan_origins", planDuration).
		Dur("generate_edges", computeDuration).Dur("reconcile_edges", writeDuration).
		Dur("duration", time.Since(start)).Msg("Reconciled generated stop transfers")
	return nil
}

func changedTransferInputs(old, fresh map[string]transferSnapshot, ids []string, full bool) map[string]bool {
	// On a delta read an absent canonical ID is a deletion only when the linker
	// reported that ID. Stops found via alias membership are always current rows.
	changed := map[string]bool{}
	for id, s := range fresh {
		if prev, ok := old[id]; !ok || !reflect.DeepEqual(prev, s) {
			changed[id] = true
		}
	}
	removed := func(id string) {
		if _, exists := fresh[id]; !exists {
			if _, was := old[id]; was {
				changed[id] = true
			}
		}
	}
	if full {
		for id := range old {
			removed(id)
		}
	} else {
		for _, id := range ids {
			removed(id)
		}
	}
	return changed
}

func planTransferOrigins(ctx context.Context, config StopTransferBuildConfig, old, fresh map[string]transferSnapshot, changed, pending map[string]bool, full, rebuildAll, bootstrap bool, snapshotBudget ...int) (*transferIndex, map[string]bool, error) {
	affected := make(map[string]bool, len(pending))
	maps.Copy(affected, pending)
	maxSnapshotCount := maxTransferIncrementalNeighborhood
	maxSnapshotBytes := transferRepairMaxCandidateBytes
	if len(snapshotBudget) > 0 {
		maxSnapshotCount = snapshotBudget[0]
	}
	if len(snapshotBudget) > 1 {
		maxSnapshotBytes = snapshotBudget[1]
	}
	var ix *transferIndex
	if len(changed) == 0 && len(pending) == 0 && !rebuildAll {
		return nil, affected, nil
	}

	if !full {
		seeds := make([]transferSnapshot, 0, 2*len(changed))
		for id := range changed {
			if s, ok := old[id]; ok {
				seeds = append(seeds, s)
			}
			if s, ok := fresh[id]; ok {
				seeds = append(seeds, s)
			}
		}
		if err := loadTransferNeighbourhood(ctx, seeds, config.MaxDistanceMetres, old, maxSnapshotCount, maxSnapshotBytes); err != nil {
			return nil, nil, err
		}
	}
	makeIndex := func() *transferIndex {
		rows := make([]*transferStop, 0, len(old)+len(fresh))
		for id, s := range old {
			if !changed[id] {
				rows = append(rows, s.stop(len(rows)))
			}
		}
		for id := range changed {
			if s, ok := fresh[id]; ok {
				rows = append(rows, s.stop(len(rows)))
			}
		}
		return newTransferIndex(rows, config)
	}
	ix = makeIndex()
	if rebuildAll {
		for id := range old {
			affected[id] = true
		}
		for id := range fresh {
			affected[id] = true
		}
		if bootstrap {
			if err := includeLegacyTransferOrigins(ctx, affected); err != nil {
				return nil, nil, err
			}
		}
	} else {
		maps.Copy(affected, ix.affected(old, changed))
	}
	if !full && len(affected) > 0 {
		// An affected neighbour can pick a replacement on the opposite side of its
		// radius. Fetch that second neighbourhood before selecting the nearest N.
		seeds := make([]transferSnapshot, 0, len(affected))
		for id := range affected {
			if s, ok := fresh[id]; ok {
				seeds = append(seeds, s)
			} else if s, ok := old[id]; ok {
				seeds = append(seeds, s)
			}
		}
		if err := loadTransferNeighbourhood(ctx, seeds, config.MaxDistanceMetres, old, maxSnapshotCount, maxSnapshotBytes); err != nil {
			return nil, nil, err
		}
		ix = makeIndex()
	}

	return ix, affected, nil
}

// Stream origins so the migration also removes legacy edges whose origins
// disappeared before snapshots existed, without MongoDB's distinct size limit.
func includeLegacyTransferOrigins(ctx context.Context, into map[string]bool) error {
	cur, err := database.GetCollection("stop_transfers").Aggregate(ctx, mongo.Pipeline{
		{{Key: "$match", Value: bson.M{"datasource.originalformat": stopTransferGeneratorFormat}}},
		{{Key: "$group", Value: bson.M{"_id": "$fromstopref"}}},
	}, options.Aggregate().SetAllowDiskUse(true))
	if err != nil {
		return err
	}
	defer cur.Close(ctx)
	for cur.Next(ctx) {
		var row struct {
			ID string `bson:"_id"`
		}
		if err := cur.Decode(&row); err != nil {
			return err
		}
		into[row.ID] = true
	}
	return cur.Err()
}

func readTransferInputs(ctx context.Context, ids []string, changedRefs map[string]bool, view *stopservices.TransferMembershipView) (map[string]transferSnapshot, error) {
	if view == nil || !view.Current {
		return nil, errors.New("current stop-service membership view is required")
	}
	fresh := map[string]transferSnapshot{}
	var inputBytes int
	// One indexed query covers canonical changes and alias/platform service changes.
	queryIDs := uniqueNonempty(append(slices.Clone(ids), slices.Collect(maps.Keys(changedRefs))...))
	for _, id := range queryIDs {
		if len(id)+16 > transferRepairQueryBytes {
			return nil, errTransferRepairLimit
		}
	}
	err := forEachTransferRepairIDBatch(queryIDs, func(batch []string) error {
		in := bson.M{"$in": batch}
		match := bson.M{"$or": bson.A{bson.M{"primaryidentifier": in}, bson.M{"otheridentifiers": in}, bson.M{"platforms.primaryidentifier": in}}}
		var stops []*ctdf.Stop
		err := scanTransferStops(ctx, match, func(stop *ctdf.Stop) error {
			if _, exists := fresh[stop.PrimaryIdentifier]; exists {
				return nil
			}
			if len(fresh)+len(stops) >= transferRepairMaxDeltaStops {
				return errTransferRepairLimit
			}
			stopBytes := transferStopInputBytes(stop)
			if inputBytes+stopBytes > transferRepairMaxDeltaBytes {
				return errTransferRepairLimit
			}
			inputBytes += stopBytes
			stops = append(stops, stop)
			return nil
		})
		if err != nil {
			return err
		}
		served := map[string]struct{}{}
		if view.Active {
			refs := make([]string, 0, len(stops)*3)
			for _, stop := range stops {
				refs = append(refs, stop.PrimaryIdentifier)
				refs = append(refs, stop.OtherIdentifiers...)
				for _, platform := range stop.Platforms {
					if platform != nil {
						refs = append(refs, platform.PrimaryIdentifier)
					}
				}
			}
			byRef, err := stopservices.TransferMembershipRefsPresent(ctx, database.Instance.Database, view, refs)
			if err != nil {
				return err
			}
			for ref, present := range byRef {
				if present {
					served[ref] = struct{}{}
				}
			}
		}
		for _, stop := range stops {
			hasService := !view.Active || stopMatchesService(stop, served)
			snapshot := snapshotForStop(transferStopFromCTDF(stop, 0, hasService))
			inputBytes += max(0, transferSnapshotMemoryEstimate(snapshot)-transferStopInputBytes(stop))
			if inputBytes > transferRepairMaxDeltaBytes {
				return errTransferRepairLimit
			}
			fresh[stop.PrimaryIdentifier] = snapshot
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return fresh, nil
}
