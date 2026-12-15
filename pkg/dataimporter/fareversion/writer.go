package fareversion

import (
	"errors"
	"fmt"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const batchSize = 500

type Writer struct {
	source     *ctdf.DataSourceReference
	batches    map[string][]mongo.WriteModel
	insertOnly bool
	positions  map[string]map[string]int
	duplicates map[string]int
}

func NewWriter(source *ctdf.DataSourceReference) *Writer {
	return newWriter(source, false)
}

// NewInsertWriter writes a fresh fare version without the index lookup and
// replacement work performed by an upsert. It is intended for staging a new
// immutable fare version where duplicate identifiers should not occur.
func NewInsertWriter(source *ctdf.DataSourceReference) *Writer {
	return newWriter(source, true)
}

func newWriter(source *ctdf.DataSourceReference, insertOnly bool) *Writer {
	return &Writer{
		source:     source,
		batches:    make(map[string][]mongo.WriteModel),
		insertOnly: insertOnly,
		positions:  make(map[string]map[string]int),
		duplicates: make(map[string]int),
	}
}

func (w *Writer) Add(collection, identifier string, value any) error {
	if err := w.source.GetImportContext().Err(); err != nil {
		return err
	}
	versioned, ok := value.(interface{ GetFareRecord() ctdf.FareRecord })
	if !ok || w.source == nil {
		return fmt.Errorf("missing fare identity for %s", identifier)
	}
	r := versioned.GetFareRecord()
	if identifier == "" || r.PrimaryIdentifier != identifier || r.DatasetID == "" || r.FareVersionID == "" || r.DatasetID != w.source.DatasetID || r.FareVersionID != w.source.FareVersionID {
		return fmt.Errorf("invalid candidate identity for %s record %q", collection, identifier)
	}
	if w.insertOnly {
		// Unordered inserts can report duplicates in any order. Keep only the
		// final definition of each ID before submitting the batch.
		positions := w.positions[collection]
		if positions == nil {
			positions = make(map[string]int)
			w.positions[collection] = positions
		}
		model := mongo.NewInsertOneModel().SetDocument(value)
		if i, ok := positions[identifier]; ok {
			w.duplicates[collection]++
			w.batches[collection][i] = model
			return nil
		}
		positions[identifier] = len(w.batches[collection])
		w.batches[collection] = append(w.batches[collection], model)
	} else {
		filter := bson.M{"primaryidentifier": identifier, "datasetid": r.DatasetID, "fareversionid": r.FareVersionID}
		w.batches[collection] = append(w.batches[collection], mongo.NewReplaceOneModel().SetFilter(filter).SetReplacement(value).SetUpsert(true))
	}
	if len(w.batches[collection]) >= batchSize {
		return w.flush(collection)
	}
	return nil
}

// DuplicateCount reports repeated definitions in a fresh insert-only version
// after Flush, including duplicates across batches.
func (w *Writer) DuplicateCount(collection string) int { return w.duplicates[collection] }

func (w *Writer) Flush() error {
	for collection := range w.batches {
		if len(w.batches[collection]) > 0 {
			if err := w.flush(collection); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w *Writer) flush(collection string) error {
	ctx := w.source.GetImportContext()
	if err := EnsureImportLease(ctx, w.source); err != nil {
		return err
	}
	batch := w.batches[collection]
	fareCollection := database.GetCollection(collection)
	if w.insertOnly {
		// Inserts are much cheaper than replacement upserts for a fresh fare
		// version. If a feed repeats a record (for example modular NeTEx frames),
		// Mongo reports a duplicate key; retry only those documents as upserts so
		// the last definition still wins.
		_, err := fareCollection.BulkWrite(ctx, batch, options.BulkWrite().SetOrdered(false))
		if err != nil {
			retries, ok := duplicateInsertRetries(batch, err)
			if !ok {
				return fmt.Errorf("write %s fare batch: %w", collection, err)
			}
			w.duplicates[collection] += len(retries)
			if _, retryErr := fareCollection.BulkWrite(ctx, retries); retryErr != nil {
				return fmt.Errorf("write %s fare batch: %w", collection, retryErr)
			}
		}
	} else {
		// Mongo's ordered bulk default preserves sequential upserts for repeated IDs.
		if _, err := fareCollection.BulkWrite(ctx, batch); err != nil {
			return fmt.Errorf("write %s fare batch: %w", collection, err)
		}
	}
	clear(w.positions[collection])
	clear(batch)
	w.batches[collection] = batch[:0]
	return nil
}

// duplicateInsertRetries returns replacement writes for insert failures caused
// solely by identifiers that already exist. Any other write error is returned
// unchanged so the import fails rather than silently dropping data.
func duplicateInsertRetries(batch []mongo.WriteModel, err error) ([]mongo.WriteModel, bool) {
	var bulkErr mongo.BulkWriteException
	if !errors.As(err, &bulkErr) || bulkErr.WriteConcernError != nil || len(bulkErr.WriteErrors) == 0 {
		return nil, false
	}
	retries := make([]mongo.WriteModel, 0, len(bulkErr.WriteErrors))
	for _, writeErr := range bulkErr.WriteErrors {
		if writeErr.Code != 11000 {
			return nil, false
		}
		insert, ok := writeErr.Request.(*mongo.InsertOneModel)
		if !ok {
			return nil, false
		}
		record, ok := insert.Document.(interface{ GetFareRecord() ctdf.FareRecord })
		if !ok {
			return nil, false
		}
		value := record.GetFareRecord()
		filter := bson.M{
			"primaryidentifier": value.PrimaryIdentifier,
			"datasetid":         value.DatasetID,
			"fareversionid":     value.FareVersionID,
		}
		retries = append(retries, mongo.NewReplaceOneModel().SetFilter(filter).SetReplacement(insert.Document).SetUpsert(true))
	}
	return retries, len(retries) > 0
}
