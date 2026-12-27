package datalinker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataimporter/insertrecords"
	"github.com/travigo/travigo/pkg/datasetversion"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"

	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/redis_client"
	"github.com/travigo/travigo/pkg/stopservices"
	"github.com/urfave/cli/v2"

	"github.com/rs/zerolog/log"

	_ "time/tzdata"
)

func RegisterCLI() *cli.Command {
	return &cli.Command{
		Name:  "data-linker",
		Usage: "Link & merge data objects that reference the same thing",
		Subcommands: []*cli.Command{
			{
				Name:  "remove-retired-datasets",
				Usage: "Remove imported data for dataset IDs absent from the datasource registry",
				Action: func(c *cli.Context) error {
					if err := database.Connect(); err != nil {
						return err
					}
					return removeRetiredDatasets(c.Context)
				},
			},
			{
				Name:  "stop-services",
				Usage: "Build the materialized stop-services collection",
				Subcommands: []*cli.Command{
					{
						Name:  "build",
						Usage: "Build the complete static stop-services view, or one dataset",
						Flags: []cli.Flag{
							&cli.StringFlag{Name: "dataset", Usage: "Build only this dataset's contribution"},
							&cli.IntFlag{Name: "batch-size", Value: stopservices.DefaultBatchSize, Usage: "Maximum stop-service rows buffered per Mongo bulk write"},
							&cli.DurationFlag{Name: "timeout", Value: 90 * time.Minute, Usage: "Maximum build duration"},
						},
						Action: func(c *cli.Context) error {
							return runStopServicesCommand(c, func(ctx context.Context, db *mongo.Database) error {
								buildOptions := stopservices.BuildOptions{BatchSize: c.Int("batch-size")}
								if datasetID := c.String("dataset"); datasetID != "" {
									return stopservices.BuildDatasetWithOptions(ctx, db, datasetID, buildOptions)
								}
								return stopservices.BuildWithOptions(ctx, db, buildOptions)
							})
						},
					},
					{
						Name:  "pending",
						Usage: "Build the initial view if needed, then refresh dirty datasets",
						Flags: []cli.Flag{
							&cli.DurationFlag{Name: "timeout", Value: 90 * time.Minute, Usage: "Maximum refresh duration"},
						},
						Action: func(c *cli.Context) error {
							return runStopServicesCommand(c, func(ctx context.Context, db *mongo.Database) error {
								built, err := stopservices.BuildPending(ctx, db)
								if err != nil {
									return err
								}
								log.Info().Int("datasets", built).Msg("Built or refreshed stop-services datasets")
								return nil
							})
						},
					},
					{
						Name:  "recover-writers",
						Usage: "Recover source and graph markers left by stopped publishers",
						Flags: []cli.Flag{
							&cli.BoolFlag{Name: "confirm-no-publishers", Required: true, Usage: "Confirm all journey and transfer publishers and importers have stopped"},
							&cli.DurationFlag{Name: "timeout", Value: 30 * time.Second, Usage: "Maximum recovery duration"},
						},
						Action: func(c *cli.Context) error {
							if !c.Bool("confirm-no-publishers") {
								return fmt.Errorf("--confirm-no-publishers must be true after stopping all journey and transfer publishers and importers")
							}
							return runStopServicesCommand(c, func(ctx context.Context, db *mongo.Database) error {
								if err := stopservices.RecoverSourceWriters(ctx, db); err != nil {
									return err
								}
								if err := datasetversion.RecoverGraphChanges(ctx, db); err != nil {
									return err
								}
								log.Warn().Msg("Recovered publication markers; retry interrupted journey and transfer publications")
								return nil
							})
						},
					},
				},
			},
			{
				Name:  "run",
				Usage: "Link",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:     "type",
						Usage:    "stops, stop-duplicates (read-only JSON lines), stop-transfers, services or journeys",
						Required: true,
					},
					&cli.IntFlag{
						Name:  "max-transfer-distance-metres",
						Usage: "Maximum distance in metres for generated nearby walking transfers",
						Value: defaultStopTransferMaxDistanceMetres,
					},
					&cli.IntFlag{
						Name:  "min-change-seconds",
						Usage: "Additional change buffer applied to generated stop transfers",
						Value: defaultStopTransferMinChangeSeconds,
					},
					&cli.Float64Flag{
						Name:  "walk-speed-metres-per-second",
						Usage: "Walking speed used to calculate transfer durations",
						Value: defaultStopTransferWalkSpeedMetresPerSecond,
					},
					&cli.IntFlag{
						Name:  "batch-size",
						Usage: "Mongo bulk write batch size",
						Value: defaultStopTransferBatchSize,
					},
					&cli.IntFlag{
						Name:  "max-nearby-transfers-per-stop",
						Usage: "Maximum number of generated nearby walking transfers retained per stop",
						Value: defaultStopTransferMaxNearbyTransfers,
					},
					&cli.IntFlag{
						Name:  "stop-transfer-workers",
						Usage: "Number of workers used while discovering nearby stop transfers",
						Value: defaultStopTransferWorkerCount(),
					},
					&cli.BoolFlag{
						Name:  "skip-stop-linker-oplog-maintenance",
						Usage: "Skip post-run oplog cleanup for the stops linker",
					},
					&cli.BoolFlag{
						Name:  "skip-staging",
						Usage: "Incrementally publish changed journey datasets with per-dataset checkpoints",
					},
					&cli.BoolFlag{
						Name:  "force",
						Usage: "Force recovery of an in-progress stop publication lease",
					},
					&cli.IntFlag{
						Name:  "oplog-clear-size-mb",
						Usage: "Temporary oplog size in MB used while clearing the oplog after the stops linker",
						Value: defaultOplogClearSizeMB,
					},
				},
				Action: func(c *cli.Context) error {
					dataType := c.String("type")
					if c.Bool("skip-staging") && dataType != "journeys" {
						return fmt.Errorf("--skip-staging is only supported for journeys")
					}

					if err := database.Connect(); err != nil {
						return err
					}
					if dataType == "stop-duplicates" {
						return reportStopDuplicates(c.Context, database.GetCollection("stops_raw"), c.App.Writer)
					}
					if err := redis_client.Connect(); err != nil {
						log.Fatal().Err(err).Msg("Failed to connect to Redis")
					}
					insertrecords.Insert()

					switch dataType {
					case "stops":
						linker := NewLinker[*ctdf.Stop]("stop", stopLinkPipeline())
						if err := linker.RunWithForce(c.Bool("force")); err != nil {
							return err
						}
						if !c.Bool("skip-stop-linker-oplog-maintenance") {
							runStopLinkerOplogMaintenance(StopLinkerMongoMaintenanceConfig{
								OplogClearSizeMB: c.Int("oplog-clear-size-mb"),
							})
						}
					case "stop-transfers", "transfers":
						return BuildStopTransfers(StopTransferBuildConfig{
							MaxDistanceMetres:         c.Int("max-transfer-distance-metres"),
							MinChangeSeconds:          c.Int("min-change-seconds"),
							WalkSpeedMetresPerSec:     c.Float64("walk-speed-metres-per-second"),
							BatchSize:                 c.Int("batch-size"),
							MaxNearbyTransfersPerStop: c.Int("max-nearby-transfers-per-stop"),
							WorkerCount:               c.Int("stop-transfer-workers"),
						})
					case "services":
						linker := NewLinker[*ctdf.Service]("service", serviceLinkPipeline())
						if err := linker.Run(); err != nil {
							return err
						}
					case "journeys":
						linker := NewPlainCopyLinker("journey")
						if err := linker.Run(PlainCopyConfig{SkipStaging: c.Bool("skip-staging")}); err != nil {
							return err
						}
					default:
						return errors.New("Unknown type")
					}

					return nil
				},
			},
		},
	}
}

