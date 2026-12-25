package datalinker

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/datasetversion"
	"github.com/travigo/travigo/pkg/journeytracks"
	"github.com/travigo/travigo/pkg/stopservices"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"golang.org/x/sync/errgroup"
)

type PlainCopyConfig struct {
	SkipStaging bool
}

const sourceWriteFinishTimeout = 10 * time.Second

type PlainCopyLinker struct {
	objectName string
}

func NewPlainCopyLinker(objectName string) PlainCopyLinker {
	return PlainCopyLinker{objectName: objectName}
}

func (l PlainCopyLinker) collectionNames() (string, string, string) {
	liveCollectionName := fmt.Sprintf("%ss", l.objectName)
	return liveCollectionName, liveCollectionName + "_raw", liveCollectionName + "_staging"
}

func (l PlainCopyLinker) Run(config PlainCopyConfig) error {
	liveCollectionName, rawCollectionName, stagingCollectionName := l.collectionNames()

	ctx := context.Background()
	journeys := l.objectName == "journey"
	if journeys {
		if err := database.EnsureJourneyCollection(ctx, liveCollectionName); err != nil {
			return err
		}
		if err := resetJourneyPublisher(ctx, config.SkipStaging); err != nil {
			return fmt.Errorf("reset previous journey publication: %w", err)
		}
	}
	linkerDataset := datasetversion.LinkerDataset(l.objectName)
	publicationStarted := time.Now()
	if config.SkipStaging {
		if err := publishUpdatedDatasets(ctx, rawCollectionName, liveCollectionName, linkerDataset, 2); err != nil {
			return err
		}
	} else {
		stageAndPublish := func() error {
			dropCollection(stagingCollectionName)
			defer dropCollection(stagingCollectionName)
			if journeys {
				if err := database.EnsureJourneyCollection(ctx, stagingCollectionName); err != nil {
					return err
				}
			}
			if err := copyCollection(rawCollectionName, stagingCollectionName); err != nil {
				return err
			}
			publish := func() error {
				if err := copyCollection(stagingCollectionName, liveCollectionName); err != nil {
					return err
				}
				if !journeys {
					return nil
				}
				return database.EnsureJourneyCollection(ctx, liveCollectionName)
			}
			if journeys {
				return runJourneySourceWrite(ctx, publish)
			}
			return publish()
		}
		if journeys {
			err := datasetversion.WithGraphChange(ctx, linkerDataset, datasetversion.GraphJourneys, nil, func() error {
				if err := stageAndPublish(); err != nil {
					return err
				}
				if err := datasetversion.Upsert(ctx, ctdf.DatasetVersion{Dataset: linkerDataset, LastModified: time.Now()}); err != nil {
					return err
				}
				// A complete replacement also repairs interrupted scoped publications.
				_, err := database.GetCollection("dataset_versions").UpdateMany(ctx, bson.M{
					"dataset":                            bson.M{"$nin": bson.A{linkerDataset, datasetversion.GraphRetirementDataset}},
					string(datasetversion.GraphJourneys): bson.M{"$exists": true},
				}, bson.M{"$unset": bson.M{string(datasetversion.GraphJourneys): ""}})
				return err
			})
			if err != nil {
				return err
			}
			return journeytracks.CleanupPublishedGTFS(ctx, publicationStarted)
		}
		if err := stageAndPublish(); err != nil {
			return err
		}
	}

	if err := datasetversion.Upsert(ctx, ctdf.DatasetVersion{
		Dataset:      linkerDataset,
		LastModified: time.Now(),
	}); err != nil {
		return err
	}
	if journeys {
		return journeytracks.CleanupPublishedGTFS(ctx, publicationStarted)
	}
	return nil
}

