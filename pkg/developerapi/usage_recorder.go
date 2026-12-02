package developerapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const usageQueueCapacity = 10000

type usageEvent struct {
	AccountID     primitive.ObjectID
	AppID         primitive.ObjectID
	KeyID         string
	KeyObjectID   primitive.ObjectID
	OperationID   string
	Outcome       string
	StatusClass   string
	Hour          time.Time
	Requests      int64
	Units         int64
	HandlerErrors int64
	RecordedAt    time.Time
	LastUsedAt    time.Time
}

var recorderMu sync.Mutex
var usageQueue chan usageEvent
var usageStop chan struct{}
var usageDone chan struct{}
var usageProcessID string
var usageDrainContext context.Context
var usageFlushSequence atomic.Uint64
var usageDropped atomic.Uint64
var stopOnce sync.Once

func StartUsageRecorder() {
	recorderMu.Lock()
	defer recorderMu.Unlock()
	if usageQueue != nil {
		return
	}
	usageQueue = make(chan usageEvent, usageQueueCapacity)
	usageStop = make(chan struct{})
	usageDone = make(chan struct{})
	usageProcessID = primitive.NewObjectID().Hex()
	usageDrainContext = nil
	usageFlushSequence.Store(0)
	usageDropped.Store(0)
	stopOnce = sync.Once{}
	go runUsageRecorder(usageQueue, usageStop, usageDone)
}

func StopUsageRecorder(ctx context.Context) {
	recorderMu.Lock()
	stop := usageStop
	done := usageDone
	usageDrainContext = ctx
	recorderMu.Unlock()
	if stop == nil {
		return
	}
	stopOnce.Do(func() { close(stop) })
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func queueUsage(event usageEvent) {
	recorderMu.Lock()
	queue := usageQueue
	recorderMu.Unlock()
	if queue == nil {
		usageDropped.Add(1)
		return
	}
	select {
	case queue <- event:
	default:
		usageDropped.Add(1)
	}
}

func runUsageRecorder(queue <-chan usageEvent, stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	var pending []usageEvent
	var pendingID string
	for {
		select {
		case <-ticker.C:
			if len(pending) == 0 {
				pending = readUsageBatch(queue)
				if len(pending) > 0 {
					pendingID = nextUsageFlushID()
				}
			}
			if len(pending) > 0 {
				if err := flushUsageEvents(pending, pendingID); err != nil {
					log.Warn().Err(err).Int("events", len(pending)).Msg("Failed to flush developer API usage; retaining batch for retry")
				} else {
					pending = nil
					pendingID = ""
				}
			}
		case <-stop:
			ctx := usageShutdownContext()
			for {
				if len(pending) == 0 {
					pending = readUsageBatch(queue)
					if len(pending) == 0 {
						break
					}
					pendingID = nextUsageFlushID()
				}
				if err := flushUsageEvents(pending, pendingID); err == nil {
					pending = nil
					pendingID = ""
					continue
				} else {
					log.Warn().Err(err).Int("events", len(pending)).Msg("Developer API usage drain retry failed")
				}
				timer := time.NewTimer(time.Second)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					log.Warn().Int("events", len(pending)).Msg("Developer API usage batch remains unflushed at shutdown deadline")
					return
				}
			}
			if dropped := usageDropped.Swap(0); dropped > 0 {
				log.Warn().Uint64("dropped", dropped).Msg("Developer API usage events were dropped")
			}
			return
		}
	}
}

func usageShutdownContext() context.Context {
	recorderMu.Lock()
	defer recorderMu.Unlock()
	if usageDrainContext != nil {
		return usageDrainContext
	}
	return context.Background()
}

func nextUsageFlushID() string {
	return fmt.Sprintf("%s-%d", usageProcessID, usageFlushSequence.Add(1))
}

func readUsageBatch(queue <-chan usageEvent) []usageEvent {
	events := make([]usageEvent, 0, 10000)
	for len(events) < cap(events) {
		select {
		case event := <-queue:
			events = append(events, event)
		default:
			return events
		}
	}
	return events
}

type usageDimension struct {
	AccountID   primitive.ObjectID
	AppID       primitive.ObjectID
	KeyID       string
	OperationID string
	Outcome     string
	StatusClass string
	Hour        time.Time
}

func flushUsageEvents(events []usageEvent, flushID string) error {
	if len(events) == 0 {
		return nil
	}
	usageTotals := make(map[usageDimension]usageEvent)
	lastUsed := make(map[primitive.ObjectID]time.Time)
	for _, event := range events {
		key := usageDimension{AccountID: event.AccountID, AppID: event.AppID, KeyID: event.KeyID, OperationID: event.OperationID, Outcome: event.Outcome, StatusClass: event.StatusClass, Hour: event.Hour}
		total := usageTotals[key]
		total.AccountID, total.AppID, total.KeyID = event.AccountID, event.AppID, event.KeyID
		total.OperationID, total.Outcome, total.StatusClass, total.Hour = event.OperationID, event.Outcome, event.StatusClass, event.Hour
		total.Requests += event.Requests
		total.Units += event.Units
		total.HandlerErrors += event.HandlerErrors
		if event.RecordedAt.After(total.RecordedAt) {
			total.RecordedAt = event.RecordedAt
		}
		usageTotals[key] = total
		if event.LastUsedAt.After(lastUsed[event.KeyObjectID]) {
			lastUsed[event.KeyObjectID] = event.LastUsedAt
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	usageModels := make([]mongo.WriteModel, 0, len(usageTotals))
	for dimension, total := range usageTotals {
		fragmentID := usageFragmentID(flushID, dimension)
		filter := bson.M{"_id": fragmentID}
		update := bson.M{
			"$setOnInsert": bson.M{
				"_id": fragmentID, "account_id": dimension.AccountID, "app_id": dimension.AppID,
				"key_id": dimension.KeyID, "operation_id": dimension.OperationID, "outcome": dimension.Outcome, "status_class": dimension.StatusClass,
				"hour": dimension.Hour, "requests": total.Requests, "units": total.Units,
				"handler_errors": total.HandlerErrors, "recorded_at": total.RecordedAt,
				"expires_at": time.Now().UTC().Add(90 * 24 * time.Hour),
			},
		}
		usageModels = append(usageModels, mongo.NewUpdateOneModel().SetFilter(filter).SetUpdate(update).SetUpsert(true))
	}
	if _, err := database.GetCollection(usageCollection).BulkWrite(ctx, usageModels, options.BulkWrite().SetOrdered(false)); err != nil {
		return err
	}
	keyModels := make([]mongo.WriteModel, 0, len(lastUsed))
	for keyID, lastSeen := range lastUsed {
		keyModels = append(keyModels, mongo.NewUpdateOneModel().SetFilter(bson.M{"_id": keyID}).SetUpdate(bson.M{"$max": bson.M{"last_used_at": lastSeen}}))
	}
	if len(keyModels) > 0 {
		if _, err := database.GetCollection(keysCollection).BulkWrite(ctx, keyModels, options.BulkWrite().SetOrdered(false)); err != nil {
			return err
		}
	}
	if dropped := usageDropped.Swap(0); dropped > 0 {
		log.Warn().Uint64("dropped", dropped).Msg("Developer API usage events were dropped")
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
