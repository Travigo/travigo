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

type queuedWrite struct {
	model mongo.WriteModel
	size  int
}

func (b *DatabaseBatchProcessingQueue) flush(collection *mongo.Collection, batch []mongo.WriteModel) error {
	started := time.Now()
	_, err := collection.BulkWrite(context.Background(), batch)
	log.Info().Str("collection", b.Collection).Int("operations", len(batch)).Dur("duration", time.Since(started)).Err(err).Msg("GTFS bulk write")
	return err
}

func NewDatabaseBatchProcessingQueue(collection string, batchSize int) DatabaseBatchProcessingQueue {
	if batchSize <= 0 {
		batchSize = defaultBatchItems
	}
	return DatabaseBatchProcessingQueue{
		Collection: collection,
		BatchSize:  batchSize,
		items:      make(chan queuedWrite),
		done:       make(chan struct{}),
	}
}

type DatabaseBatchProcessingQueue struct {
	Collection string
	BatchSize  int

	items chan queuedWrite
	done  chan struct{}
	err   error
}

func (b *DatabaseBatchProcessingQueue) Add(item mongo.WriteModel, size int) {
	b.items <- queuedWrite{item, size}
}

func (b *DatabaseBatchProcessingQueue) Process() {
	go func(b *DatabaseBatchProcessingQueue) {
		defer close(b.done)
		collection := database.GetCollection(b.Collection)
		// Backpressure on the unbuffered channel prevents a second queue
		// of arbitrary-sized documents accumulating during a write.
		batch := database.NewWriteBatch(b.BatchSize, 8<<20, func(models []mongo.WriteModel) error { return b.flush(collection, models) })
		for item := range b.items {
			// Drain the producer after a failure so Wait always completes.
			if b.err == nil {
				b.err = batch.Add(item.model, item.size)
			}
		}
		if b.err == nil {
			b.err = batch.Flush()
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
