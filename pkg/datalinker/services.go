package datalinker

import (
	"context"
	"fmt"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func enrichStagedServices(ctx context.Context, collection *mongo.Collection) error {
	rules := datasets.NewServiceOverrides(datasets.LoadDataSources())
	// Walk the immutable _id index while updating the staged service fields.
	cursor, err := collection.Find(ctx, bson.D{}, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}))
	if err != nil {
		return fmt.Errorf("read services for enrichment: %w", err)
	}
	defer cursor.Close(ctx)

	updates := database.NewCollectionBatch(ctx, collection, 500, 8<<20)
	for cursor.Next(ctx) {
		var staged struct {
			ID           any `bson:"_id"`
			ctdf.Service `bson:",inline"`
		}
		if err := cursor.Decode(&staged); err != nil {
			return fmt.Errorf("decode service for enrichment: %w", err)
		}
		service := &staged.Service
		if !rules.Apply(service) {
			continue
		}
		fields := bson.M{
			"servicename":          service.ServiceName,
			"description":          service.Description,
			"website":              service.Website,
			"routes":               service.Routes,
			"brandcolour":          service.BrandColour,
			"secondarybrandcolour": service.SecondaryBrandColour,
			"brandicon":            service.BrandIcon,
			"branddisplaymode":     service.BrandDisplayMode,
		}
		if service.PublisherServiceName != nil {
			fields["publisherservicename"] = *service.PublisherServiceName
		}
		payload, err := bson.Marshal(bson.M{"$set": fields})
		if err != nil {
			return fmt.Errorf("encode enriched service: %w", err)
		}
		model := mongo.NewUpdateOneModel().SetFilter(bson.D{{Key: "_id", Value: staged.ID}}).SetUpdate(payload)
		if err := updates.Add(model, len(payload)); err != nil {
			return fmt.Errorf("write enriched services: %w", err)
		}
	}
	if err := cursor.Err(); err != nil {
		return fmt.Errorf("scan services for enrichment: %w", err)
	}
	if err := updates.Flush(); err != nil {
		return fmt.Errorf("write enriched services: %w", err)
	}
	return nil
}