// Journey publisher jobs run serially. Clear markers left by a stopped job so
// this publication can retry its affected datasets.
func resetJourneyPublisher(ctx context.Context, incremental bool) error {
	db := database.Instance.Database
	writes, err := stopservices.ReadJourneyWriteRevisions(ctx, db)
	if err != nil {
		return err
	}
	if incremental {
		err = db.Collection("dataset_versions").FindOne(ctx, bson.M{
			"dataset": datasetversion.LinkerDataset("journey"), string(datasetversion.GraphJourneys): bson.M{"$type": "string", "$ne": ""},
		}).Err()
		if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
			return err
		}
		if writes.FullActive || err == nil {
			return errors.New("an interrupted full journey publication requires a full journey republish")
		}
		for _, dataset := range writes.ActiveDatasets {
			// Incremental publication requires at least one source timestamp.
			result, err := db.Collection("dataset_versions").UpdateMany(ctx, bson.M{
				"dataset": dataset,
				"$or": bson.A{
					bson.M{"lastmodified": bson.M{"$gt": time.Time{}}},
					bson.M{"rawjourneysmodified": bson.M{"$gt": time.Time{}}},
				},
			},
				bson.M{"$set": bson.M{string(datasetversion.GraphJourneys): "failed:recovered"}})
			if err != nil {
				return err
			}
			if result.MatchedCount == 0 {
				return fmt.Errorf("journey dataset %q has no timestamped version; a full journey republish is required", dataset)
			}
		}
	} else if writes.Active {
		// Keep the graph blocked while a full copy repairs interrupted writes.
		_, err := db.Collection("dataset_versions").UpdateOne(ctx, bson.M{"dataset": datasetversion.LinkerDataset("journey")},
			bson.M{"$set": bson.M{string(datasetversion.GraphJourneys): "failed:recovered"}}, options.Update().SetUpsert(true))
		if err != nil {
			return err
		}
	}
	if writes.Active {
		if err := stopservices.RecoverSourceWriters(ctx, db); err != nil {
			return err
		}
	}
	return datasetversion.ResetJourneyWriter(ctx)
}

// runJourneySourceWrite brackets changes to the published journey collection
// with a durable marker consumed by the stop-services builder. It is cheap on
// the publisher path and lets builders detect overlapping source changes
// without holding a lock through their full aggregation.
func runJourneySourceWrite(ctx context.Context, publish func() error, datasetIDs ...string) error {
	if database.Instance == nil || database.Instance.Database == nil {
		return errors.New("begin stop-services source write: database is not connected")
	}

	finish, err := stopservices.BeginSourceWrite(ctx, database.Instance.Database, datasetIDs...)
	if err != nil {
		return fmt.Errorf("begin stop-services source write: %w", err)
	}

	publishErr := publish()
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sourceWriteFinishTimeout)
	defer cancel()
	finishErr := finish(finishCtx)
	if publishErr != nil && finishErr != nil {
		return errors.Join(publishErr, fmt.Errorf("finish stop-services source write: %w", finishErr))
	}
	if publishErr != nil {
		return publishErr
	}
	if finishErr != nil {
		return fmt.Errorf("finish stop-services source write: %w", finishErr)
	}
	return nil
}

