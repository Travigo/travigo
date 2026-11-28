package fareversion

import (
	"fmt"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

const batchSize = 500

type Writer struct {
	source  *ctdf.DataSourceReference
	batches map[string][]mongo.WriteModel
}

func NewWriter(source *ctdf.DataSourceReference) *Writer {
	return &Writer{source: source, batches: make(map[string][]mongo.WriteModel)}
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
	filter := bson.M{"primaryidentifier": identifier, "datasetid": r.DatasetID, "fareversionid": r.FareVersionID}
	w.batches[collection] = append(w.batches[collection], mongo.NewReplaceOneModel().SetFilter(filter).SetReplacement(value).SetUpsert(true))
	if len(w.batches[collection]) >= batchSize {
		return w.flush(collection)
	}
	return nil
}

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
	// Mongo's ordered bulk default preserves sequential upserts for repeated IDs.
	if _, err := database.GetCollection(collection).BulkWrite(ctx, batch); err != nil {
		return fmt.Errorf("write %s fare batch: %w", collection, err)
	}
	clear(batch)
	w.batches[collection] = batch[:0]
	return nil
}
