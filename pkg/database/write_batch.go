package database

import (
	"context"

	"go.mongodb.org/mongo-driver/mongo"
)

// WriteBatch bounds pending BSON payloads independently of document count.
// The writer must consume models synchronously. Stop on the first error.
type WriteBatch struct {
	models                    []mongo.WriteModel
	bytes, maxItems, maxBytes int
	write                     func([]mongo.WriteModel) error
}

func NewWriteBatch(maxItems, maxBytes int, write func([]mongo.WriteModel) error) *WriteBatch {
	return &WriteBatch{maxItems: maxItems, maxBytes: maxBytes, write: write}
}

func NewCollectionBatch(ctx context.Context, collection *mongo.Collection, maxItems, maxBytes int) *WriteBatch {
	return NewWriteBatch(maxItems, maxBytes, func(models []mongo.WriteModel) error {
		_, err := collection.BulkWrite(ctx, models)
		return err
	})
}

// Add sends a single document larger than the budget on its own. MongoDB
// enforces its separate document limit. Driver buffers are outside this budget.
func (b *WriteBatch) Add(model mongo.WriteModel, payloadBytes int) error {
	if b.bytes+payloadBytes > b.maxBytes {
		if err := b.Flush(); err != nil {
			return err
		}
	}
	b.models = append(b.models, model)
	b.bytes += payloadBytes
	if len(b.models) >= b.maxItems || b.bytes >= b.maxBytes {
		return b.Flush()
	}
	return nil
}

func (b *WriteBatch) Flush() error {
	if len(b.models) == 0 {
		return nil
	}
	err := b.write(b.models)
	clear(b.models)
	b.models = b.models[:0]
	b.bytes = 0
	return err
}
