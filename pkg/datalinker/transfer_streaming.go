package datalinker

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"sort"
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

const (
	transferRepairStagePrefix         = "stop_transfer_repair_"
	transferRepairStageBatch          = 1024
	transferRepairOriginBatch         = 256
	transferRepairMaxCandidates       = 10000
	transferRepairMaxCandidateBytes   = 32 << 20
	transferRepairMaxEdges            = 20000
	transferRepairWritePage           = 500
	transferRepairQueryIDCount        = 256
	transferRepairQueryTiles          = 5000
	transferRepairQueryBytes          = 1 << 20
	transferRepairMaxQuerySingleID    = 8 << 20
	transferRepairMaxSingleWriteBytes = 12 << 20
	transferRepairMaxNearbyPerStop    = 10000
	transferRepairMaxDeltaStops       = 10000
	transferRepairMaxDeltaBytes       = 8 << 20
)

var errTransferRepairLimit = errors.New("stop-transfer repair partition exceeded its memory bound")

type transferRepairStats struct {
	Neighborhood, Generate, Write, Dense time.Duration
	DenseOrigins                         int64
	Stops                                int64
	Origins                              int64
	Inserted                             int64
	Updated                              int64
	Deleted                              int64
}

func buildStreamingTransferRepair(
	ctx context.Context,
	lease *transferBuildLease,
	config StopTransferBuildConfig,
	started time.Time,
	cp transferBuildCheckpoint,
	linkRevision string,
	changedSources []string,
	rules string,
	view *stopservices.TransferMembershipView,
	canDiff bool,
) error {
	versions := database.GetCollection("dataset_versions")
	checkpointFilter := bson.M{"dataset": datasetversion.StopTransfersDataset}
	if err := lease.WithBatch(ctx, func(tx context.Context) error {
		_, err := versions.UpdateOne(tx, checkpointFilter, bson.M{
			"$set": bson.M{"fullrepair": true}, "$unset": bson.M{"standalonerules": ""},
		}, options.Update().SetUpsert(true))
		return err
	}); err != nil {
		return fmt.Errorf("mark stop-transfer full repair: %w", err)
	}

	stageName := transferRepairStagePrefix + lease.token
	stage := lease.db.Collection(stageName)
	edgeStage := lease.db.Collection(stageName + "_edges")
	nearbyStage := lease.db.Collection(stageName + "_nearby")
	if err := lease.TrackRepairStage(ctx); err != nil {
		return fmt.Errorf("record stop-transfer repair stage cleanup: %w", err)
	}
	if err := dropTransferRepairStages(ctx, lease.db, lease.token); err != nil {
		return fmt.Errorf("reset stop-transfer repair stage: %w", err)
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := dropTransferRepairStages(cleanupCtx, lease.db, lease.token); err != nil {
			log.Warn().Err(err).Str("collection", stageName).Msg("Could not remove stop-transfer repair stage")
			return
		}
		if err := lease.ClearRepairStage(cleanupCtx); err != nil {
			log.Warn().Err(err).Str("collection", stageName).Msg("Could not clear stop-transfer repair cleanup record")
		}
	}()
	if err := lease.db.CreateCollection(ctx, stageName+"_edges"); err != nil {
		return fmt.Errorf("create stop-transfer edge scratch: %w", err)
	}
	if err := ensureTransferRepairStageIndexes(ctx, stage); err != nil {
		return err
	}
	if _, err := nearbyStage.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "distance", Value: 1}, {Key: "_id", Value: 1}},
		Options: options.Index().SetName("distance_id"),
	}); err != nil {
		return fmt.Errorf("create nearby transfer scratch index: %w", err)
	}
	if err := ensureTransferGeneratedOriginIndexes(ctx, lease.db); err != nil {
		return err
	}
	if err := ensureTransferLocalityIndexes(ctx); err != nil {
		return err
	}

	stageStarted := time.Now()
	var stageBatch []*ctdf.Stop
	var stageBatchBytes int
	var stageCount int64
	flushStage := func() error {
		if len(stageBatch) == 0 {
			return nil
		}
		membership := make(map[string]struct{})
		if view.Active {
			refs := make([]string, 0, len(stageBatch)*3)
			for _, stop := range stageBatch {
				refs = append(refs, stop.PrimaryIdentifier)
				refs = append(refs, stop.OtherIdentifiers...)
				for _, platform := range stop.Platforms {
					if platform != nil {
						refs = append(refs, platform.PrimaryIdentifier)
					}
				}
			}
			present, err := stopservices.TransferMembershipRefsPresent(ctx, lease.db, view, refs)
			if err != nil {
				return err
			}
			membership = make(map[string]struct{}, len(present))
			for ref, found := range present {
				if found {
					membership[ref] = struct{}{}
				}
			}
		}
		snapshots := make([]transferSnapshot, 0, len(stageBatch))
		for _, stop := range stageBatch {
			served := !view.Active || stopMatchesService(stop, membership)
			snapshot := snapshotForStop(transferStopFromCTDF(stop, 0, served))
			snapshot.RepairTile = transferRepairSnapshotTile(snapshot.Latitude, snapshot.Longitude)
			snapshots = append(snapshots, snapshot)
		}
		models := make([]mongo.WriteModel, 0, len(snapshots))
		for _, snapshot := range snapshots {
			models = append(models, mongo.NewReplaceOneModel().SetFilter(bson.M{"_id": snapshot.ID}).SetReplacement(snapshot).SetUpsert(true))
		}
		if err := lease.WithBatch(ctx, func(tx context.Context) error {
			_, err := stage.BulkWrite(tx, models, options.BulkWrite().SetOrdered(false))
			return err
		}); err != nil {
			return fmt.Errorf("write stop-transfer repair stage: %w", err)
		}
		stageCount += int64(len(snapshots))
		clear(stageBatch)
		stageBatch = stageBatch[:0]
		stageBatchBytes = 0
		return nil
	}
	if err := scanTransferStops(ctx, nil, func(stop *ctdf.Stop) error {
		stopBytes := transferStopInputBytes(stop)
		if stopBytes > transferRepairMaxSingleWriteBytes {
			return errTransferRepairLimit
		}
		stageByteLimit := transferRepairMaxCandidateBytes / 8
		if len(stageBatch) > 0 && (len(stageBatch) >= transferRepairStageBatch || stageBatchBytes+stopBytes > stageByteLimit) {
			if err := flushStage(); err != nil {
				return err
			}
		}
		stageBatch = append(stageBatch, stop)
		stageBatchBytes += stopBytes
		if len(stageBatch) >= transferRepairStageBatch || stageBatchBytes >= stageByteLimit {
			return flushStage()
		}
		return nil
	}); err != nil {
		return fmt.Errorf("scan stops into bounded transfer stage: %w", err)
	}
	if err := flushStage(); err != nil {
		return err
	}
	if err := confirmTransferRepairInputs(ctx, lease, linkRevision, view); err != nil {
		return err
	}
	log.Info().Int64("stops", stageCount).Dur("duration", time.Since(stageStarted)).Msg("Staged stop-transfer inputs")

	stats := transferRepairStats{Stops: stageCount}
	diffStarted := time.Now()
	canDiff, saved, dropped, err := syncTransferSnapshots(ctx, lease, stage, config, &stats, canDiff)
	if err != nil {
		return fmt.Errorf("compare transfer snapshots: %w", err)
	}
	log.Info().Dur("duration", time.Since(diffStarted)).Bool("targeted", canDiff).Int64("saved", saved).Int64("removed", dropped).Msg("Compared transfer snapshots")
	reconcileStarted := time.Now()
	if !canDiff || saved+dropped > 0 {
		if err := processTransferRepairOrigins(ctx, lease, stage, edgeStage, nearbyStage, config, &stats, canDiff); err != nil {
			return err
		}
	}
	log.Info().Dur("duration", time.Since(reconcileStarted)).Int64("origins", stats.Origins).
		Dur("load_neighbourhoods", stats.Neighborhood).Dur("generate_edges", stats.Generate).
		Dur("reconcile_edges", stats.Write).Int64("dense_origins", stats.DenseOrigins).Dur("dense_duration", stats.Dense).Msg("Reconciled transfer origins")
	cleanupStarted := time.Now()
	if !canDiff {
		if err := removeOrphanTransferOrigins(ctx, lease, stage, config, &stats); err != nil {
			return err
		}
	}
	if err := finalizeStreamingTransferRepair(ctx, lease, checkpointFilter, started, cp, linkRevision, rules, view); err != nil {
		return err
	}
	if err := clearAllTransferDirtyOrigins(ctx, lease); err != nil {
		return err
	}

	log.Info().
		Dur("duration", time.Since(started)).
		Dur("cleanup", time.Since(cleanupStarted)).
		Int("changed_datasets", len(changedSources)).
		Int64("live_stops_read", stats.Stops).
		Int64("affected_origins", stats.Origins).
		Int64("inserted", stats.Inserted).
		Int64("updated", stats.Updated).
		Int64("deleted", stats.Deleted).
		Msg("Reconciled stop transfers with bounded repair batches")
	return nil
}

func clearAllTransferDirtyOrigins(ctx context.Context, lease *transferBuildLease) error {
	collection := lease.db.Collection(transferDirtyCollection)
	for {
		cur, err := collection.Find(ctx, bson.M{}, options.Find().SetProjection(bson.M{"_id": 1}).SetLimit(transferRepairWritePage).SetBatchSize(transferRepairWritePage))
		if err != nil {
			return err
		}
		ids := make([]string, 0, transferRepairWritePage)
		idBytes := 0
		for cur.Next(ctx) {
			var row struct {
				ID string `bson:"_id"`
			}
			if err := cur.Decode(&row); err != nil {
				cur.Close(ctx)
				return err
			}
			rowBytes := len(row.ID) + 16
			if rowBytes > transferRepairMaxQuerySingleID {
				cur.Close(ctx)
				return errTransferRepairLimit
			}
			if len(ids) > 0 && idBytes+rowBytes > transferRepairQueryBytes {
				break
			}
			ids = append(ids, row.ID)
			idBytes += rowBytes
		}
		iterationErr := cur.Err()
		closeErr := cur.Close(ctx)
		if iterationErr != nil {
			return iterationErr
		}
		if closeErr != nil {
			return closeErr
		}
		if len(ids) == 0 {
			return nil
		}
		if err := forEachTransferRepairIDBatch(ids, func(refs []string) error {
			return lease.WithBatch(ctx, func(tx context.Context) error {
				_, err := collection.DeleteMany(tx, bson.M{"_id": bson.M{"$in": refs}})
				return err
			})
		}); err != nil {
			return err
		}
	}
}

