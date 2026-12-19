package manager

import (
	"context"
	"fmt"
	"strings"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// The activation lease remains held throughout this comparison and publication.
// A feed no longer listed in the complete published manifest can be retired.
// A listed feed that failed to refresh must not silently remove existing fares.
func checkFareFeedCoverage(ctx context.Context, dataset string, report *datasets.DataImportReport) error {
	var head ctdf.FareVersionHead
	err := database.GetCollection("fare_versions").FindOne(ctx, bson.M{"datasetid": dataset}).Decode(&head)
	if err == mongo.ErrNoDocuments {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read previous fare version: %w", err)
	}
	if head.ActiveVersionID == "" {
		return nil
	}
	var previous datasets.DataImportReport
	err = database.GetCollection("dataset_import_reports").FindOne(ctx, bson.M{"datasetidentifier": dataset, "farecandidateversion": head.ActiveVersionID}).Decode(&previous)
	if err != nil && err != mongo.ErrNoDocuments {
		return fmt.Errorf("read fare feed coverage: %w", err)
	}
	if err == mongo.ErrNoDocuments {
		// Pre-manifest versions and expired reports can be recovered from the
		// smaller product collection without reading every OD rule.
		cursor, err := database.GetCollection("fare_products").Find(ctx, bson.M{"datasetid": dataset, "fareversionid": head.ActiveVersionID}, options.Find().SetProjection(bson.M{"sourceidentifier": 1}))
		if err != nil {
			return err
		}
		defer cursor.Close(ctx)
		seen := map[string]bool{}
		for cursor.Next(ctx) {
			var record ctdf.FareRecord
			if err := cursor.Decode(&record); err != nil {
				return err
			}
			namespace, _, ok := strings.Cut(record.SourceIdentifier, ":")
			if !ok || !strings.HasPrefix(namespace, "bods-feed-") {
				return fmt.Errorf("cannot determine active fare feed for dataset %s", dataset)
			}
			id := strings.TrimPrefix(namespace, "bods-feed-")
			if !seen[id] {
				seen[id] = true
				previous.FareFeedsSucceeded = append(previous.FareFeedsSucceeded, id)
			}
		}
		if err := cursor.Err(); err != nil {
			return err
		}
	}
	compareFareFeedCoverage(previous.FareFeedsSucceeded, report)
	return nil
}

func compareFareFeedCoverage(previous []string, report *datasets.DataImportReport) {
	listed, success := map[string]bool{}, map[string]bool{}
	for _, id := range report.FareFeedsExpected {
		listed[id] = true
	}
	for _, id := range report.FareFeedsSucceeded {
		success[id] = true
	}
	for _, id := range previous {
		if !listed[id] {
			report.FareFeedsWithdrawn = append(report.FareFeedsWithdrawn, id)
		} else if !success[id] {
			report.FarePublicationBlocked = true
		}
	}
}
