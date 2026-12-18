package datasetversion

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// These markers survive failed writes. A graph scan must wait for a successful
// retry before using a potentially partially updated live collection.
type GraphInput string

const (
	GraphJourneys          GraphInput = "departuregraphjourneypending"
	GraphTransfers         GraphInput = "departuregraphtransferpending"
	GraphRetirementDataset            = "departure-graph-retirement"
	graphWriterCollection             = "departure_graph_writers"
)

// ResetJourneyWriter releases a lock left by a stopped publisher. The caller
// must ensure no other journey publisher is running.
func ResetJourneyWriter(ctx context.Context) error {
	_, err := database.GetCollection(graphWriterCollection).DeleteOne(ctx, bson.M{"_id": graphWriterKey("", GraphJourneys)})
	return err
}

// Transfer writers are fenced per dataset. The journey key is retained for
// removing locks left by older publishers.
func graphWriterKey(dataset string, input GraphInput) string {
	if input == GraphJourneys {
		return "journeys"
	}
	return "transfers:" + dataset
}

func releaseGraphWriter(ctx context.Context, dataset string, input GraphInput, token string) error {
	if input == GraphJourneys {
		return nil
	}
	_, err := database.GetCollection(graphWriterCollection).DeleteOne(ctx,
		bson.M{"_id": graphWriterKey(dataset, input), "token": token})
	return err
}

func BeginGraphChange(ctx context.Context, dataset string, input GraphInput) (string, error) {
	token := "active:" + primitive.NewObjectID().Hex()
	// Journey publishers run serially. Their dataset markers still quarantine
	// the graph while live journeys change.
	if input != GraphJourneys {
		update := mongo.Pipeline{{{Key: "$set", Value: bson.M{
			"token":   bson.M{"$ifNull": bson.A{"$token", token}},
			"dataset": bson.M{"$cond": bson.A{bson.M{"$eq": bson.A{bson.M{"$ifNull": bson.A{"$token", ""}}, ""}}, bson.M{"$literal": dataset}, "$dataset"}},
		}}}}
		result, err := database.GetCollection(graphWriterCollection).UpdateOne(ctx, bson.M{"_id": graphWriterKey(dataset, input)},
			update, options.Update().SetUpsert(true))
		if err != nil {
			return "", fmt.Errorf("mark %s for %s: %w", input, dataset, err)
		}
		if result.ModifiedCount != 1 && result.UpsertedCount != 1 {
			return "", fmt.Errorf("%s for %s is already active", input, dataset)
		}
	}
	_, err := database.GetCollection("dataset_versions").UpdateMany(ctx, bson.M{"dataset": dataset},
		bson.M{"$set": bson.M{string(input): token}, "$setOnInsert": bson.M{"_id": graphVersionID(dataset)}}, options.Update().SetUpsert(true))
	if err != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		return "", errors.Join(fmt.Errorf("mark %s for %s: %w", input, dataset, err), releaseGraphWriter(cleanup, dataset, input, token))
	}
	return token, nil
}

func graphVersionID(dataset string) string { return "departure-graph-version:" + dataset }

// CompleteGraphChange updates every version document for the dataset before
// releasing the exclusive writer. This also reconciles historical duplicates.
func CompleteGraphChange(ctx context.Context, dataset string, input GraphInput, token string, checkpoint bson.M) error {
	update := bson.M{"$unset": bson.M{string(input): ""}}
	for operator, fields := range checkpoint {
		update[operator] = fields
	}
	versions := database.GetCollection("dataset_versions")
	result, err := versions.UpdateMany(ctx, bson.M{"dataset": dataset}, update)
	if err != nil {
		return fmt.Errorf("complete %s for %s: %w", input, dataset, err)
	}
	if result.MatchedCount != 0 {
		return releaseGraphWriter(ctx, dataset, input, token)
	}
	return fmt.Errorf("concurrent %s update for %s; retry publication", input, dataset)
}

// FailGraphChange retains the quarantine while permitting a later retry.
func FailGraphChange(ctx context.Context, dataset string, input GraphInput, token string) error {
	_, err := database.GetCollection("dataset_versions").UpdateMany(ctx,
		bson.M{"dataset": dataset, string(input): token},
		bson.M{"$set": bson.M{string(input): "failed:" + token}})
	if err != nil {
		return err
	}
	return releaseGraphWriter(ctx, dataset, input, token)
}

// WithGraphChange brackets live writes with an exclusive publication marker.
func WithGraphChange(ctx context.Context, dataset string, input GraphInput, checkpoint bson.M, publish func() error) (err error) {
	token, err := BeginGraphChange(ctx, dataset, input)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if failErr := FailGraphChange(cleanup, dataset, input, token); failErr != nil {
				err = errors.Join(err, fmt.Errorf("mark failed %s: %w", input, failErr))
			}
		}
	}()
	if err = publish(); err != nil {
		return err
	}
	return CompleteGraphChange(ctx, dataset, input, token, checkpoint)
}

// RecoverGraphChanges is safe only after all journey and transfer publishers
// have stopped. Keep the inputs quarantined until their next successful retry.
func RecoverGraphChanges(ctx context.Context, db *mongo.Database) error {
	for _, input := range []GraphInput{GraphJourneys, GraphTransfers} {
		if _, err := db.Collection("dataset_versions").UpdateMany(ctx,
			bson.M{string(input): bson.M{"$regex": "^active:"}},
			bson.M{"$set": bson.M{string(input): "failed:recovered"}}); err != nil {
			return fmt.Errorf("recover %s: %w", input, err)
		}
	}
	if _, err := db.Collection(graphWriterCollection).DeleteMany(ctx, bson.M{}); err != nil {
		return fmt.Errorf("release recovered graph writers: %w", err)
	}
	return nil
}

// AdvanceDirectTransfers invalidates topology after direct GTFS writes or
// retirement, independently of the generated transfer checkpoint.
func AdvanceDirectTransfers(ctx context.Context) error {
	_, err := database.GetCollection("dataset_versions").UpdateMany(ctx, bson.M{"dataset": StopTransfersDataset},
		bson.M{"$inc": bson.M{"departuregraphdirecttransfers": int64(1)},
			"$setOnInsert": bson.M{"_id": graphVersionID(StopTransfersDataset)}}, options.Update().SetUpsert(true))
	return err
}