func (l *transferBuildLease) CleanupExpiredRepairStages(ctx context.Context) error {
	if l == nil {
		return errors.New("transfer build lease is required")
	}
	for _, token := range append([]string(nil), l.cleanupTokens...) {
		if token == l.token {
			continue
		}
		if err := dropTransferRepairStages(ctx, l.db, token); err != nil {
			return err
		}
		if err := l.ClearExpiredRepairStage(ctx, token); err != nil {
			return err
		}
	}
	return nil
}

func dropTransferRepairStages(ctx context.Context, db *mongo.Database, token string) error {
	for _, name := range []string{transferRepairStagePrefix + token, transferRepairStagePrefix + token + "_edges", transferRepairStagePrefix + token + "_nearby"} {
		if err := db.Collection(name).Drop(ctx); err != nil {
			var commandErr mongo.CommandError
			if errors.As(err, &commandErr) && commandErr.Code == 26 {
				continue
			}
			return fmt.Errorf("drop transfer repair collection %q: %w", name, err)
		}
	}
	return nil
}

func ensureTransferRepairStageIndexes(ctx context.Context, stage *mongo.Collection) error {
	indexes := []mongo.IndexModel{
		{Keys: bson.D{{Key: "affected", Value: 1}, {Key: "repairtile", Value: 1}, {Key: "service", Value: 1}, {Key: "_id", Value: 1}}, Options: options.Index().SetName("affected_origins").SetPartialFilterExpression(bson.M{"affected": true})},
		{Keys: bson.D{{Key: "repairtile", Value: 1}, {Key: "service", Value: 1}, {Key: "_id", Value: 1}}, Options: options.Index().SetName("repairtile_service_id")},
		{Keys: bson.D{{Key: "associations", Value: 1}}, Options: options.Index().SetName("associations")},
		{Keys: bson.D{{Key: "platforms", Value: 1}}, Options: options.Index().SetName("platforms")},
	}
	if _, err := stage.Indexes().CreateMany(ctx, indexes); err != nil {
		return fmt.Errorf("create stop-transfer repair stage indexes: %w", err)
	}
	return nil
}

func ensureTransferGeneratedOriginIndexes(ctx context.Context, db *mongo.Database) error {
	indexes := []mongo.IndexModel{
		{Keys: bson.D{{Key: "fromstopref", Value: 1}}, Options: options.Index().SetName("fromstopref_1")},
		{Keys: bson.D{{Key: "fromstopref", Value: 1}, {Key: "tostopref", Value: 1}}, Options: options.Index().SetName("fromstopref_1_tostopref_1")},
		{Keys: bson.D{{Key: "datasource.originalformat", Value: 1}, {Key: "fromstopref", Value: 1}, {Key: "tostopref", Value: 1}}, Options: options.Index().SetName("generated_transfer_format_origin_to")},
	}
	if _, err := db.Collection("stop_transfers").Indexes().CreateMany(ctx, indexes); err != nil {
		return fmt.Errorf("ensure generated transfer origin indexes: %w", err)
	}
	return nil
}

func confirmTransferRepairInputs(ctx context.Context, lease *transferBuildLease, linkRevision string, view *stopservices.TransferMembershipView) error {
	_, latest, _, err := ReadLinkedStopChanges(ctx, linkRevision)
	if err != nil {
		return err
	}
	if latest != linkRevision {
		return errors.New("linked stops changed while staging stop transfers")
	}
	revision, current, err := stopservices.CurrentRevision(ctx, lease.db)
	if err != nil {
		return err
	}
	if !current || revision != view.Revision {
		return stopservices.ErrSourceChanged
	}
	return stopservices.ConfirmTransferMembershipView(ctx, lease.db, view)
}

func syncTransferSnapshots(ctx context.Context, lease *transferBuildLease, stage *mongo.Collection, config StopTransferBuildConfig, stats *transferRepairStats, canDiff bool) (targeted bool, saved, dropped int64, err error) {
	// The fullrepair checkpoint protects partial snapshot and edge writes until
	// finalization. Only modify IDs already passed by both ordered cursors.
	err = changedRepairOrigins(ctx, stage, lease.db.Collection(transferSnapshotCollection), func(seeds, fresh []transferSnapshot, removed []string) error {
		if canDiff {
			err := markRepairOrigins(ctx, stage, seeds, config.MaxDistanceMetres)
			if errors.Is(err, errTransferRepairLimit) {
				log.Info().Msg("Stop identifier exceeds repair query limit, repairing all origins")
				canDiff = false
			} else if err != nil {
				return err
			}
		}
		if canDiff && len(removed) > 0 {
			deleted, err := removeOrphanTransferOriginBatch(ctx, lease, removed, config)
			if err != nil {
				return err
			}
			stats.Deleted += deleted
			stats.Origins += int64(len(removed))
		}
		saved += int64(len(fresh))
		dropped += int64(len(removed))
		return lease.WithBatch(ctx, func(tx context.Context) error { return lease.SaveSnapshots(tx, fresh, removed) })
	})
	return canDiff, saved, dropped, err
}

// Fetch one page at a time. A long run of additions or removals can
// otherwise leave the opposite cursor idle through many write transactions.
func transferSnapshotReader(ctx context.Context, coll *mongo.Collection) func() (*transferSnapshot, error) {
	opts := options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}).SetHint("_id_").SetLimit(-transferRepairStageBatch).SetBatchSize(transferRepairStageBatch)
	filter := bson.M{}
	var page []transferSnapshot
	return func() (*transferSnapshot, error) {
		if len(page) == 0 {
			cur, err := coll.Find(ctx, filter, opts)
			if err != nil {
				return nil, err
			}
			if err := cur.All(ctx, &page); err != nil {
				return nil, err
			}
			if len(page) == 0 {
				return nil, nil
			}
			filter["_id"] = bson.M{"$gt": page[len(page)-1].ID}
		}
		row := &page[0]
		page = page[1:]
		return row, nil
	}
}

// Merge by immutable ID. Keep both locations of moved stops together so
// displaced neighbours on either side get fresh nearest-N choices.
func changedRepairOrigins(ctx context.Context, stage, previous *mongo.Collection, apply func(seeds, fresh []transferSnapshot, removed []string) error) error {
	next, old := transferSnapshotReader(ctx, stage), transferSnapshotReader(ctx, previous)
	var seeds, fresh []transferSnapshot
	var removed []string
	bytes := 0
	after, err := next()
	if err != nil {
		return err
	}
	before, err := old()
	if err != nil {
		return err
	}
	for before != nil || after != nil {
		if after != nil {
			after.RepairTile = ""
		}
		takeOld := before != nil && (after == nil || before.ID <= after.ID)
		takeNew := after != nil && (before == nil || after.ID <= before.ID)
		changed := !takeOld || !takeNew || !reflect.DeepEqual(before, after)
		if takeOld {
			if changed {
				if !takeNew {
					removed = append(removed, before.ID)
				}
				seeds = append(seeds, *before)
				bytes += transferSnapshotMemoryEstimate(*before)
			}
			before, err = old()
			if err != nil {
				return err
			}
		}
		if takeNew {
			if changed {
				fresh = append(fresh, *after)
				seeds = append(seeds, *after)
				bytes += transferSnapshotMemoryEstimate(*after)
			}
			after, err = next()
			if err != nil {
				return err
			}
		}
		if len(seeds) >= transferRepairOriginBatch || bytes >= transferRepairMaxCandidateBytes/8 {
			if err := apply(seeds, fresh, removed); err != nil {
				return err
			}
			seeds, fresh, removed = nil, nil, nil
			bytes = 0
		}
	}
	if len(seeds) > 0 {
		return apply(seeds, fresh, removed)
	}
	return nil
}

// The disposable stage deduplicates overlapping neighbourhoods across batches.
func markRepairOrigins(ctx context.Context, stage *mongo.Collection, seeds []transferSnapshot, radius int) error {
	return visitTransferNeighborhood(seeds, radius, true, func(filter bson.M, hint string) error {
		filter["affected"] = bson.M{"$ne": true}
		_, err := stage.UpdateMany(ctx, filter, bson.M{"$set": bson.M{"affected": true}}, options.Update().SetHint(hint))
		return err
	})
}

func processTransferRepairOrigins(ctx context.Context, lease *transferBuildLease, stage, edgeStage, nearbyStage *mongo.Collection, config StopTransferBuildConfig, stats *transferRepairStats, targeted bool) error {
	filter := bson.M{}
	opts := options.Find().SetBatchSize(transferRepairOriginBatch)
	opts.SetSort(bson.D{{Key: "repairtile", Value: 1}, {Key: "service", Value: 1}, {Key: "_id", Value: 1}}).SetHint("repairtile_service_id")
	if targeted {
		filter["affected"] = true
		opts.SetHint("affected_origins")
	}
	progress := time.Now()
	cur, err := stage.Find(ctx, filter, opts)
	if err != nil {
		return fmt.Errorf("stream staged transfer origins: %w", err)
	}
	defer cur.Close(ctx)
	batch := make([]transferSnapshot, 0, transferRepairOriginBatch)
	batchBytes := 0
	for cur.Next(ctx) {
		if time.Since(progress) >= time.Minute {
			log.Info().Int64("origins", stats.Origins).Int64("inserted", stats.Inserted).Int64("updated", stats.Updated).Int64("deleted", stats.Deleted).Msg("Repairing transfer origins")
			progress = time.Now()
		}
		var snapshot transferSnapshot
		if err := cur.Decode(&snapshot); err != nil {
			return fmt.Errorf("decode staged transfer origin: %w", err)
		}
		rowBytes := transferSnapshotMemoryEstimate(snapshot)
		if len(batch) > 0 && batchBytes+rowBytes > transferRepairMaxCandidateBytes/8 {
			if err := processTransferRepairBatch(ctx, lease, stage, edgeStage, nearbyStage, config, batch, stats); err != nil {
				return err
			}
			clear(batch)
			batch = batch[:0]
			batchBytes = 0
		}
		batch = append(batch, snapshot)
		batchBytes += rowBytes
		if len(batch) >= transferRepairOriginBatch || batchBytes >= transferRepairMaxCandidateBytes/8 {
			if err := processTransferRepairBatch(ctx, lease, stage, edgeStage, nearbyStage, config, batch, stats); err != nil {
				return err
			}
			clear(batch)
			batch = batch[:0]
			batchBytes = 0
		}
	}
	if err := cur.Err(); err != nil {
		return fmt.Errorf("iterate staged transfer origins: %w", err)
	}
	if len(batch) > 0 {
		if err := processTransferRepairBatch(ctx, lease, stage, edgeStage, nearbyStage, config, batch, stats); err != nil {
			return err
		}
		clear(batch)
	}
	return nil
}