func runStopServicesCommand(c *cli.Context, run func(context.Context, *mongo.Database) error) error {
	if err := database.Connect(); err != nil {
		return err
	}

	ctx := c.Context
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := c.Duration("timeout")
	if timeout <= 0 {
		return fmt.Errorf("--timeout must be positive")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if err := stopservices.EnsureSchema(ctx, database.Instance.Database); err != nil {
		return fmt.Errorf("ensure stop-services schema: %w", err)
	}
	return run(ctx, database.Instance.Database)
}

func stopLinkPipeline() mongo.Pipeline {
	// Include authoritative primary IDs even when a feed omits them from
	// its aliases. Deduplicate before unwinding to avoid self-matches.
	ids := bson.M{"$setUnion": bson.A{
		bson.M{"$ifNull": bson.A{"$otheridentifiers", bson.A{}}},
		bson.A{"$primaryidentifier"},
	}}
	return append(mongo.Pipeline{
		{{Key: "$set", Value: bson.M{"otheridentifier": ids}}},
		{{Key: "$unwind", Value: "$otheridentifier"}},
		{{Key: "$match", Value: bson.M{"otheridentifier": bson.M{"$regex": "^(gb-(crs|tiploc|stanox|atco)|travigo-internalmerge)-[^[:space:]]"}}}},
	}, identifierGroupStages("$otheridentifier")...)
}

func serviceLinkPipeline() mongo.Pipeline {
	return append(mongo.Pipeline{
		bson.D{
			{Key: "$addFields",
				Value: bson.D{
					{Key: "servicenameoperatorconcat",
						Value: bson.D{
							{Key: "$concat",
								Value: bson.A{
									"$servicename",
									"$operatorref",
									"$transporttype",
									"$brandcolour",
								},
							},
						},
					},
				},
			},
		},
	}, identifierGroupStages("$servicenameoperatorconcat")...)
}

// The grouping stage needs only identifiers. Full documents are read for
// one batch of connected groups at a time after the aggregation completes.
func identifierGroupStages(key string) mongo.Pipeline {
	fields := bson.M{"primaryidentifier": "$primaryidentifier", "otheridentifiers": "$otheridentifiers"}
	match := bson.M{"count": bson.M{"$gt": 1}}
	if key == "$otheridentifier" {
		fields["dataset"] = "$datasource.datasetid"
		// A curated marker can directly list two unrelated GTFS keys.
		marker := bson.M{"dataset": "travigo-insert-record", "primaryidentifier": bson.M{"$regex": "^travigo-internalmerge-"}}
		match = bson.M{"$or": bson.A{match, bson.M{"records": bson.M{"$elemMatch": marker}}}}
	}
	return mongo.Pipeline{
		bson.D{{Key: "$group", Value: bson.D{
			{Key: "_id", Value: key},
			{Key: "count", Value: bson.D{{Key: "$sum", Value: 1}}},
			{Key: "records", Value: bson.D{{Key: "$push", Value: fields}}},
		}}},
		bson.D{{Key: "$match", Value: match}},
		bson.D{{Key: "$sort", Value: bson.D{{Key: "count", Value: -1}}}},
	}
}
