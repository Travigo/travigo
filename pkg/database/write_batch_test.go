package database

import (
	"errors"
	"reflect"
	"testing"

	"go.mongodb.org/mongo-driver/mongo"
)

func TestWriteBatchBoundsAndOrder(t *testing.T) {
	var got [][]int
	batch := NewWriteBatch(3, 10, func(models []mongo.WriteModel) error {
		var ids []int
		for _, model := range models {
			ids = append(ids, model.(*mongo.InsertOneModel).Document.(int))
		}
		got = append(got, ids)
		return nil
	})
	for id, size := range []int{1, 2, 3, 7, 4, 6, 11, 1} {
		if err := batch.Add(mongo.NewInsertOneModel().SetDocument(id), size); err != nil {
			t.Fatal(err)
		}
	}
	if err := batch.Flush(); err != nil {
		t.Fatal(err)
	}
	if want := [][]int{{0, 1, 2}, {3}, {4, 5}, {6}, {7}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("wrote %v, want %v", got, want)
	}
	for _, ref := range batch.models[:cap(batch.models)] {
		if ref != nil {
			t.Fatal("flushed batch retained a model")
		}
	}
}

func TestWriteBatchStopsBeforeOverflowAfterFailure(t *testing.T) {
	failure := errors.New("failed")
	calls := 0
	batch := NewWriteBatch(10, 10, func(models []mongo.WriteModel) error { calls++; return failure })
	if err := batch.Add(mongo.NewInsertOneModel(), 6); err != nil {
		t.Fatal(err)
	}
	if err := batch.Add(mongo.NewInsertOneModel(), 5); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	if err := batch.Flush(); err != nil || calls != 1 {
		t.Fatalf("flushed after error: calls=%d err=%v", calls, err)
	}
}
