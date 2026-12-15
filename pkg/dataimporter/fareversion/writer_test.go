package fareversion

import (
	"context"
	"testing"

	"github.com/travigo/travigo/pkg/ctdf"
	"go.mongodb.org/mongo-driver/mongo"
)

func testWriterSource() *ctdf.DataSourceReference {
	return &ctdf.DataSourceReference{
		DatasetID:     "dataset",
		FareVersionID: "version",
		ImportContext: context.Background(),
	}
}

func testFareOffer(identifier string) ctdf.FareOffer {
	return ctdf.FareOffer{
		FareRecord: ctdf.FareRecord{
			PrimaryIdentifier: identifier,
			DatasetID:         "dataset",
			FareVersionID:     "version",
		},
	}
}

func TestInsertWriterQueuesInsertModels(t *testing.T) {
	writer := NewInsertWriter(testWriterSource())
	offer := testFareOffer("offer-1")
	if err := writer.Add("fare_offers", offer.PrimaryIdentifier, offer); err != nil {
		t.Fatal(err)
	}
	batch := writer.batches["fare_offers"]
	if len(batch) != 1 {
		t.Fatalf("batch length = %d, want 1", len(batch))
	}
	insert, ok := batch[0].(*mongo.InsertOneModel)
	if !ok {
		t.Fatalf("model type = %T, want *mongo.InsertOneModel", batch[0])
	}
	added, ok := insert.Document.(ctdf.FareOffer)
	if !ok || added.PrimaryIdentifier != offer.PrimaryIdentifier {
		t.Fatalf("document = %#v, want the added offer", insert.Document)
	}
}

func TestUpsertWriterKeepsReplacementModels(t *testing.T) {
	writer := NewWriter(testWriterSource())
	offer := testFareOffer("offer-1")
	if err := writer.Add("fare_offers", offer.PrimaryIdentifier, offer); err != nil {
		t.Fatal(err)
	}
	batch := writer.batches["fare_offers"]
	if len(batch) != 1 {
		t.Fatalf("batch length = %d, want 1", len(batch))
	}
	if _, ok := batch[0].(*mongo.ReplaceOneModel); !ok {
		t.Fatalf("model type = %T, want *mongo.ReplaceOneModel", batch[0])
	}
}

func TestDuplicateInsertRetriesOnlyDuplicateKeys(t *testing.T) {
	offer := testFareOffer("offer-1")
	insert := mongo.NewInsertOneModel().SetDocument(offer)
	batch := []mongo.WriteModel{insert}
	duplicate := mongo.BulkWriteException{WriteErrors: []mongo.BulkWriteError{{
		WriteError: mongo.WriteError{Code: 11000, Message: "duplicate key"},
		Request:    insert,
	}}}
	retries, ok := duplicateInsertRetries(batch, duplicate)
	if !ok || len(retries) != 1 {
		t.Fatalf("duplicate retries = %d, ok = %t; want one retry", len(retries), ok)
	}
	replace, ok := retries[0].(*mongo.ReplaceOneModel)
	if !ok {
		t.Fatalf("retry model type = %T, want *mongo.ReplaceOneModel", retries[0])
	}
	replacement, ok := replace.Replacement.(ctdf.FareOffer)
	if !ok || replacement.PrimaryIdentifier != offer.PrimaryIdentifier {
		t.Fatalf("retry replacement = %#v, want the inserted offer", replace.Replacement)
	}

	other := mongo.BulkWriteException{WriteErrors: []mongo.BulkWriteError{{
		WriteError: mongo.WriteError{Code: 121, Message: "validation failure"},
		Request:    insert,
	}}}
	if _, ok := duplicateInsertRetries(batch, other); ok {
		t.Fatal("non-duplicate bulk write errors must not be retried as upserts")
	}
}

func TestInsertWriterKeepsLastDefinition(t *testing.T) {
	w := NewInsertWriter(testWriterSource())
	for _, ref := range []string{"first", "last"} {
		offer := testFareOffer("same")
		offer.ProductRef = ref
		if err := w.Add("fare_offers", "same", offer); err != nil {
			t.Fatal(err)
		}
	}
	batch := w.batches["fare_offers"]
	if len(batch) != 1 || batch[0].(*mongo.InsertOneModel).Document.(ctdf.FareOffer).ProductRef != "last" {
		t.Fatalf("bad batch %v", batch)
	}
}
