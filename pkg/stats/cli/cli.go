package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/elastic_client"
	"github.com/travigo/travigo/pkg/redis_client"
	"github.com/travigo/travigo/pkg/stats"
	"github.com/travigo/travigo/pkg/stats/calculator"
	"github.com/travigo/travigo/pkg/stats/web_api"
	"github.com/urfave/cli/v2"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func RegisterCLI() *cli.Command {
	return &cli.Command{
		Name:  "stats",
		Usage: "Provides indexing & statistics API endpoints",
		Subcommands: []*cli.Command{
			{
				Name:  "run",
				Usage: "run stats server",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:  "listen",
						Value: ":8081",
						Usage: "listen target for the web server",
					},
				},
				Action: func(c *cli.Context) error {
					if err := database.Connect(); err != nil {
						return err
					}
					if err := elastic_client.Connect(true); err != nil {
						return err
					}
					if err := redis_client.Connect(); err != nil {
						log.Warn().Err(err).Msg("Could not connect to Redis for realtime journey coverage")
					}

					web_api.SetupServer(c.String("listen"))

					return nil
				},
			},
			{
				Name:  "calculate",
				Usage: "calculate stats for an object",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:     "object",
						Usage:    "Name of the object",
						Required: true,
					},
				},
				Action: func(c *cli.Context) error {
					if err := database.Connect(); err != nil {
						return err
					}
					if err := elastic_client.Connect(false); err != nil {
						return err
					}
					if err := redis_client.Connect(); err != nil {
						return err
					}

					objectNames := strings.Split(c.String("object"), ",")
					var dailyStatsErr error

					for _, objectName := range objectNames {
						log.Info().Str("type", objectName).Msg("Updating stats")

						var statsData interface{}
						var statsErr error
						var elasticStatsData interface{}

						switch objectName {
						case "services":
							statsData, statsErr = calculator.GetServices()
						case "operators":
							statsData, statsErr = calculator.GetOperators()
						case "stops":
							statsData, statsErr = calculator.GetStops()
						case "servicealerts":
							statsData, statsErr = calculator.GetServiceAlerts()
						case "realtimejourneys":
							dailyStatsErr = errors.Join(dailyStatsErr, stats.PublishRealtimeJourneyDailySnapshots(c.Context, time.Now()))
							realtimeJourneyStats := calculator.GetRealtimeJourneys()
							statsData = realtimeJourneyStats
							// Keep service IDs out of the Elasticsearch time series, where
							// each ID would become a separate field and repeated payload.
							realtimeJourneyStats.Services = nil
							elasticStatsData = realtimeJourneyStats
						default:
							log.Error().Str("type", objectName).Msg("Unknown type")
							continue
						}

						if statsErr != nil {
							return statsErr
						}
						if elasticStatsData == nil {
							elasticStatsData = statsData
						}
						log.Info().Str("type", objectName).Interface("stats", elasticStatsData).Msg("Calculated")

						recordStatsData := calculator.RecordStatsData{
							Type:      objectName,
							Stats:     statsData,
							Timestamp: time.Now(),
						}

						// Add to Mongo
						statsCollection := database.GetCollection("stats")
						statsCollection.UpdateOne(context.Background(), bson.M{"type": objectName}, bson.M{"$set": recordStatsData}, options.Update().SetUpsert(true))

						// Publish stats to Elasticsearch
						recordStatsData.Stats = elasticStatsData
						elasticEvent, _ := json.Marshal(recordStatsData)
						elastic_client.IndexRequest("overall-stats-1", bytes.NewReader(elasticEvent))
					}

					return dailyStatsErr
				},
			},
		},
	}
}
