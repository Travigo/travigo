package developerapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type usageDimension struct {
	AccountID   primitive.ObjectID
	AppID       primitive.ObjectID
	KeyID       string
	OperationID string
	Outcome     string
	StatusClass string
	Hour        time.Time
}

type counters struct {
	Requests, Units, HandlerErrors int64
	RecordedAt                     time.Time
}

type usageBatch struct {
	id        string
	expiresAt time.Time
	totals    map[usageDimension]counters
	lastUsed  map[primitive.ObjectID]time.Time
}

type usageRecorder struct {
	mu      sync.Mutex
	active  *usageBatch
	dropped int64
}

var usage usageRecorder

func (r *usageRecorder) add(key usageDimension, keyID primitive.ObjectID, units, handlerErrors int64, started time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active == nil {
		r.active = &usageBatch{
			id: primitive.NewObjectID().Hex(), expiresAt: time.Now().UTC().Add(90 * 24 * time.Hour),
			totals: make(map[usageDimension]counters), lastUsed: make(map[primitive.ObjectID]time.Time),
		}
	}
	batch := r.active
	total, exists := batch.totals[key]
	// Bound distinct dimensions during a storage outage, not requests per key.
	if !exists && len(batch.totals) >= 10000 {
		r.dropped++
		return
	}
	total.Requests++
	total.Units += units
	total.HandlerErrors += handlerErrors
	total.RecordedAt = time.Now().UTC()
	batch.totals[key] = total
	if key.Outcome == "admitted" && started.After(batch.lastUsed[keyID]) {
		batch.lastUsed[keyID] = started
	}
}

func (r *usageRecorder) take() *usageBatch {
	r.mu.Lock()
	defer r.mu.Unlock()
	batch := r.active
	r.active = nil
	if r.dropped > 0 {
		log.Warn().Int64("dropped", r.dropped).Msg("Developer usage exceeded dimension limit")
		r.dropped = 0
	}
	return batch
}

// Retain one immutable batch on failure. Its fragment IDs stay stable across
// retries, including after a partial bulk write. New requests use a fresh map.
func StartUsageRecorder() func(context.Context) {
	stop := make(chan context.Context, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		var pending *usageBatch
		ctx := context.Background()
		draining := false
		for {
			if !draining {
				select {
				case <-ticker.C:
				case ctx = <-stop:
					draining = true
				}
			}
			if pending == nil {
				pending = usage.take()
			}
			if pending == nil {
				if draining {
					return
				}
				continue
			}
			if err := pending.flush(ctx); err != nil {
				log.Warn().Err(err).Msg("Failed to flush developer API usage, retaining batch")
				if draining {
					select {
					case <-ctx.Done():
						return
					case <-time.After(time.Second):
					}
				}
				continue
			}
			pending = nil
		}
	}()
	return func(ctx context.Context) {
		stop <- ctx
		select {
		case <-done:
		case <-ctx.Done():
			log.Warn().Msg("Developer usage drain timed out")
		}
	}
}

func (b *usageBatch) flush(parent context.Context) error {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	usageModels := make([]mongo.WriteModel, 0, len(b.totals))
	for dimension, total := range b.totals {
		fragmentID := usageFragmentID(b.id, dimension)
		filter := bson.M{"_id": fragmentID}
		update := bson.M{
			"$setOnInsert": bson.M{
				"_id": fragmentID, "account_id": dimension.AccountID, "app_id": dimension.AppID,
				"key_id": dimension.KeyID, "operation_id": dimension.OperationID, "outcome": dimension.Outcome, "status_class": dimension.StatusClass,
				"hour": dimension.Hour, "requests": total.Requests, "units": total.Units,
				"handler_errors": total.HandlerErrors, "recorded_at": total.RecordedAt,
				"expires_at": b.expiresAt,
			},
		}
		usageModels = append(usageModels, mongo.NewUpdateOneModel().SetFilter(filter).SetUpdate(update).SetUpsert(true))
	}
	if _, err := database.GetCollection(usageCollection).BulkWrite(ctx, usageModels, options.BulkWrite().SetOrdered(false)); err != nil {
		return err
	}
	keyModels := make([]mongo.WriteModel, 0, len(b.lastUsed))
	for keyID, lastSeen := range b.lastUsed {
		keyModels = append(keyModels, mongo.NewUpdateOneModel().SetFilter(bson.M{"_id": keyID}).SetUpdate(bson.M{"$max": bson.M{"last_used_at": lastSeen}}))
	}
	if len(keyModels) > 0 {
		if _, err := database.GetCollection(keysCollection).BulkWrite(ctx, keyModels, options.BulkWrite().SetOrdered(false)); err != nil {
			return err
		}
	}
	return nil
}

func usageFragmentID(flushID string, dimension usageDimension) string {
	value := fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s", flushID,
		dimension.AccountID.Hex(), dimension.AppID.Hex(), dimension.KeyID, dimension.OperationID,
		dimension.Outcome, dimension.StatusClass, dimension.Hour.UTC().Format(time.RFC3339Nano))
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}
