package darwin

import (
	"context"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const (
	darwinRetryInterval = 90 * time.Second
	// darwinRetryBatchSize bounds one retry scan so a large expired backlog
	// cannot be loaded into memory at once. Oldest records are retried first.
	darwinRetryBatchSize = 1000
)

type darwinFormationRetryRecord struct {
	ID               primitive.ObjectID `bson:"_id"`
	CreationDateTime time.Time          `bson:"creationdatetime"`
	Record           ScheduleFormations `bson:"record"`
}

type darwinFormationRetry struct {
	record     darwinFormationRetryRecord
	records    []darwinFormationRetryRecord
	superseded []primitive.ObjectID
}

func RetryRecords(dispatcher workDispatcher) {
	retryRecordsCollection := database.GetCollection("retry_records")

	for {
		retries, err := pendingDarwinFormationRetries(context.Background(), retryRecordsCollection)
		if err != nil {
			log.Error().Err(err).Msg("Failed to load Darwin formation retry records")
			time.Sleep(darwinRetryInterval)
			continue
		}

		for _, retry := range retries {
			retry := retry
			resolveDarwinRunAlias(dispatcher, retry.record.Record.RID)
			// Submit on the same shard as live updates to preserve queue order;
			// the atomic allocation timestamp check also rejects old retries that
			// are discovered after newer live formations have already completed.
			dispatcher.Submit(darwinDispatchRIDKey(dispatcher, retry.record.Record.RID), func() {
				records := retry.records
				if len(records) == 0 {
					records = []darwinFormationRetryRecord{retry.record}
				}
				for _, record := range records {
					if record.Record.ReceivedAt.IsZero() {
						if record.CreationDateTime.IsZero() {
							log.Error().Str("rid", record.Record.RID).Msg("Skipping Darwin formation retry without a receipt time")
							return
						}
						record.Record.ReceivedAt = record.CreationDateTime
					}
					if record.Record.ReceiptOrder == "" {
						record.Record.ReceiptOrder = darwinFormationReceiptOrder(record.Record.ReceivedAt)
					}
					if err := applyDarwinScheduleFormation(context.Background(), record.Record); err != nil {
						// Expected while the schedule has not arrived yet. The live
						// path already logged the original failure.
						log.Debug().
							Err(err).
							Str("rid", record.Record.RID).
							Msg("Darwin formation retry is not ready")

						// Keep the complete candidate set so the next pass can retry it.
						return
					}
				}

				consumedIDs := make([]primitive.ObjectID, 0, len(records)+len(retry.superseded))
				for _, record := range records {
					consumedIDs = append(consumedIDs, record.ID)
				}
				consumedIDs = append(consumedIDs, retry.superseded...)
				if _, err := retryRecordsCollection.DeleteMany(
					context.Background(),
					bson.M{"_id": bson.M{"$in": consumedIDs}},
				); err != nil {
					log.Error().
						Err(err).
						Str("rid", retry.record.Record.RID).
						Msg("Failed to delete consumed Darwin formation retry records")
				}
			})
		}

		time.Sleep(darwinRetryInterval)
	}
}

// pendingDarwinFormationRetries keeps the latest provider-timestamped and
// latest-by-receipt candidates per run. Redis arbitrates them in receipt order.
func pendingDarwinFormationRetries(ctx context.Context, collection *mongo.Collection) ([]darwinFormationRetry, error) {
	cursor, err := collection.Find(
		ctx,
		bson.M{"type": "realtimedarwin_formation"},
		options.Find().
			SetSort(bson.D{{Key: "creationdatetime", Value: 1}}).
			SetLimit(darwinRetryBatchSize).
			SetProjection(bson.M{"_id": 1, "creationdatetime": 1, "record": 1}),
	)
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)

	var records []darwinFormationRetryRecord
	if err := cursor.All(ctx, &records); err != nil {
		return nil, err
	}

	return dedupeDarwinFormationRetries(records), nil
}

