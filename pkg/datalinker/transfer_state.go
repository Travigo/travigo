package datalinker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const (
	transferSnapshotCollection     = "stop_transfer_snapshots"
	transferDirtyCollection        = "stop_transfer_dirty_origins"
	transferBuildStateCollection   = "stop_transfer_build_state"
	transferBuildLeaseID           = "stop-transfer-build"
	transferBuildLeaseDuration     = 2 * time.Minute
	transferBuildHeartbeatInterval = 30 * time.Second
	transferDirtyBatchSize         = 500
)

// transferBuildLease is an expiring, token-fenced lease. A worker must run
// every output mutation in WithBatch; that transaction verifies and extends
// the lease before invoking its callback.
type transferBuildLease struct {
	db            *mongo.Database
	token         string
	cleanupTokens []string
	mu            sync.Mutex
	stopHeartbeat context.CancelFunc
	heartbeatDone chan struct{}
}

type transferBuildState struct {
	ID            string    `bson:"_id"`
	Token         string    `bson:"token"`
	ExpiresAt     time.Time `bson:"expires_at"`
	CleanupTokens []string  `bson:"cleanup_tokens"`
}

func acquireTransferBuild(ctx context.Context) (*transferBuildLease, error) {
	if database.Instance == nil || database.Instance.Database == nil {
		return nil, errors.New("acquire transfer build lease: database is not connected")
	}
	var random [24]byte
	if _, err := rand.Read(random[:]); err != nil {
		return nil, fmt.Errorf("create transfer build token: %w", err)
	}
	token := hex.EncodeToString(random[:])
	coll := database.Instance.Database.Collection(transferBuildStateCollection)
	now := time.Now()
	cleanupTokens := make([]string, 0)
	var previous transferBuildState
	if err := coll.FindOne(ctx, bson.M{"_id": transferBuildLeaseID, "$or": bson.A{
		bson.M{"expires_at": bson.M{"$lte": now}},
		bson.M{"token": bson.M{"$exists": false}},
	}}).Decode(&previous); err == nil {
		cleanupTokens = append(cleanupTokens, previous.CleanupTokens...)
		if previous.Token != "" {
			cleanupTokens = append(cleanupTokens, previous.Token)
		}
		cleanupTokens = uniqueNonempty(cleanupTokens)
	} else if err != mongo.ErrNoDocuments {
		return nil, fmt.Errorf("read expired transfer build lease: %w", err)
	}
	filter := bson.M{"_id": transferBuildLeaseID, "$or": bson.A{
		bson.M{"expires_at": bson.M{"$lte": now}}, bson.M{"token": bson.M{"$exists": false}},
	}}
	update := bson.M{"$set": bson.M{"token": token, "expires_at": now.Add(transferBuildLeaseDuration)}}
	var state transferBuildState
	err := coll.FindOneAndUpdate(ctx, filter, update, options.FindOneAndUpdate().SetUpsert(true).SetReturnDocument(options.After)).Decode(&state)
	if err != nil {
		if mongo.IsDuplicateKeyError(err) || err == mongo.ErrNoDocuments {
			return nil, errors.New("another journey transfer build is active")
		}
		return nil, fmt.Errorf("acquire transfer build lease: %w", err)
	}
	cleanupTokens = uniqueNonempty(append(cleanupTokens, state.CleanupTokens...))
	if cleanupTokens == nil {
		cleanupTokens = make([]string, 0)
	}
	if _, err := coll.UpdateOne(ctx, bson.M{"_id": transferBuildLeaseID, "token": token}, bson.M{"$set": bson.M{"cleanup_tokens": cleanupTokens}}); err != nil {
		_, _ = coll.UpdateOne(ctx, bson.M{"_id": transferBuildLeaseID, "token": token}, bson.M{"$set": bson.M{"expires_at": time.Now()}, "$unset": bson.M{"token": ""}})
		return nil, fmt.Errorf("normalize transfer repair cleanup debt: %w", err)
	}
	lease := &transferBuildLease{db: database.Instance.Database, token: token, cleanupTokens: cleanupTokens, heartbeatDone: make(chan struct{})}
	heartbeatCtx, stopHeartbeat := context.WithCancel(context.WithoutCancel(ctx))
	lease.stopHeartbeat = stopHeartbeat
	go lease.heartbeat(heartbeatCtx)
	return lease, nil
}

func (l *transferBuildLease) heartbeat(ctx context.Context) {
	defer close(l.heartbeatDone)
	ticker := time.NewTicker(transferBuildHeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			renewCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			_ = l.Renew(renewCtx)
			cancel()
		}
	}
}