func processTransferRepairBatch(ctx context.Context, lease *transferBuildLease, stage, edgeStage, nearbyStage *mongo.Collection, config StopTransferBuildConfig, origins []transferSnapshot, stats *transferRepairStats) error {
	split := func() error {
		middle := len(origins) / 2
		if err := processTransferRepairBatch(ctx, lease, stage, edgeStage, nearbyStage, config, origins[:middle], stats); err != nil {
			return err
		}
		return processTransferRepairBatch(ctx, lease, stage, edgeStage, nearbyStage, config, origins[middle:], stats)
	}
	readStarted := time.Now()
	candidates, err := loadTransferRepairNeighborhood(ctx, stage, origins, config.MaxDistanceMetres)
	stats.Neighborhood += time.Since(readStarted)
	if errors.Is(err, errTransferRepairLimit) && len(origins) > 1 {
		return split()
	}
	if errors.Is(err, errTransferRepairLimit) && len(origins) == 1 {
		started := time.Now()
		err := processDenseTransferOrigin(ctx, lease, stage, edgeStage, nearbyStage, config, origins[0], stats)
		stats.Dense += time.Since(started)
		stats.DenseOrigins++
		return err
	}
	if err != nil {
		return fmt.Errorf("load local stop-transfer candidates for %q: %w", origins[0].ID, err)
	}
	generateStarted := time.Now()
	rows := make([]*transferStop, 0, len(candidates))
	for _, snapshot := range candidates {
		rows = append(rows, snapshot.stop(len(rows)))
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].PrimaryIdentifier < rows[j].PrimaryIdentifier })
	for i, row := range rows {
		row.Index = i
	}
	index := newTransferIndex(rows, config)
	originIDs := make([]string, 0, len(origins))
	for _, origin := range origins {
		originIDs = append(originIDs, origin.ID)
	}
	edges, err := index.edgesForOriginsBounded(originIDs, transferRepairMaxEdges)
	stats.Generate += time.Since(generateStarted)
	if errors.Is(err, errTransferRepairLimit) && len(origins) > 1 {
		return split()
	}
	if err != nil {
		return fmt.Errorf("generate bounded stop-transfer edges for %q: %w", origins[0].ID, err)
	}
	var inserted, updated, deleted int64
	writeStarted := time.Now()
	err = errTransferRepairLimit
	if transferEdgeReferenceBytes(edges) <= transferRepairQueryBytes {
		err = lease.WithBatch(ctx, func(tx context.Context) error {
			var writeErr error
			inserted, updated, deleted, writeErr = reconcileTransferEdges(tx, originIDs, edges, config)
			return writeErr
		})
	}
	if errors.Is(err, errTransferRepairLimit) {
		if len(origins) > 1 {
			stats.Write += time.Since(writeStarted)
			return split()
		}
		inserted, updated, deleted, err = reconcileTransferOriginStreaming(ctx, lease, originIDs[0], edges, config)
	}
	stats.Write += time.Since(writeStarted)
	if err != nil {
		return fmt.Errorf("reconcile stop-transfer partition: %w", err)
	}
	stats.Inserted += inserted
	stats.Updated += updated
	stats.Deleted += deleted
	stats.Origins += int64(len(originIDs))
	return nil
}