func dedupeDarwinFormationRetries(records []darwinFormationRetryRecord) []darwinFormationRetry {
	type retryGroup struct {
		records             []darwinFormationRetryRecord
		latest              darwinFormationRetryRecord
		latestProvider      darwinFormationRetryRecord
		hasProvider         bool
		latestUntimestamped darwinFormationRetryRecord
		hasUntimestamped    bool
		watermark           time.Time
	}
	groups := make(map[string]*retryGroup, len(records))
	runOrder := make([]string, 0, len(records))
	for _, record := range records {
		rid := strings.TrimSpace(record.Record.RID)
		if rid == "" || len(record.Record.Formations) == 0 {
			continue
		}
		group, found := groups[rid]
		if !found {
			group = &retryGroup{latest: record}
			groups[rid] = group
			runOrder = append(runOrder, rid)
		} else if retryReceiptNewer(record, group.latest) {
			group.latest = record
		}
		group.records = append(group.records, record)
		group.watermark = laterObservation(group.watermark, formationProviderWatermark(record.Record))
		if record.Record.ObservedAt.IsZero() {
			if !group.hasUntimestamped || retryReceiptNewer(record, group.latestUntimestamped) {
				group.latestUntimestamped = record
				group.hasUntimestamped = true
			}
		} else if !group.hasProvider || record.Record.ObservedAt.UnixMilli() > group.latestProvider.Record.ObservedAt.UnixMilli() ||
			(record.Record.ObservedAt.UnixMilli() == group.latestProvider.Record.ObservedAt.UnixMilli() && retryReceiptNewer(record, group.latestProvider)) {
			group.latestProvider = record
			group.hasProvider = true
		}
	}

	retries := make([]darwinFormationRetry, 0, len(runOrder))
	for _, rid := range runOrder {
		group := groups[rid]
		candidates := make([]darwinFormationRetryRecord, 0, 2)
		if group.hasProvider {
			latestProvider := group.latestProvider
			latestProvider.Record.ProviderObservedAtWatermark = group.watermark
			candidates = append(candidates, latestProvider)
		}
		if group.hasUntimestamped && (len(candidates) == 0 || group.latestUntimestamped.ID != candidates[0].ID) {
			latestUntimestamped := group.latestUntimestamped
			latestUntimestamped.Record.ProviderObservedAtWatermark = group.watermark
			candidates = append(candidates, latestUntimestamped)
		}
		if len(candidates) == 0 {
			candidates = append(candidates, group.latest)
		}
		if len(candidates) == 2 && retryReceiptNewer(candidates[0], candidates[1]) {
			candidates[0], candidates[1] = candidates[1], candidates[0]
		}
		selected := make(map[primitive.ObjectID]struct{}, len(candidates))
		for _, candidate := range candidates {
			selected[candidate.ID] = struct{}{}
		}
		superseded := make([]primitive.ObjectID, 0, len(group.records)-len(candidates))
		for _, record := range group.records {
			if _, keep := selected[record.ID]; !keep {
				superseded = append(superseded, record.ID)
			}
		}
		latest := group.latest
		latest.Record.ProviderObservedAtWatermark = group.watermark
		retries = append(retries, darwinFormationRetry{
			record: latest, records: candidates, superseded: superseded,
		})
	}

	return retries
}

func retryReceiptNewer(candidate, current darwinFormationRetryRecord) bool {
	candidateReceivedAt := candidate.Record.ReceivedAt
	if candidateReceivedAt.IsZero() {
		candidateReceivedAt = candidate.CreationDateTime
	}
	currentReceivedAt := current.Record.ReceivedAt
	if currentReceivedAt.IsZero() {
		currentReceivedAt = current.CreationDateTime
	}
	if candidateReceivedAt.UnixMilli() != currentReceivedAt.UnixMilli() {
		return candidateReceivedAt.UnixMilli() > currentReceivedAt.UnixMilli()
	}
	candidateOrder := candidate.Record.ReceiptOrder
	if candidateOrder == "" {
		candidateOrder = darwinFormationReceiptOrder(candidateReceivedAt)
	}
	currentOrder := current.Record.ReceiptOrder
	if currentOrder == "" {
		currentOrder = darwinFormationReceiptOrder(currentReceivedAt)
	}
	if candidateOrder != currentOrder {
		return candidateOrder > currentOrder
	}
	if !candidate.CreationDateTime.Equal(current.CreationDateTime) {
		return candidate.CreationDateTime.After(current.CreationDateTime)
	}
	return candidate.ID.Hex() > current.ID.Hex()
}

func formationProviderWatermark(formation ScheduleFormations) time.Time {
	return laterObservation(formation.ObservedAt, formation.ProviderObservedAtWatermark)
}

func laterObservation(left, right time.Time) time.Time {
	if left.IsZero() || (!right.IsZero() && right.UnixMilli() > left.UnixMilli()) {
		return right
	}
	return left
}