func publishUpdatedDatasets(ctx context.Context, rawCollectionName, liveCollectionName, linkerDataset string, workers int) error {
	versions := database.GetCollection("dataset_versions")
	pending, err := pendingJourneyDatasets(ctx, versions, linkerDataset)
	if err != nil {
		return err
	}

	rawCollection := database.GetCollection(rawCollectionName)
	liveCollection := database.GetCollection(liveCollectionName)
	log.Info().Int("datasets", len(pending)).Msg("Publishing changed journey datasets without staging")
	// Each dataset occurs once and owns its graph marker, source revision and
	// cleanup filter. Stop scheduling on failure, but let in-flight merges finish
	// with the original context so their checkpoints remain usable on retry.
	group, work := errgroup.WithContext(ctx)
	group.SetLimit(workers)
	for _, version := range pending {
		if work.Err() != nil {
			break
		}
		group.Go(func() error {
			if work.Err() != nil {
				return work.Err()
			}
			started := time.Now()
			log.Info().Str("dataset", version.Dataset).Time("version", version.LastModified).Msg("Publishing journey dataset")
			var deleted int64
			err := datasetversion.WithGraphChange(ctx, version.Dataset, datasetversion.GraphJourneys, bson.M{
				"$max": bson.M{"publishedjourneysversion": version.LastModified},
			}, func() error {
				var err error
				deleted, err = publishJourneyDataset(ctx, rawCollection, liveCollection, version.Dataset)
				return err
			})
			if err != nil {
				return fmt.Errorf("publish journey dataset %s: %w", version.Dataset, err)
			}
			log.Info().Str("dataset", version.Dataset).Int64("deleted", deleted).Dur("duration", time.Since(started)).Msg("Published journey dataset")
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return err
	}
	return ctx.Err()
}

func pendingJourneyDatasets(ctx context.Context, versions *mongo.Collection, linkerDataset string) ([]ctdf.DatasetVersion, error) {
	cursor, err := versions.Find(ctx, bson.M{"dataset": bson.M{"$nin": []string{"", linkerDataset, datasetversion.GraphRetirementDataset}}},
		options.Find().SetProjection(bson.M{
			"dataset": 1, "lastmodified": 1, "rawjourneysmodified": 1, "publishedjourneysversion": 1,
			"departuregraphjourneypending": 1,
		}),
	)
	if err != nil {
		return nil, fmt.Errorf("find journey dataset versions: %w", err)
	}
	defer cursor.Close(ctx)

	pendingByDataset := map[string]ctdf.DatasetVersion{}
	latestByDataset := map[string]ctdf.DatasetVersion{}
	markedDatasets := map[string]bool{}
	for cursor.Next(ctx) {
		var row struct {
			ctdf.DatasetVersion `bson:",inline"`
			GraphPending        string `bson:"departuregraphjourneypending"`
		}
		if err := cursor.Decode(&row); err != nil {
			return nil, fmt.Errorf("decode journey dataset version: %w", err)
		}
		version := row.DatasetVersion
		if version.RawJourneysModified.After(version.LastModified) {
			version.LastModified = version.RawJourneysModified
		}
		if version.Dataset == "" {
			continue
		}
		if row.GraphPending != "" {
			markedDatasets[version.Dataset] = true
		}
		if version.LastModified.IsZero() {
			continue
		}
		if version.LastModified.After(latestByDataset[version.Dataset].LastModified) {
			latestByDataset[version.Dataset] = version
		}
		if row.GraphPending == "" && !version.LastModified.After(version.PublishedJourneysVersion) {
			continue
		}
		if version.LastModified.After(pendingByDataset[version.Dataset].LastModified) {
			pendingByDataset[version.Dataset] = version
		}
	}
	if err := cursor.Err(); err != nil {
		return nil, fmt.Errorf("iterate journey dataset versions: %w", err)
	}
	for dataset := range markedDatasets {
		version, ok := latestByDataset[dataset]
		if !ok {
			return nil, fmt.Errorf("journey dataset %q has a pending publication without a timestamp; a full journey republish is required", dataset)
		}
		pendingByDataset[dataset] = version
	}

	pending := make([]ctdf.DatasetVersion, 0, len(pendingByDataset))
	for _, version := range pendingByDataset {
		pending = append(pending, version)
	}
	sort.Slice(pending, func(i, j int) bool { return pending[i].Dataset < pending[j].Dataset })
	return pending, nil
}

func publishJourneyDataset(ctx context.Context, rawCollection, liveCollection *mongo.Collection, datasetID string) (int64, error) {
	var deleted int64
	err := runJourneySourceWrite(ctx, func() error {
		datasetFilter := bson.M{"datasource.datasetid": datasetID}
		currentTimestamps, err := currentDatasetTimestamps(ctx, rawCollection, datasetFilter)
		if err != nil {
			return err
		}

		cursor, err := rawCollection.Aggregate(ctx, incrementalMergePipeline(datasetFilter, liveCollection.Name()))
		if err != nil {
			return fmt.Errorf("merge journeys: %w", err)
		}
		if err := cursor.Close(ctx); err != nil {
			return fmt.Errorf("close journey publisher cursor: %w", err)
		}
		if err := cursor.Err(); err != nil {
			return fmt.Errorf("merge journeys: %w", err)
		}

		result, err := liveCollection.DeleteMany(ctx, staleDatasetRecordsFilter(datasetID, currentTimestamps))
		if err != nil {
			return fmt.Errorf("delete stale journeys: %w", err)
		}
		deleted = result.DeletedCount
		return nil
	}, datasetID)
	return deleted, err
}

func currentDatasetTimestamps(ctx context.Context, rawCollection *mongo.Collection, datasetFilter bson.M) ([]string, error) {
	values, err := rawCollection.Distinct(ctx, "datasource.timestamp", datasetFilter)
	if err != nil {
		return nil, fmt.Errorf("load current raw dataset timestamps: %w", err)
	}
	timestamps := make([]string, 0, len(values))
	for _, value := range values {
		timestamp, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("invalid raw dataset timestamp type %T", value)
		}
		timestamps = append(timestamps, timestamp)
	}
	return timestamps, nil
}

func staleDatasetRecordsFilter(datasetID string, currentTimestamps []string) bson.M {
	filter := bson.M{"datasource.datasetid": datasetID}
	if len(currentTimestamps) > 0 {
		filter["datasource.timestamp"] = bson.M{"$nin": currentTimestamps}
	}
	return filter
}

func incrementalMergePipeline(datasetFilter bson.M, liveCollectionName string) mongo.Pipeline {
	return mongo.Pipeline{
		bson.D{{Key: "$match", Value: datasetFilter}},
		bson.D{{Key: "$merge", Value: bson.D{
			{Key: "into", Value: liveCollectionName},
			{Key: "on", Value: "_id"},
			{Key: "whenMatched", Value: "replace"},
			{Key: "whenNotMatched", Value: "insert"},
		}}},
	}
}