// WithBatch fences callback mutations against expired or superseded workers.
// Mongo transactions are required so lease validation and output writes share
// one atomic commit.
func (l *transferBuildLease) WithBatch(ctx context.Context, callback func(context.Context) error) error {
	if l == nil || l.db == nil || callback == nil {
		return errors.New("transfer build lease and callback are required")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	session, err := l.db.Client().StartSession()
	if err != nil {
		return fmt.Errorf("start transfer build transaction: %w", err)
	}
	defer session.EndSession(ctx)
	_, err = session.WithTransaction(ctx, func(sc mongo.SessionContext) (interface{}, error) {
		now := time.Now()
		result, err := l.db.Collection(transferBuildStateCollection).UpdateOne(sc,
			bson.M{"_id": transferBuildLeaseID, "token": l.token, "expires_at": bson.M{"$gt": now}},
			bson.M{"$set": bson.M{"expires_at": now.Add(transferBuildLeaseDuration)}})
		if err != nil {
			return nil, fmt.Errorf("fence transfer build batch: %w", err)
		}
		if result.MatchedCount != 1 {
			return nil, errors.New("transfer build lease expired or was superseded")
		}
		if err := callback(sc); err != nil {
			return nil, err
		}
		return nil, nil
	})
	return err
}

// Renew extends the lease during long input scans or edge calculations. A
// failed renewal means this worker has lost ownership and must stop.
func (l *transferBuildLease) Renew(ctx context.Context) error {
	if l == nil || l.db == nil {
		return errors.New("transfer build lease is required")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	result, err := l.db.Collection(transferBuildStateCollection).UpdateOne(ctx,
		bson.M{"_id": transferBuildLeaseID, "token": l.token, "expires_at": bson.M{"$gt": now}},
		bson.M{"$set": bson.M{"expires_at": now.Add(transferBuildLeaseDuration)}})
	if err != nil {
		return fmt.Errorf("renew transfer build lease: %w", err)
	}
	if result.MatchedCount != 1 {
		return errors.New("transfer build lease expired or was superseded")
	}
	return nil
}

func (l *transferBuildLease) LoadSnapshots(ctx context.Context) (map[string]transferSnapshot, error) {
	result := make(map[string]transferSnapshot)
	cur, err := l.db.Collection(transferSnapshotCollection).Find(ctx, bson.M{})
	if err != nil {
		return nil, fmt.Errorf("read transfer snapshots: %w", err)
	}
	defer cur.Close(ctx)
	for cur.Next(ctx) {
		var snapshot transferSnapshot
		if err := cur.Decode(&snapshot); err != nil {
			return nil, fmt.Errorf("decode transfer snapshot: %w", err)
		}
		result[snapshot.ID] = snapshot
	}
	if err := cur.Err(); err != nil {
		return nil, fmt.Errorf("read transfer snapshots: %w", err)
	}
	return result, nil
}

func (l *transferBuildLease) Pending(ctx context.Context) (map[string]bool, error) {
	result := make(map[string]bool)
	cur, err := l.db.Collection(transferDirtyCollection).Find(ctx, bson.M{})
	if err != nil {
		return nil, fmt.Errorf("read dirty transfer origins: %w", err)
	}
	defer cur.Close(ctx)
	for cur.Next(ctx) {
		var row struct {
			ID string `bson:"_id"`
		}
		if err := cur.Decode(&row); err != nil {
			return nil, err
		}
		result[row.ID] = true
	}
	if err := cur.Err(); err != nil {
		return nil, fmt.Errorf("read dirty transfer origins: %w", err)
	}
	return result, nil
}

func (l *transferBuildLease) HasPending(ctx context.Context) (bool, error) {
	if l == nil || l.db == nil {
		return false, errors.New("transfer build lease is required")
	}
	err := l.db.Collection(transferDirtyCollection).FindOne(ctx, bson.M{}, options.FindOne().SetProjection(bson.D{{Key: "_id", Value: 1}})).Err()
	if errors.Is(err, mongo.ErrNoDocuments) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check dirty transfer origins: %w", err)
	}
	return true, nil
}

// MarkDirty persists origins before source journey writes begin. The separate
// durable collection makes partial source writes replayable after a crash.
func (l *transferBuildLease) MarkDirty(ctx context.Context, origins []string) error {
	if len(origins) == 0 {
		return nil
	}
	for batch := range slices.Chunk(uniqueNonempty(origins), transferDirtyBatchSize) {
		rows := dirtyOriginRows(batch)
		if len(rows) == 0 {
			continue
		}
		if err := l.WithBatch(ctx, func(batchCtx context.Context) error {
			_, err := l.db.Collection(transferDirtyCollection).BulkWrite(batchCtx, dirtyUpserts(rows), options.BulkWrite().SetOrdered(false))
			if err != nil {
				return fmt.Errorf("persist dirty transfer origins: %w", err)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func dirtyOriginRows(origins []string) []interface{} {
	rows := make([]interface{}, 0, len(origins))
	seen := make(map[string]struct{}, len(origins))
	for _, id := range origins {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		rows = append(rows, bson.M{"_id": id})
		seen[id] = struct{}{}
	}
	return rows
}

func dirtyUpserts(rows []interface{}) []mongo.WriteModel {
	models := make([]mongo.WriteModel, 0, len(rows))
	for _, value := range rows {
		id := value.(bson.M)["_id"]
		models = append(models, mongo.NewUpdateOneModel().SetFilter(bson.M{"_id": id}).SetUpdate(bson.M{"$setOnInsert": bson.M{"created_at": time.Now()}}).SetUpsert(true))
	}
	return models
}

// SaveSnapshots performs changed-only replacements/upserts and removals. Call
// it only from WithBatch so the lease fence and data commit are atomic.
func (l *transferBuildLease) SaveSnapshots(ctx context.Context, snapshots []transferSnapshot, removed []string) error {
	coll := l.db.Collection(transferSnapshotCollection)
	models := make([]mongo.WriteModel, 0, len(snapshots))
	for _, snapshot := range snapshots {
		if snapshot.ID == "" {
			return errors.New("transfer snapshot ID is required")
		}
		// RepairTile is a temporary key used only by the full-repair scratch
		// collection. Durable snapshots retain the canonical incremental tile.
		snapshot.RepairTile = ""
		models = append(models, mongo.NewReplaceOneModel().SetFilter(bson.M{"_id": snapshot.ID}).SetReplacement(snapshot).SetUpsert(true))
	}
	if len(models) > 0 {
		if _, err := coll.BulkWrite(ctx, models, options.BulkWrite().SetOrdered(false)); err != nil {
			return fmt.Errorf("save transfer snapshots: %w", err)
		}
	}
	if len(removed) > 0 {
		if err := forEachTransferRepairIDBatch(uniqueNonempty(removed), func(ids []string) error {
			_, err := coll.DeleteMany(ctx, bson.M{"_id": bson.M{"$in": ids}})
			return err
		}); err != nil {
			return fmt.Errorf("remove transfer snapshots: %w", err)
		}
	}
	return nil
}

func (l *transferBuildLease) ClearDirty(ctx context.Context, origins []string) error {
	if len(origins) == 0 {
		return nil
	}
	return forEachTransferRepairIDBatch(uniqueNonempty(origins), func(ids []string) error {
		_, err := l.db.Collection(transferDirtyCollection).DeleteMany(ctx, bson.M{"_id": bson.M{"$in": ids}})
		if err != nil {
			return fmt.Errorf("clear dirty transfer origins: %w", err)
		}
		return nil
	})
}

func (l *transferBuildLease) Release(ctx context.Context) error {
	if l == nil || l.db == nil {
		return nil
	}
	if l.cleanupTokens == nil {
		l.cleanupTokens = make([]string, 0)
	}
	if l.stopHeartbeat != nil {
		l.stopHeartbeat()
		<-l.heartbeatDone
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	_, err := l.db.Collection(transferBuildStateCollection).UpdateOne(ctx,
		bson.M{"_id": transferBuildLeaseID, "token": l.token},
		bson.M{"$set": bson.M{"expires_at": time.Now(), "cleanup_tokens": l.cleanupTokens}, "$unset": bson.M{"token": ""}})
	if err != nil {
		return fmt.Errorf("release transfer build lease: %w", err)
	}
	return nil
}

func (l *transferBuildLease) TrackRepairStage(ctx context.Context) error {
	if l == nil || l.db == nil || l.token == "" {
		return errors.New("transfer build lease is required")
	}
	if slices.Contains(l.cleanupTokens, l.token) {
		return nil
	}
	if err := l.WithBatch(ctx, func(tx context.Context) error {
		_, err := l.db.Collection(transferBuildStateCollection).UpdateOne(tx, bson.M{"_id": transferBuildLeaseID, "token": l.token}, bson.M{"$addToSet": bson.M{"cleanup_tokens": l.token}})
		return err
	}); err != nil {
		return err
	}
	l.cleanupTokens = append(l.cleanupTokens, l.token)
	return nil
}

func (l *transferBuildLease) ClearRepairStage(ctx context.Context) error {
	if l == nil || l.db == nil || l.token == "" {
		return errors.New("transfer build lease is required")
	}
	if !slices.Contains(l.cleanupTokens, l.token) {
		return nil
	}
	if err := l.WithBatch(ctx, func(tx context.Context) error {
		_, err := l.db.Collection(transferBuildStateCollection).UpdateOne(tx, bson.M{"_id": transferBuildLeaseID, "token": l.token}, bson.M{"$pull": bson.M{"cleanup_tokens": l.token}})
		return err
	}); err != nil {
		return err
	}
	cleaned := l.cleanupTokens[:0]
	for _, token := range l.cleanupTokens {
		if token != l.token {
			cleaned = append(cleaned, token)
		}
	}
	l.cleanupTokens = cleaned
	return nil
}

func (l *transferBuildLease) ClearExpiredRepairStage(ctx context.Context, token string) error {
	if l == nil || l.db == nil || token == "" {
		return errors.New("transfer build lease and stage token are required")
	}
	if !slices.Contains(l.cleanupTokens, token) {
		return nil
	}
	if err := l.WithBatch(ctx, func(tx context.Context) error {
		_, err := l.db.Collection(transferBuildStateCollection).UpdateOne(tx, bson.M{"_id": transferBuildLeaseID, "token": l.token}, bson.M{"$pull": bson.M{"cleanup_tokens": token}})
		return err
	}); err != nil {
		return err
	}
	cleaned := l.cleanupTokens[:0]
	for _, pending := range l.cleanupTokens {
		if pending != token {
			cleaned = append(cleaned, pending)
		}
	}
	l.cleanupTokens = cleaned
	return nil
}
