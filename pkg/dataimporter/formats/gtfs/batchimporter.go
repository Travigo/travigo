package gtfs

import (
	"context"
	"fmt"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/mongo"
)

const defaultBatchItems = 5000

func (b *DatabaseBatchProcessingQueue) flush(collection *mongo.Collection, batch []mongo.WriteModel) {
	started := time.Now()
	_, b.err = collection.BulkWrite(context.Background(), batch)
	log.Info().Str("collection", b.Collection).Int("operations", len(batch)).Dur("duration", time.Since(started)).Err(b.err).Msg("GTFS bulk write")
}

func NewDatabaseBatchProcessingQueue(collection string, batchSize int) DatabaseBatchProcessingQueue {
	if batchSize <= 0 {
		batchSize = defaultBatchItems
	}
	return DatabaseBatchProcessingQueue{
		Collection: collection,
		BatchSize:  batchSize,
		items:      make(chan mongo.WriteModel, batchSize),
		done:       make(chan struct{}),
	}
}

type DatabaseBatchProcessingQueue struct {
	Collection string
	BatchSize  int

	items chan mongo.WriteModel
	done  chan struct{}
	err   error
}

func (b *DatabaseBatchProcessingQueue) Add(item mongo.WriteModel) {
	b.items <- item
}

func (b *DatabaseBatchProcessingQueue) Process() {
	go func(b *DatabaseBatchProcessingQueue) {
		defer close(b.done)
		collection := database.GetCollection(b.Collection)
		batchItems := make([]mongo.WriteModel, 0, b.BatchSize)
		for item := range b.items {
			// Drain the producer before reporting the first failure.
			if b.err != nil {
				continue
			}
			batchItems = append(batchItems, item)
			if len(batchItems) >= b.BatchSize {
				b.flush(collection, batchItems)
				batchItems = make([]mongo.WriteModel, 0, b.BatchSize)
			}
		}
		if len(batchItems) > 0 {
			b.flush(collection, batchItems)
		}
	}(b)
}

func (b *DatabaseBatchProcessingQueue) Wait() error {
	close(b.items)
	<-b.done
	if b.err != nil {
		return fmt.Errorf("write %s: %w", b.Collection, b.err)
	}
	return nil
}
