package indexer

import (
	dataaggregator "github.com/travigo/travigo/pkg/dataaggregator/global"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/elastic_client"
	"github.com/travigo/travigo/pkg/redis_client"
	"github.com/urfave/cli/v2"
)

func RegisterCLI() *cli.Command {
	return &cli.Command{
		Name:  "indexer",
		Usage: "Indexes data into Elasticsearch",
		Subcommands: []*cli.Command{
			{
				Name:  "stops",
				Usage: "do an index of the Stops",
				Action: func(c *cli.Context) error {
					if err := database.Connect(); err != nil {
						return err
					}
					if err := elastic_client.Connect(true); err != nil {
						return err
					}
					if err := redis_client.Connect(); err != nil {
						return err
					}

					if err := dataaggregator.Setup(); err != nil {
						return err
					}

					if err := IndexStops(c.Context); err != nil {
						return err
					}

					if err := deleteLegacyStopIndexes(c.Context); err != nil {
						return err
					}
					if err := setStopIndexReplicas(c.Context, 1); err != nil {
						return err
					}

					return nil
				},
			},
		},
	}
}
