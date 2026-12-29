package datalinker

import (
	"context"

	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// Apply only supplied fields after other stop sources have been merged.
// Resolve exact raw identifiers through the same ownership map as the linker.
// No upsert: an assessment cannot create a stop or claim a platform's parent.
func applyStopAccessibility(ctx context.Context, stage *mongo.Collection, owners map[string]string) error {
	assessments := stage.Database().Collection(database.StopAccessibilityCollectionName)
	// Stable source/stop order, including when several ATCO stops were linked.
	cursor, err := assessments.Find(ctx, bson.M{}, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}))
	if err != nil {
		return err
	}
	defer cursor.Close(ctx)
	writes := database.NewCollectionBatch(ctx, stage, 1000, 8<<20)
	for cursor.Next(ctx) {
		var row struct {
			StopRef       string
			Accessibility bson.Raw
		}
		if err := cursor.Decode(&row); err != nil {
			return err
		}
		id := row.StopRef
		if owner := owners[id]; owner != "" {
			id = owner
		}
		update := mongo.Pipeline{bson.D{{Key: "$set", Value: bson.M{
			"accessibility": bson.M{"$mergeObjects": bson.A{"$accessibility", bson.M{"$literal": row.Accessibility}}},
		}}}}
		model := mongo.NewUpdateOneModel().SetFilter(bson.M{"primaryidentifier": id}).SetUpdate(update)
		if err := writes.Add(model, len(row.Accessibility)+len(id)+128); err != nil {
			return err
		}
	}
	if err := cursor.Err(); err != nil {
		return err
	}
	return writes.Flush()
}