func loadTransferRepairNeighborhood(ctx context.Context, stage *mongo.Collection, origins []transferSnapshot, radius int) (map[string]transferSnapshot, error) {
	result := make(map[string]transferSnapshot, min(transferRepairMaxCandidates, len(origins)*16))
	var resultBytes int
	for _, origin := range origins {
		if _, exists := result[origin.ID]; exists {
			continue
		}
		if len(result) >= transferRepairMaxCandidates {
			return nil, errTransferRepairLimit
		}
		originBytes := transferSnapshotMemoryEstimate(origin)
		if resultBytes+originBytes > transferRepairMaxCandidateBytes {
			return nil, errTransferRepairLimit
		}
		result[origin.ID] = origin
		resultBytes += originBytes
	}
	err := visitTransferNeighborhood(origins, radius, false, func(filter bson.M, hint string) error {
		cur, err := stage.Find(ctx, filter, options.Find().SetHint(hint).SetBatchSize(512))
		if err != nil {
			return err
		}
		return mergeTransferRepairCursor(ctx, cur, result, &resultBytes, transferRepairMaxCandidates)
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// Use identical neighbourhood filters for planning and generation. During
// generation the caller already holds each origin's staged snapshot.
func visitTransferNeighborhood(origins []transferSnapshot, radius int, includeOrigins bool, visit func(bson.M, string) error) error {
	spatialOrigins := make([]transferSnapshot, 0, len(origins))
	groupIDs := make([]string, 0)
	platformIDs := make([]string, 0)
	originIDs := make([]string, 0, len(origins))
	for _, origin := range origins {
		if origin.HasService {
			spatialOrigins = append(spatialOrigins, origin)
		}
		groupIDs = append(groupIDs, origin.Associations...)
		platformIDs = append(platformIDs, origin.Platforms...)
		originIDs = append(originIDs, origin.ID)
	}
	if len(spatialOrigins) > 0 && radius > 0 {
		visitTiles := func(tiles []string) error {
			return visit(bson.M{"repairtile": bson.M{"$in": tiles}, "service": true}, "repairtile_service_id")
		}
		tiles := transferRepairLocalityTiles(spatialOrigins, radius, includeOrigins)
		if tiles == nil {
			if !includeOrigins {
				return errTransferRepairLimit
			}
			for _, origin := range spatialOrigins {
				if err := streamTransferRepairTileBatches(origin, radius, transferRepairQueryTiles, true, visitTiles); err != nil {
					return err
				}
			}
		}
		for batch := range slices.Chunk(tiles, transferRepairQueryTiles) {
			if err := visitTiles(batch); err != nil {
				return err
			}
		}
	}
	if includeOrigins {
		platformIDs = append(platformIDs, originIDs...)
	}
	byID := func(field, hint string, ids []string) error {
		return forEachTransferRepairIDBatch(uniqueNonempty(ids), func(refs []string) error {
			return visit(bson.M{field: bson.M{"$in": refs}}, hint)
		})
	}
	if err := byID("associations", "associations", groupIDs); err != nil {
		return err
	}
	if err := byID("_id", "_id_", platformIDs); err != nil {
		return err
	}
	return byID("platforms", "platforms", originIDs)
}

func mergeTransferRepairCursor(ctx context.Context, cur *mongo.Cursor, into map[string]transferSnapshot, totalBytes *int, maxCandidates int) error {
	defer cur.Close(ctx)
	for cur.Next(ctx) {
		var snapshot transferSnapshot
		if err := cur.Decode(&snapshot); err != nil {
			return err
		}
		if _, exists := into[snapshot.ID]; exists {
			continue
		}
		if len(into) >= maxCandidates {
			return errTransferRepairLimit
		}
		snapshotBytes := transferSnapshotMemoryEstimate(snapshot)
		if totalBytes == nil || *totalBytes+snapshotBytes > transferRepairMaxCandidateBytes {
			return errTransferRepairLimit
		}
		into[snapshot.ID] = snapshot
		*totalBytes += snapshotBytes
	}
	return cur.Err()
}

func transferSnapshotMemoryEstimate(snapshot transferSnapshot) int {
	size := 256 + len(snapshot.ID) + len(snapshot.Tile) + len(snapshot.RepairTile)
	for _, association := range snapshot.Associations {
		size += 32 + len(association)
	}
	for _, platform := range snapshot.Platforms {
		size += 32 + len(platform)
	}
	return size * 3
}

func transferEdgeReferenceBytes(edges map[transferKey]transferCandidate) int {
	total := 0
	for key := range edges {
		total += len(key.from) + len(key.to) + 128
		if total > transferRepairQueryBytes {
			return total
		}
	}
	return total
}

func transferStopInputBytes(stop *ctdf.Stop) int {
	if stop == nil {
		return 0
	}
	size := 512 + len(stop.PrimaryIdentifier)
	for _, transportType := range stop.TransportTypes {
		size += 16 + len(transportType)
	}
	if stop.Location != nil {
		size += 32 + len(stop.Location.Type) + 8*len(stop.Location.Coordinates)
	}
	for _, ref := range stop.OtherIdentifiers {
		size += 32 + len(ref)
	}
	for _, association := range stop.Associations {
		if association != nil {
			size += 32 + len(association.Type) + len(association.AssociatedIdentifier)
		}
	}
	for _, platform := range stop.Platforms {
		if platform != nil {
			size += 32 + len(platform.PrimaryIdentifier)
		}
	}
	return size
}

func processDenseTransferOrigin(ctx context.Context, lease *transferBuildLease, stage, edgeStage, nearbyStage *mongo.Collection, config StopTransferBuildConfig, origin transferSnapshot, stats *transferRepairStats) error {
	config = config.withDefaults()
	from := origin.stop(0)
	if err := clearTransferRepairScratch(ctx, lease, edgeStage); err != nil {
		return fmt.Errorf("reset desired transfer targets for dense origin %q: %w", origin.ID, err)
	}
	if from.HasService && config.MaxNearbyTransfersPerStop > 0 && config.MaxDistanceMetres > 0 {
		if err := clearTransferRepairScratch(ctx, lease, nearbyStage); err != nil {
			return fmt.Errorf("reset nearby transfer targets for dense origin %q: %w", origin.ID, err)
		}
	}
	addDenseCandidate := func(edges *map[transferKey]transferCandidate, candidateBytes *int, target string, transferType ctdf.StopTransferType, distance, radius int, flush func() error) error {
		rowBytes := 4*(len(origin.ID)+len(target)) + 1024
		if rowBytes > transferRepairMaxSingleWriteBytes {
			return errTransferRepairLimit
		}
		pageBudget := transferRepairQueryBytes / 4
		if len(*edges) > 0 && (len(*edges) >= transferRepairWritePage || *candidateBytes+rowBytes > pageBudget) {
			if err := flush(); err != nil {
				return err
			}
		}
		addTransfer(*edges, origin.ID, target, transferType, distance, radius, config)
		*candidateBytes += rowBytes
		if len(*edges) >= transferRepairWritePage || *candidateBytes >= pageBudget {
			return flush()
		}
		return nil
	}

	groupIDs := make([]string, 0, len(origin.Associations))
	for _, association := range origin.Associations {
		groupIDs = append(groupIDs, association)
	}
	groupIDs = uniqueNonempty(groupIDs)
	groupLimit := config.MaxDistanceMetres * config.SameStopGroupMultiplier
	if groupLimit < 1000 {
		groupLimit = 1000
	}
	groupEdges := make(map[transferKey]transferCandidate, transferRepairWritePage)
	groupEdgeBytes := 0
	flushGroupEdges := func() error {
		if len(groupEdges) == 0 {
			return nil
		}
		err := writeDenseTransferCandidates(ctx, lease, edgeStage, groupEdges)
		groupEdges = make(map[transferKey]transferCandidate, transferRepairWritePage)
		groupEdgeBytes = 0
		return err
	}
	if err := forEachTransferRepairIDBatch(groupIDs, func(refs []string) error {
		cur, err := stage.Find(ctx, bson.M{"associations": bson.M{"$in": refs}}, options.Find().SetBatchSize(512))
		if err != nil {
			return err
		}
		for cur.Next(ctx) {
			var snapshot transferSnapshot
			if err := cur.Decode(&snapshot); err != nil {
				cur.Close(ctx)
				return err
			}
			if snapshot.ID == origin.ID {
				continue
			}
			to := snapshot.stop(0)
			if !sharedStopGroup(from, to) {
				continue
			}
			first, second := from, to
			if second.PrimaryIdentifier < first.PrimaryIdentifier {
				first, second = second, first
			}
			distanceSquared := squaredStopDistanceMetres(first, second)
			if distanceSquared >= math.Pow(float64(groupLimit)+.5, 2) {
				continue
			}
			if err := addDenseCandidate(&groupEdges, &groupEdgeBytes, snapshot.ID, ctdf.StopTransferTypeSameStopGroup, int(math.Round(math.Sqrt(distanceSquared))), groupLimit, flushGroupEdges); err != nil {
				cur.Close(ctx)
				return err
			}
		}
		iterationErr := cur.Err()
		closeErr := cur.Close(ctx)
		if iterationErr != nil {
			return iterationErr
		}
		return closeErr
	}); err != nil {
		return fmt.Errorf("stream same-group transfers for dense origin %q: %w", origin.ID, err)
	}
	if err := flushGroupEdges(); err != nil {
		return err
	}

	platformIDs := make([]string, 0, len(origin.Platforms))
	platformIDs = append(platformIDs, origin.Platforms...)
	platformIDs = uniqueNonempty(platformIDs)
	platformEdges := make(map[transferKey]transferCandidate, transferRepairWritePage)
	platformEdgeBytes := 0
	flushPlatformEdges := func() error {
		if len(platformEdges) == 0 {
			return nil
		}
		err := writeDenseTransferCandidates(ctx, lease, edgeStage, platformEdges)
		platformEdges = make(map[transferKey]transferCandidate, transferRepairWritePage)
		platformEdgeBytes = 0
		return err
	}
	if err := forEachTransferRepairIDBatch(platformIDs, func(refs []string) error {
		cur, err := stage.Find(ctx, bson.M{"_id": bson.M{"$in": refs}}, options.Find().SetBatchSize(512))
		if err != nil {
			return err
		}
		for cur.Next(ctx) {
			var snapshot transferSnapshot
			if err := cur.Decode(&snapshot); err != nil {
				cur.Close(ctx)
				return err
			}
			if snapshot.ID == origin.ID {
				continue
			}
			to := snapshot.stop(0)
			if err := addDenseCandidate(&platformEdges, &platformEdgeBytes, snapshot.ID, ctdf.StopTransferTypePlatformAlias, roundedStopDistanceMetres(from, to), config.MaxDistanceMetres, flushPlatformEdges); err != nil {
				cur.Close(ctx)
				return err
			}
		}
		iterationErr := cur.Err()
		closeErr := cur.Close(ctx)
		if iterationErr != nil {
			return iterationErr
		}
		return closeErr
	}); err != nil {
		return fmt.Errorf("stream platform targets for dense origin %q: %w", origin.ID, err)
	}
	reversePlatformEdges := make(map[transferKey]transferCandidate, transferRepairWritePage)
	reversePlatformEdgeBytes := 0
	flushReversePlatformEdges := func() error {
		if len(reversePlatformEdges) == 0 {
			return nil
		}
		err := writeDenseTransferCandidates(ctx, lease, edgeStage, reversePlatformEdges)
		reversePlatformEdges = make(map[transferKey]transferCandidate, transferRepairWritePage)
		reversePlatformEdgeBytes = 0
		return err
	}
	cur, err := stage.Find(ctx, bson.M{"platforms": origin.ID}, options.Find().SetBatchSize(512))
	if err != nil {
		return fmt.Errorf("stream reverse platform transfers for dense origin %q: %w", origin.ID, err)
	}
	for cur.Next(ctx) {
		var snapshot transferSnapshot
		if err := cur.Decode(&snapshot); err != nil {
			cur.Close(ctx)
			return err
		}
		if snapshot.ID == origin.ID {
			continue
		}
		parent := snapshot.stop(0)
		if err := addDenseCandidate(&reversePlatformEdges, &reversePlatformEdgeBytes, snapshot.ID, ctdf.StopTransferTypePlatformAlias, roundedStopDistanceMetres(parent, from), config.MaxDistanceMetres, flushReversePlatformEdges); err != nil {
			cur.Close(ctx)
			return err
		}
	}
	iterationErr := cur.Err()
	closeErr := cur.Close(ctx)
	if iterationErr != nil {
		return iterationErr
	}
	if closeErr != nil {
		return closeErr
	}
	if err := flushReversePlatformEdges(); err != nil {
		return err
	}

	var nearbyModels []mongo.WriteModel
	nearbyPageBytes := 0
	flushNearbyStage := func() error {
		if len(nearbyModels) == 0 {
			return nil
		}
		if err := lease.WithBatch(ctx, func(tx context.Context) error {
			_, err := nearbyStage.BulkWrite(tx, nearbyModels, options.BulkWrite().SetOrdered(false))
			return err
		}); err != nil {
			return err
		}
		nearbyModels = nil
		nearbyPageBytes = 0
		return nil
	}
	if from.HasService && config.MaxNearbyTransfersPerStop > 0 && config.MaxDistanceMetres > 0 {
		cell := float64(config.MaxDistanceMetres) / metresPerDegree
		fromGrid := stopGridKey(from, cell)
		latRange := int(math.Ceil((float64(config.MaxDistanceMetres) / metresPerDegree) / cell))
		if latRange < 1 {
			latRange = 1
		}
		cosLatitude := from.CosLatitude
		if math.Abs(cosLatitude) < .01 {
			cosLatitude = .01
		}
		lonRange := int(math.Ceil((float64(config.MaxDistanceMetres) / (metresPerDegree * math.Abs(cosLatitude))) / cell))
		if lonRange < 1 {
			lonRange = 1
		}
		maxDistanceSquared := float64(config.MaxDistanceMetres) * float64(config.MaxDistanceMetres)
		err := streamTransferRepairTileBatches(origin, config.MaxDistanceMetres, transferRepairQueryTiles, false, func(tiles []string) error {
			cur, err := stage.Find(ctx, bson.M{"repairtile": bson.M{"$in": tiles}, "service": true}, options.Find().SetHint("repairtile_service_id").SetBatchSize(512))
			if err != nil {
				return err
			}
			for cur.Next(ctx) {
				var snapshot transferSnapshot
				if err := cur.Decode(&snapshot); err != nil {
					cur.Close(ctx)
					return err
				}
				if snapshot.ID == origin.ID || !snapshot.HasService {
					continue
				}
				to := snapshot.stop(0)
				toGrid := stopGridKey(to, cell)
				if absGridDifference(toGrid.lat, fromGrid.lat) > latRange || absGridDifference(toGrid.lon, fromGrid.lon) > lonRange {
					continue
				}
				distanceSquared := squaredStopDistanceMetres(from, to)
				if distanceSquared > maxDistanceSquared || transferPairHasSpecial(from, to, config) {
					continue
				}
				idBytes := len(snapshot.ID) + 16
				if idBytes > transferRepairMaxQuerySingleID {
					cur.Close(ctx)
					return errTransferRepairLimit
				}
				if len(nearbyModels) > 0 && (len(nearbyModels) >= transferRepairWritePage || nearbyPageBytes+idBytes > transferRepairQueryBytes/4) {
					if err := flushNearbyStage(); err != nil {
						cur.Close(ctx)
						return err
					}
				}
				distance := int(math.Round(math.Sqrt(distanceSquared)))
				nearbyModels = append(nearbyModels, mongo.NewUpdateOneModel().SetFilter(bson.M{"_id": snapshot.ID}).SetUpdate(bson.M{"$set": bson.M{"distance": distance}}).SetUpsert(true))
				nearbyPageBytes += idBytes
				if len(nearbyModels) >= transferRepairWritePage || nearbyPageBytes >= transferRepairQueryBytes/4 {
					if err := flushNearbyStage(); err != nil {
						cur.Close(ctx)
						return err
					}
				}
			}
			iterationErr := cur.Err()
			closeErr := cur.Close(ctx)
			if iterationErr != nil {
				return iterationErr
			}
			return closeErr
		})
		if err != nil {
			return fmt.Errorf("stream nearby transfers for dense origin %q: %w", origin.ID, err)
		}
	}
	if err := flushNearbyStage(); err != nil {
		return fmt.Errorf("stage nearby transfers for dense origin %q: %w", origin.ID, err)
	}
	nearbyEdges := make(map[transferKey]transferCandidate, transferRepairWritePage)
	nearbyEdgeBytes := 0
	flushNearbyEdges := func() error {
		if len(nearbyEdges) == 0 {
			return nil
		}
		err := writeDenseTransferCandidates(ctx, lease, edgeStage, nearbyEdges)
		nearbyEdges = make(map[transferKey]transferCandidate, transferRepairWritePage)
		nearbyEdgeBytes = 0
		return err
	}
	if from.HasService && config.MaxNearbyTransfersPerStop > 0 && config.MaxDistanceMetres > 0 {
		cur, err := nearbyStage.Find(ctx, bson.M{}, options.Find().SetProjection(bson.M{"_id": 1, "distance": 1}).
			SetSort(bson.D{{Key: "distance", Value: 1}, {Key: "_id", Value: 1}}).
			SetHint("distance_id").SetLimit(int64(config.MaxNearbyTransfersPerStop)).SetBatchSize(transferRepairWritePage))
		if err != nil {
			return fmt.Errorf("read nearest nearby targets for dense origin %q: %w", origin.ID, err)
		}
		for cur.Next(ctx) {
			var candidate struct {
				ID       string `bson:"_id"`
				Distance int    `bson:"distance"`
			}
			if err := cur.Decode(&candidate); err != nil {
				cur.Close(ctx)
				return err
			}
			if err := addDenseCandidate(&nearbyEdges, &nearbyEdgeBytes, candidate.ID, ctdf.StopTransferTypeNearbyWalk, candidate.Distance, config.MaxDistanceMetres, flushNearbyEdges); err != nil {
				cur.Close(ctx)
				return fmt.Errorf("write nearby transfers for dense origin %q: %w", origin.ID, err)
			}
		}
		iterationErr := cur.Err()
		closeErr := cur.Close(ctx)
		if iterationErr != nil {
			return iterationErr
		}
		if closeErr != nil {
			return closeErr
		}
	}
	if err := flushNearbyEdges(); err != nil {
		return fmt.Errorf("write nearby transfers for dense origin %q: %w", origin.ID, err)
	}
	if err := applyDenseTransferCandidates(ctx, lease, edgeStage, origin.ID, config, stats); err != nil {
		return fmt.Errorf("apply desired transfers for dense origin %q: %w", origin.ID, err)
	}
	deleted, err := pruneDenseTransferOrigin(ctx, lease, edgeStage, origin.ID)
	if err != nil {
		return fmt.Errorf("prune stale transfers for dense origin %q: %w", origin.ID, err)
	}
	stats.Deleted += deleted
	stats.Origins++
	return nil
}

func absGridDifference(a, b int) int {
	difference := a - b
	if difference < 0 {
		return -difference
	}
	return difference
}

func transferPairHasSpecial(from, to *transferStop, config StopTransferBuildConfig) bool {
	if stopLinks(from, to.PrimaryIdentifier) || stopLinks(to, from.PrimaryIdentifier) {
		return true
	}
	if !sharedStopGroup(from, to) {
		return false
	}
	first, second := from, to
	if second.PrimaryIdentifier < first.PrimaryIdentifier {
		first, second = second, first
	}
	groupLimit := config.MaxDistanceMetres * config.SameStopGroupMultiplier
	if groupLimit < 1000 {
		groupLimit = 1000
	}
	distanceSquared := squaredStopDistanceMetres(first, second)
	return distanceSquared < math.Pow(float64(groupLimit)+.5, 2)
}

func forEachTransferRepairIDBatch(ids []string, visit func([]string) error) error {
	for start := 0; start < len(ids); {
		end := start
		queryBytes := 0
		for end < len(ids) && end-start < transferRepairQueryIDCount {
			idBytes := len(ids[end]) + 16
			if idBytes > transferRepairMaxQuerySingleID {
				return errTransferRepairLimit
			}
			if end > start && queryBytes+idBytes > transferRepairQueryBytes {
				break
			}
			queryBytes += idBytes
			end++
		}
		if end == start {
			return errTransferRepairLimit
		}
		if err := visit(ids[start:end]); err != nil {
			return err
		}
		start = end
	}
	return nil
}

func streamTransferRepairTileBatches(seed transferSnapshot, radius, batchSize int, incoming bool, visit func([]string) error) error {
	if batchSize <= 0 {
		batchSize = 5000
	}
	lat0, lat1, lon0, lon1, tileCount := transferRepairTileBounds(seed, radius, incoming)
	tiles := make([]string, 0, batchSize)
	flush := func() error {
		if len(tiles) == 0 {
			return nil
		}
		if err := visit(tiles); err != nil {
			return err
		}
		tiles = make([]string, 0, batchSize)
		return nil
	}
	for lat := lat0; lat <= lat1; lat++ {
		for lon := lon0; lon <= lon1; lon++ {
			wrapped := lon % tileCount
			if wrapped < 0 {
				wrapped += tileCount
			}
			tiles = append(tiles, fmt.Sprintf("%d:%d", lat, wrapped))
			if len(tiles) >= batchSize {
				if err := flush(); err != nil {
					return err
				}
			}
		}
	}
	return flush()
}

type stagedDenseCandidate struct {
	ID       string                `bson:"_id"`
	Type     ctdf.StopTransferType `bson:"type"`
	Distance int                   `bson:"distancemetres"`
	Walk     int                   `bson:"walkdurationseconds"`
	Min      int                   `bson:"minchangedurationseconds"`
	Total    int                   `bson:"totaldurationseconds"`
	Radius   int                   `bson:"generatedradiusmetres"`
	Priority int                   `bson:"priority"`
}

func writeDenseTransferCandidates(ctx context.Context, lease *transferBuildLease, edgeStage *mongo.Collection, desired map[transferKey]transferCandidate) error {
	if len(desired) == 0 {
		return nil
	}
	const writePageIDBytes = transferRepairQueryBytes / 4
	refs := make([]string, 0, transferRepairWritePage)
	page := make(map[string]transferCandidate, transferRepairWritePage)
	pageBytes := 0
	flush := func() error {
		if len(refs) == 0 {
			return nil
		}
		existing := make(map[string]stagedDenseCandidate, len(refs))
		cur, err := edgeStage.Find(ctx, bson.M{"_id": bson.M{"$in": refs}}, options.Find().SetBatchSize(transferRepairWritePage))
		if err != nil {
			return err
		}
		for cur.Next(ctx) {
			var row stagedDenseCandidate
			if err := cur.Decode(&row); err != nil {
				cur.Close(ctx)
				return err
			}
			existing[row.ID] = row
		}
		iterationErr := cur.Err()
		closeErr := cur.Close(ctx)
		if iterationErr != nil {
			return iterationErr
		}
		if closeErr != nil {
			return closeErr
		}
		models := make([]mongo.WriteModel, 0, len(refs))
		for _, target := range refs {
			candidate := page[target]
			previous, found := existing[target]
			if found && (candidate.totalDurationSeconds > previous.Total ||
				(candidate.totalDurationSeconds == previous.Total && candidate.priority >= previous.Priority)) {
				continue
			}
			set := bson.M{
				"type":                     candidate.transferType,
				"distancemetres":           candidate.distanceMetres,
				"walkdurationseconds":      candidate.walkDurationSeconds,
				"minchangedurationseconds": candidate.minChangeDurationSeconds,
				"totaldurationseconds":     candidate.totalDurationSeconds,
				"generatedradiusmetres":    candidate.generatedRadiusMetres,
				"priority":                 candidate.priority,
			}
			models = append(models, mongo.NewUpdateOneModel().SetFilter(bson.M{"_id": target}).SetUpdate(bson.M{"$set": set}).SetUpsert(true))
		}
		if len(models) > 0 {
			if err := lease.WithBatch(ctx, func(tx context.Context) error {
				_, err := edgeStage.BulkWrite(tx, models, options.BulkWrite().SetOrdered(false))
				return err
			}); err != nil {
				return err
			}
		}
		refs = refs[:0]
		clear(page)
		pageBytes = 0
		return nil
	}
	for key, candidate := range desired {
		idBytes := len(key.to) + 16
		if idBytes > transferRepairMaxQuerySingleID {
			return errTransferRepairLimit
		}
		if len(refs) > 0 && (len(refs) >= transferRepairWritePage || pageBytes+idBytes > writePageIDBytes) {
			if err := flush(); err != nil {
				return err
			}
		}
		refs = append(refs, key.to)
		page[key.to] = candidate
		pageBytes += idBytes
		if pageBytes >= writePageIDBytes {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	return flush()
}

func applyDenseTransferCandidates(ctx context.Context, lease *transferBuildLease, edgeStage *mongo.Collection, origin string, config StopTransferBuildConfig, stats *transferRepairStats) error {
	cur, err := edgeStage.Find(ctx, bson.M{}, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}).SetBatchSize(transferRepairWritePage))
	if err != nil {
		return err
	}
	defer cur.Close(ctx)
	page := make(map[transferKey]transferCandidate, transferRepairWritePage)
	pageBytes := 0
	flush := func() error {
		if len(page) == 0 {
			return nil
		}
		inserted, updated, deleted, err := applyDenseTransferCandidatePage(ctx, lease, origin, page)
		stats.Inserted += inserted
		stats.Updated += updated
		stats.Deleted += deleted
		page = make(map[transferKey]transferCandidate, transferRepairWritePage)
		pageBytes = 0
		return err
	}
	for cur.Next(ctx) {
		var row stagedDenseCandidate
		if err := cur.Decode(&row); err != nil {
			return err
		}
		key := transferKey{from: origin, to: row.ID}
		rowBytes := 4*(len(origin)+len(row.ID)) + 1024
		if rowBytes > transferRepairMaxSingleWriteBytes {
			return errTransferRepairLimit
		}
		if len(page) > 0 && (len(page) >= transferRepairWritePage || pageBytes+rowBytes > transferRepairQueryBytes) {
			if err := flush(); err != nil {
				return err
			}
		}
		page[key] = transferCandidate{
			key: key, transferType: row.Type, distanceMetres: row.Distance, walkDurationSeconds: row.Walk,
			minChangeDurationSeconds: row.Min, totalDurationSeconds: row.Total, generatedRadiusMetres: row.Radius, priority: row.Priority,
		}
		pageBytes += rowBytes
		if pageBytes >= transferRepairQueryBytes {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	if err := cur.Err(); err != nil {
		return err
	}
	return flush()
}

func applyDenseTransferCandidatePage(ctx context.Context, lease *transferBuildLease, origin string, desired map[transferKey]transferCandidate) (inserted, updated, deleted int64, err error) {
	collection := database.GetCollection("stop_transfers")
	targets := make([]string, 0, len(desired))
	for key := range desired {
		targets = append(targets, key.to)
	}
	existing := make(map[string]streamingStoredTransfer, len(targets))
	if err := forEachTransferRepairIDBatch(targets, func(refs []string) error {
		cur, err := collection.Find(ctx, bson.M{"datasource.originalformat": stopTransferGeneratorFormat, "fromstopref": origin, "tostopref": bson.M{"$in": refs}}, options.Find().SetProjection(bson.M{
			"_id": 1, "tostopref": 1, "type": 1, "distancemetres": 1, "walkdurationseconds": 1,
			"minchangedurationseconds": 1, "totaldurationseconds": 1, "generatedradiusmetres": 1,
		}).SetHint("generated_transfer_format_origin_to").SetBatchSize(transferRepairWritePage))
		if err != nil {
			return err
		}
		for cur.Next(ctx) {
			var row streamingStoredTransfer
			if err := cur.Decode(&row); err != nil {
				cur.Close(ctx)
				return err
			}
			if _, found := existing[row.To]; !found {
				existing[row.To] = row
			}
		}
		iterationErr := cur.Err()
		closeErr := cur.Close(ctx)
		if iterationErr != nil {
			return iterationErr
		}
		return closeErr
	}); err != nil {
		return 0, 0, 0, err
	}
	now := time.Now().Truncate(time.Millisecond)
	source := &ctdf.DataSourceReference{OriginalFormat: stopTransferGeneratorFormat, ProviderName: "Travigo", ProviderID: "travigo", DatasetID: "travigo-stop-transfers", Timestamp: now.Format(time.RFC3339)}
	models := make([]mongo.WriteModel, 0, len(desired))
	dedupeKeep := make(map[string]interface{}, len(desired))
	for key, candidate := range desired {
		row, found := existing[key.to]
		set := bson.M{
			"primaryidentifier":        fmt.Sprintf("generated-"+ctdf.StopTransferIDFormat, key.from, key.to),
			"type":                     candidate.transferType,
			"distancemetres":           candidate.distanceMetres,
			"walkdurationseconds":      candidate.walkDurationSeconds,
			"minchangedurationseconds": candidate.minChangeDurationSeconds,
			"totaldurationseconds":     candidate.totalDurationSeconds,
			"generatedradiusmetres":    candidate.generatedRadiusMetres,
			"modificationdatetime":     now,
			"datasource":               source,
		}
		if found {
			dedupeKeep[key.to] = row.ID
			if row.Type != candidate.transferType || row.Distance != candidate.distanceMetres || row.Walk != candidate.walkDurationSeconds || row.Min != candidate.minChangeDurationSeconds || row.Total != candidate.totalDurationSeconds || row.Radius != candidate.generatedRadiusMetres {
				models = append(models, mongo.NewUpdateOneModel().SetFilter(bson.M{"_id": row.ID}).SetUpdate(bson.M{"$set": set}))
			}
			continue
		}
		set["fromstopref"] = key.from
		set["tostopref"] = key.to
		set["creationdatetime"] = now
		models = append(models, mongo.NewUpdateOneModel().SetFilter(bson.M{"fromstopref": key.from, "tostopref": key.to, "datasource.originalformat": stopTransferGeneratorFormat}).SetUpdate(bson.M{"$setOnInsert": set}).SetUpsert(true))
	}
	var pageInserted, pageUpdated int64
	if len(models) > 0 {
		if err := lease.WithBatch(ctx, func(tx context.Context) error {
			result, err := collection.BulkWrite(tx, models, options.BulkWrite().SetOrdered(false))
			if err != nil {
				return err
			}
			pageInserted = result.UpsertedCount
			pageUpdated = result.ModifiedCount
			return nil
		}); err != nil {
			return 0, 0, 0, err
		}
	}
	for target := range desired {
		removed, err := dedupeGeneratedTransfersForTarget(ctx, lease, origin, target.to, dedupeKeep[target.to])
		if err != nil {
			return inserted, updated, deleted, err
		}
		deleted += removed
	}
	return pageInserted, pageUpdated, deleted, nil
}

func pruneDenseTransferOrigin(ctx context.Context, lease *transferBuildLease, edgeStage *mongo.Collection, origin string) (int64, error) {
	collection := database.GetCollection("stop_transfers")
	var lastTo string
	hasLast := false
	var deleted int64
	for {
		filter := bson.M{"datasource.originalformat": stopTransferGeneratorFormat, "fromstopref": origin}
		if hasLast {
			filter["tostopref"] = bson.M{"$gt": lastTo}
		}
		cur, err := collection.Find(ctx, filter, options.Find().SetProjection(bson.M{"_id": 0, "tostopref": 1}).
			SetSort(bson.D{{Key: "tostopref", Value: 1}}).SetHint("generated_transfer_format_origin_to").
			SetLimit(transferRepairWritePage).SetBatchSize(transferRepairWritePage))
		if err != nil {
			return deleted, err
		}
		page := make([]string, 0, transferRepairWritePage)
		pageBytes := 0
		for cur.Next(ctx) {
			var row struct {
				To string `bson:"tostopref"`
			}
			if err := cur.Decode(&row); err != nil {
				cur.Close(ctx)
				return deleted, err
			}
			rowBytes := len(row.To) + 16
			if rowBytes > transferRepairMaxQuerySingleID {
				cur.Close(ctx)
				return deleted, errTransferRepairLimit
			}
			if len(page) > 0 && pageBytes+rowBytes > transferRepairQueryBytes {
				break
			}
			page = append(page, row.To)
			pageBytes += rowBytes
		}
		iterationErr := cur.Err()
		closeErr := cur.Close(ctx)
		if iterationErr != nil {
			return deleted, iterationErr
		}
		if closeErr != nil {
			return deleted, closeErr
		}
		if len(page) == 0 {
			break
		}
		lastTo = page[len(page)-1]
		hasLast = true
		targets := uniqueNonempty(page)
		wanted := make(map[string]struct{}, len(targets))
		if err := forEachTransferRepairIDBatch(targets, func(refs []string) error {
			stageCur, err := edgeStage.Find(ctx, bson.M{"_id": bson.M{"$in": refs}}, options.Find().SetProjection(bson.M{"_id": 1}).SetBatchSize(transferRepairWritePage))
			if err != nil {
				return err
			}
			for stageCur.Next(ctx) {
				var row struct {
					ID string `bson:"_id"`
				}
				if err := stageCur.Decode(&row); err != nil {
					stageCur.Close(ctx)
					return err
				}
				wanted[row.ID] = struct{}{}
			}
			iterationErr := stageCur.Err()
			closeErr := stageCur.Close(ctx)
			if iterationErr != nil {
				return iterationErr
			}
			return closeErr
		}); err != nil {
			return deleted, err
		}
		for _, target := range targets {
			if _, keep := wanted[target]; keep {
				continue
			}
			removed, err := deleteGeneratedTransfersForTargetPaged(ctx, lease, origin, target, nil)
			if err != nil {
				return deleted, err
			}
			deleted += removed
		}
	}
	malformedDeleted, err := deleteGeneratedTransferRowsPaged(ctx, lease, bson.M{
		"datasource.originalformat": stopTransferGeneratorFormat,
		"fromstopref":               origin,
		"tostopref":                 nil,
	})
	if err != nil {
		return deleted, err
	}
	deleted += malformedDeleted
	return deleted, nil
}

func clearTransferRepairScratch(ctx context.Context, lease *transferBuildLease, scratch *mongo.Collection) error {
	for {
		cur, err := scratch.Find(ctx, bson.M{}, options.Find().SetProjection(bson.M{"_id": 1}).SetLimit(transferRepairWritePage).SetBatchSize(transferRepairWritePage))
		if err != nil {
			return err
		}
		ids := make([]string, 0, transferRepairWritePage)
		idBytes := 0
		for cur.Next(ctx) {
			var row struct {
				ID string `bson:"_id"`
			}
			if err := cur.Decode(&row); err != nil {
				cur.Close(ctx)
				return err
			}
			rowBytes := len(row.ID) + 16
			if rowBytes > transferRepairMaxQuerySingleID {
				cur.Close(ctx)
				return errTransferRepairLimit
			}
			if len(ids) > 0 && idBytes+rowBytes > transferRepairQueryBytes {
				break
			}
			idBytes += rowBytes
			ids = append(ids, row.ID)
		}
		iterationErr := cur.Err()
		closeErr := cur.Close(ctx)
		if iterationErr != nil {
			return iterationErr
		}
		if closeErr != nil {
			return closeErr
		}
		if len(ids) == 0 {
			return nil
		}
		if err := forEachTransferRepairIDBatch(ids, func(refs []string) error {
			return lease.WithBatch(ctx, func(tx context.Context) error {
				_, err := scratch.DeleteMany(tx, bson.M{"_id": bson.M{"$in": refs}})
				return err
			})
		}); err != nil {
			return err
		}
	}
}

func dedupeGeneratedTransfersForTarget(ctx context.Context, lease *transferBuildLease, origin, target string, keep interface{}) (int64, error) {
	if keep == nil {
		collection := database.GetCollection("stop_transfers")
		cur, err := collection.Find(ctx, bson.M{"datasource.originalformat": stopTransferGeneratorFormat, "fromstopref": origin, "tostopref": target}, options.Find().SetProjection(bson.M{"_id": 1}).SetLimit(1))
		if err != nil {
			return 0, err
		}
		if cur.Next(ctx) {
			var row struct {
				ID interface{} `bson:"_id"`
			}
			if err := cur.Decode(&row); err != nil {
				cur.Close(ctx)
				return 0, err
			}
			keep = row.ID
		}
		iterationErr := cur.Err()
		closeErr := cur.Close(ctx)
		if iterationErr != nil {
			return 0, iterationErr
		}
		if closeErr != nil {
			return 0, closeErr
		}
	}
	return deleteGeneratedTransfersForTargetPaged(ctx, lease, origin, target, keep)
}

func deleteGeneratedTransfersForTargetPaged(ctx context.Context, lease *transferBuildLease, origin, target string, keepID interface{}) (int64, error) {
	filter := bson.M{"datasource.originalformat": stopTransferGeneratorFormat, "fromstopref": origin, "tostopref": target}
	if keepID != nil {
		filter["_id"] = bson.M{"$ne": keepID}
	}
	return deleteGeneratedTransferRowsPaged(ctx, lease, filter)
}

func deleteGeneratedTransferRowsPaged(ctx context.Context, lease *transferBuildLease, filter bson.M) (int64, error) {
	collection := database.GetCollection("stop_transfers")
	var deleted int64
	for {
		cur, err := collection.Find(ctx, filter, options.Find().SetProjection(bson.M{"_id": 1}).SetHint("generated_transfer_format_origin_to").SetLimit(transferRepairWritePage).SetBatchSize(transferRepairWritePage))
		if err != nil {
			return deleted, err
		}
		ids := make([]interface{}, 0, transferRepairWritePage)
		for cur.Next(ctx) {
			var row struct {
				ID interface{} `bson:"_id"`
			}
			if err := cur.Decode(&row); err != nil {
				cur.Close(ctx)
				return deleted, err
			}
			ids = append(ids, row.ID)
		}
		iterationErr := cur.Err()
		closeErr := cur.Close(ctx)
		if iterationErr != nil {
			return deleted, iterationErr
		}
		if closeErr != nil {
			return deleted, closeErr
		}
		if len(ids) == 0 {
			return deleted, nil
		}
		var pageDeleted int64
		if err := lease.WithBatch(ctx, func(tx context.Context) error {
			result, err := collection.DeleteMany(tx, bson.M{"_id": bson.M{"$in": ids}})
			if err == nil {
				pageDeleted = result.DeletedCount
			}
			return err
		}); err != nil {
			return deleted, err
		}
		deleted += pageDeleted
	}
}

func removeOrphanTransferOrigins(ctx context.Context, lease *transferBuildLease, stage *mongo.Collection, config StopTransferBuildConfig, stats *transferRepairStats) error {
	edges := database.GetCollection("stop_transfers")
	var last string
	hasLast := false
	for {
		filter := bson.M{"datasource.originalformat": stopTransferGeneratorFormat}
		if hasLast {
			filter["fromstopref"] = bson.M{"$gt": last}
		}
		// Force the existing origin index so this walk streams ordered keys even
		// though the generated-format predicate is evaluated from each document.
		cur, err := edges.Find(ctx, filter, options.Find().SetProjection(bson.M{"_id": 0, "fromstopref": 1}).SetSort(bson.D{{Key: "fromstopref", Value: 1}}).SetHint("generated_transfer_format_origin_to").SetLimit(transferRepairWritePage).SetBatchSize(transferRepairWritePage))
		if err != nil {
			return fmt.Errorf("stream generated transfer origins: %w", err)
		}
		batch := make([]string, 0, transferRepairWritePage)
		batchBytes := 0
		for cur.Next(ctx) {
			var row struct {
				From string `bson:"fromstopref"`
			}
			if err := cur.Decode(&row); err != nil {
				cur.Close(ctx)
				return err
			}
			rowBytes := len(row.From) + 16
			if rowBytes > transferRepairMaxQuerySingleID {
				cur.Close(ctx)
				return errTransferRepairLimit
			}
			if len(batch) > 0 && batchBytes+rowBytes > transferRepairQueryBytes {
				break
			}
			batch = append(batch, row.From)
			batchBytes += rowBytes
		}
		iterationErr := cur.Err()
		closeErr := cur.Close(ctx)
		if iterationErr != nil {
			return iterationErr
		}
		if closeErr != nil {
			return closeErr
		}
		if len(batch) == 0 {
			return nil
		}
		last = batch[len(batch)-1]
		hasLast = true
		origins := uniqueNonempty(batch)
		present := make(map[string]bool, len(origins))
		if len(origins) > 0 {
			if err := forEachTransferRepairIDBatch(origins, func(refs []string) error {
				stageCur, err := stage.Find(ctx, bson.M{"_id": bson.M{"$in": refs}}, options.Find().SetProjection(bson.M{"_id": 1}).SetBatchSize(transferRepairWritePage))
				if err != nil {
					return err
				}
				for stageCur.Next(ctx) {
					var row struct {
						ID string `bson:"_id"`
					}
					if err := stageCur.Decode(&row); err != nil {
						stageCur.Close(ctx)
						return err
					}
					present[row.ID] = true
				}
				iterationErr := stageCur.Err()
				closeErr := stageCur.Close(ctx)
				if iterationErr != nil {
					return iterationErr
				}
				return closeErr
			}); err != nil {
				return fmt.Errorf("check staged transfer origins: %w", err)
			}
		}
		orphanIDs := make([]string, 0, len(origins))
		for _, origin := range origins {
			if !present[origin] {
				orphanIDs = append(orphanIDs, origin)
			}
		}
		deleted, err := removeOrphanTransferOriginBatch(ctx, lease, orphanIDs, config)
		if err != nil {
			return err
		}
		stats.Deleted += deleted
		stats.Origins += int64(len(orphanIDs))
	}
}

func removeOrphanTransferOriginBatch(ctx context.Context, lease *transferBuildLease, origins []string, config StopTransferBuildConfig) (int64, error) {
	if len(origins) == 0 {
		return 0, nil
	}
	var deleted int64
	err := lease.WithBatch(ctx, func(tx context.Context) error {
		var err error
		_, _, deleted, err = reconcileTransferEdges(tx, origins, nil, config)
		return err
	})
	if !errors.Is(err, errTransferRepairLimit) {
		return deleted, err
	}
	if len(origins) > 1 {
		middle := len(origins) / 2
		left, err := removeOrphanTransferOriginBatch(ctx, lease, origins[:middle], config)
		if err != nil {
			return left, err
		}
		right, err := removeOrphanTransferOriginBatch(ctx, lease, origins[middle:], config)
		return left + right, err
	}
	_, _, deleted, err = reconcileTransferOriginStreaming(ctx, lease, origins[0], nil, config)
	return deleted, err
}

func finalizeStreamingTransferRepair(ctx context.Context, lease *transferBuildLease, filter bson.M, started time.Time, cp transferBuildCheckpoint, linkRevision, rules string, view *stopservices.TransferMembershipView) error {
	return lease.WithBatch(ctx, func(tx context.Context) error {
		_, latest, _, err := ReadLinkedStopChanges(tx, linkRevision)
		if err != nil {
			return err
		}
		revision, current, err := stopservices.CurrentRevision(tx, lease.db)
		if err != nil {
			return err
		}
		if latest != linkRevision || !current || revision != view.Revision {
			return errors.New("stop transfer inputs changed during generation")
		}
		if err := stopservices.ConfirmTransferMembershipView(tx, lease.db, view); err != nil {
			return err
		}
		checkpointFilter := bson.M{"dataset": filter["dataset"]}
		if !cp.RebuildAfter.IsZero() {
			checkpointFilter["rebuildafter"] = cp.RebuildAfter
		}
		fields := bson.M{
			"lastmodified":         started.Add(-time.Millisecond),
			"transferrules":        rules,
			"linkedrevision":       linkRevision,
			"servicegenerations":   view.Generations,
			"stopservicesrevision": view.Revision,
			"servicefilteractive":  view.Active,
		}
		unset := bson.M{"servicestoprefshash": "", "standalonerules": "", "fullrepair": "", "departuregraphtransferpending": ""}
		if !cp.RebuildAfter.IsZero() {
			unset["rebuildafter"] = ""
		}
		result, err := database.GetCollection("dataset_versions").UpdateOne(tx, checkpointFilter, bson.M{"$set": fields, "$unset": unset}, options.Update().SetUpsert(cp.RebuildAfter.IsZero()))
		if err != nil {
			return err
		}
		if result.MatchedCount+result.UpsertedCount != 1 {
			return errors.New("stop transfer rebuild request changed during build")
		}
		return nil
	})
}

type streamingStoredTransfer struct {
	ID       interface{}           `bson:"_id"`
	From     string                `bson:"fromstopref"`
	To       string                `bson:"tostopref"`
	Type     ctdf.StopTransferType `bson:"type"`
	Distance int                   `bson:"distancemetres"`
	Walk     int                   `bson:"walkdurationseconds"`
	Min      int                   `bson:"minchangedurationseconds"`
	Total    int                   `bson:"totaldurationseconds"`
	Radius   int                   `bson:"generatedradiusmetres"`
}

func reconcileTransferOriginStreaming(ctx context.Context, lease *transferBuildLease, origin string, desired map[transferKey]transferCandidate, config StopTransferBuildConfig) (inserted, updated, deleted int64, err error) {
	if origin == "" {
		return 0, 0, 0, nil
	}
	config = config.withDefaults()
	collection := database.GetCollection("stop_transfers")
	base := bson.M{"datasource.originalformat": stopTransferGeneratorFormat, "fromstopref": origin}
	seen := make(map[transferKey]bool, len(desired))
	now := time.Now().Truncate(time.Millisecond)
	source := &ctdf.DataSourceReference{OriginalFormat: stopTransferGeneratorFormat, ProviderName: "Travigo", ProviderID: "travigo", DatasetID: "travigo-stop-transfers", Timestamp: now.Format(time.RFC3339)}
	var lastTo string
	hasLast := false
	pageLimit := min(transferRepairWritePage, transferRepairQueryBytes/(len(origin)+128))
	if pageLimit < 1 {
		pageLimit = 1
	}
	for {
		pageFilter := bson.M{}
		for key, value := range base {
			pageFilter[key] = value
		}
		if hasLast {
			pageFilter["tostopref"] = bson.M{"$gt": lastTo}
		}
		cur, findErr := collection.Find(ctx, pageFilter, options.Find().SetProjection(bson.M{"_id": 0, "tostopref": 1}).
			SetSort(bson.D{{Key: "tostopref", Value: 1}}).
			SetHint("generated_transfer_format_origin_to").
			SetLimit(int64(pageLimit)).SetBatchSize(int32(pageLimit)))
		if findErr != nil {
			return inserted, updated, deleted, findErr
		}
		page := make([]string, 0, pageLimit)
		pageBytes := 0
		for cur.Next(ctx) {
			var row struct {
				To string `bson:"tostopref"`
			}
			if decodeErr := cur.Decode(&row); decodeErr != nil {
				cur.Close(ctx)
				return inserted, updated, deleted, decodeErr
			}
			rowBytes := len(row.To) + 16
			if rowBytes > transferRepairMaxQuerySingleID {
				cur.Close(ctx)
				return inserted, updated, deleted, errTransferRepairLimit
			}
			if len(page) > 0 && pageBytes+rowBytes > transferRepairQueryBytes {
				break
			}
			page = append(page, row.To)
			pageBytes += rowBytes
			if len(page) >= pageLimit {
				break
			}
		}
		iterationErr := cur.Err()
		closeErr := cur.Close(ctx)
		if iterationErr != nil {
			return inserted, updated, deleted, iterationErr
		}
		if closeErr != nil {
			return inserted, updated, deleted, closeErr
		}
		if len(page) == 0 {
			break
		}
		lastTo = page[len(page)-1]
		hasLast = true
		targets := uniqueNonempty(page)
		if len(targets) == 0 {
			continue
		}
		existing := make(map[string]streamingStoredTransfer, len(targets))
		if err := forEachTransferRepairIDBatch(targets, func(refs []string) error {
			lookupFilter := bson.M{}
			for key, value := range base {
				lookupFilter[key] = value
			}
			lookupFilter["tostopref"] = bson.M{"$in": refs}
			lookup, lookupErr := collection.Find(ctx, lookupFilter, options.Find().SetProjection(bson.M{
				"_id": 1, "fromstopref": 1, "tostopref": 1, "type": 1, "distancemetres": 1,
				"walkdurationseconds": 1, "minchangedurationseconds": 1, "totaldurationseconds": 1, "generatedradiusmetres": 1,
			}).SetSort(bson.D{{Key: "tostopref", Value: 1}}).
				SetHint("generated_transfer_format_origin_to").SetBatchSize(transferRepairWritePage))
			if lookupErr != nil {
				return lookupErr
			}
			for lookup.Next(ctx) {
				var row streamingStoredTransfer
				if decodeErr := lookup.Decode(&row); decodeErr != nil {
					lookup.Close(ctx)
					return decodeErr
				}
				if _, exists := existing[row.To]; !exists {
					existing[row.To] = row
				}
			}
			lookupErr = lookup.Err()
			lookupCloseErr := lookup.Close(ctx)
			if lookupErr != nil {
				return lookupErr
			}
			return lookupCloseErr
		}); err != nil {
			return inserted, updated, deleted, err
		}

		models := make([]mongo.WriteModel, 0, len(targets))
		staleTargets := make([]string, 0)
		dedupeTargets := make(map[string]interface{})
		for _, target := range targets {
			key := transferKey{from: origin, to: target}
			candidate, wanted := desired[key]
			row, found := existing[target]
			if !wanted {
				if found {
					staleTargets = append(staleTargets, target)
				}
				continue
			}
			seen[key] = true
			if found {
				if row.Type != candidate.transferType || row.Distance != candidate.distanceMetres || row.Walk != candidate.walkDurationSeconds || row.Min != candidate.minChangeDurationSeconds || row.Total != candidate.totalDurationSeconds || row.Radius != candidate.generatedRadiusMetres {
					set := bson.M{
						"primaryidentifier":        fmt.Sprintf("generated-"+ctdf.StopTransferIDFormat, key.from, key.to),
						"type":                     candidate.transferType,
						"distancemetres":           candidate.distanceMetres,
						"walkdurationseconds":      candidate.walkDurationSeconds,
						"minchangedurationseconds": candidate.minChangeDurationSeconds,
						"totaldurationseconds":     candidate.totalDurationSeconds,
						"generatedradiusmetres":    candidate.generatedRadiusMetres,
						"modificationdatetime":     now,
						"datasource":               source,
					}
					models = append(models, mongo.NewUpdateOneModel().SetFilter(bson.M{"_id": row.ID}).SetUpdate(bson.M{"$set": set}))
				}
				dedupeTargets[target] = row.ID
				continue
			}
			set := bson.M{
				"primaryidentifier":        fmt.Sprintf("generated-"+ctdf.StopTransferIDFormat, key.from, key.to),
				"fromstopref":              key.from,
				"tostopref":                key.to,
				"type":                     candidate.transferType,
				"distancemetres":           candidate.distanceMetres,
				"walkdurationseconds":      candidate.walkDurationSeconds,
				"minchangedurationseconds": candidate.minChangeDurationSeconds,
				"totaldurationseconds":     candidate.totalDurationSeconds,
				"generatedradiusmetres":    candidate.generatedRadiusMetres,
				"creationdatetime":         now,
				"modificationdatetime":     now,
				"datasource":               source,
			}
			filter := bson.M{"fromstopref": key.from, "tostopref": key.to, "datasource.originalformat": stopTransferGeneratorFormat}
			models = append(models, mongo.NewUpdateOneModel().SetFilter(filter).SetUpdate(bson.M{"$setOnInsert": set}).SetUpsert(true))
		}
		if len(models) > 0 {
			var pageInserted, pageUpdated, pageDeleted int64
			if writeErr := lease.WithBatch(ctx, func(tx context.Context) error {
				result, err := collection.BulkWrite(tx, models, options.BulkWrite().SetOrdered(false))
				if err != nil {
					return err
				}
				pageInserted = result.UpsertedCount
				pageUpdated = result.ModifiedCount
				pageDeleted = result.DeletedCount
				return nil
			}); writeErr != nil {
				return inserted, updated, deleted, writeErr
			}
			inserted += pageInserted
			updated += pageUpdated
			deleted += pageDeleted
		}
		for _, target := range staleTargets {
			removed, deleteErr := deleteGeneratedTransfersForTargetPaged(ctx, lease, origin, target, nil)
			if deleteErr != nil {
				return inserted, updated, deleted, deleteErr
			}
			deleted += removed
		}
		for target, keepID := range dedupeTargets {
			removed, deleteErr := dedupeGeneratedTransfersForTarget(ctx, lease, origin, target, keepID)
			if deleteErr != nil {
				return inserted, updated, deleted, deleteErr
			}
			deleted += removed
		}
	}
	missing := make([]transferCandidate, 0, len(desired))
	for key, candidate := range desired {
		if key.from == origin && !seen[key] {
			missing = append(missing, candidate)
		}
	}
	for start := 0; start < len(missing); start += transferRepairWritePage {
		end := min(start+transferRepairWritePage, len(missing))
		models := make([]mongo.WriteModel, 0, end-start)
		for _, candidate := range missing[start:end] {
			key := candidate.key
			set := bson.M{
				"primaryidentifier":        fmt.Sprintf("generated-"+ctdf.StopTransferIDFormat, key.from, key.to),
				"fromstopref":              key.from,
				"tostopref":                key.to,
				"type":                     candidate.transferType,
				"distancemetres":           candidate.distanceMetres,
				"walkdurationseconds":      candidate.walkDurationSeconds,
				"minchangedurationseconds": candidate.minChangeDurationSeconds,
				"totaldurationseconds":     candidate.totalDurationSeconds,
				"generatedradiusmetres":    candidate.generatedRadiusMetres,
				"creationdatetime":         now,
				"modificationdatetime":     now,
				"datasource":               source,
			}
			filter := bson.M{"fromstopref": key.from, "tostopref": key.to, "datasource.originalformat": stopTransferGeneratorFormat}
			models = append(models, mongo.NewUpdateOneModel().SetFilter(filter).SetUpdate(bson.M{"$setOnInsert": set}).SetUpsert(true))
		}
		var pageInserted int64
		if writeErr := lease.WithBatch(ctx, func(tx context.Context) error {
			result, err := collection.BulkWrite(tx, models, options.BulkWrite().SetOrdered(false))
			if err != nil {
				return err
			}
			pageInserted = result.UpsertedCount
			return nil
		}); writeErr != nil {
			return inserted, updated, deleted, writeErr
		}
		inserted += pageInserted
	}
	malformedDeleted, err := deleteGeneratedTransferRowsPaged(ctx, lease, bson.M{
		"datasource.originalformat": stopTransferGeneratorFormat,
		"fromstopref":               origin,
		"tostopref":                 nil,
	})
	if err != nil {
		return inserted, updated, deleted, err
	}
	deleted += malformedDeleted
	return inserted, updated, deleted, nil
}
