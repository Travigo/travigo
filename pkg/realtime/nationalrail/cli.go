package nationalrail

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/realtime/nationalrail/darwin"
	"github.com/travigo/travigo/pkg/realtime/nationalrail/linxconsist"
	"github.com/travigo/travigo/pkg/realtime/nationalrail/nrod"
	"github.com/travigo/travigo/pkg/redis_client"
	"github.com/travigo/travigo/pkg/util"
	"github.com/urfave/cli/v2"
)

func RegisterCLI() *cli.Command {
	return &cli.Command{
		Name:  "national-rail",
		Usage: "Track GB trains using Darwin Push Port & Network Rail",
		Subcommands: []*cli.Command{
			{
				Name:  "darwin",
				Usage: "run an instance an instance of the Darwin train tracker",
				Flags: []cli.Flag{
					&cli.IntFlag{Name: "workers", EnvVars: []string{"TRAVIGO_NATIONALRAIL_DARWIN_WORKERS"}, Value: darwin.DefaultWorkers, Usage: "Number of ordered Darwin update workers"},
					&cli.IntFlag{Name: "queue-depth", EnvVars: []string{"TRAVIGO_NATIONALRAIL_DARWIN_QUEUE_DEPTH"}, Value: darwin.DefaultQueueDepth, Usage: "Maximum queued Darwin updates"},
				},
				Action: func(c *cli.Context) error {
					username, err := util.GetSecret("rail.nationalRail.darwin.stomp.username")
					if err != nil {
						return fmt.Errorf("load National Rail Darwin username: %w", err)
					}
					password, err := util.GetSecret("rail.nationalRail.darwin.stomp.password")
					if err != nil {
						return fmt.Errorf("load National Rail Darwin password: %w", err)
					}

					if err := database.Connect(); err != nil {
						return err
					}
					if err := redis_client.Connect(); err != nil {
						return err
					}

					log.Info().Msg("Starting National Rail Darwin Push Port train tracker")

					stompClient := darwin.StompClient{
						Address:    "darwin-dist-44ae45.nationalrail.co.uk:61613",
						Username:   username,
						Password:   password,
						QueueName:  "/topic/darwin.pushport-v16",
						Workers:    c.Int("workers"),
						QueueDepth: c.Int("queue-depth"),
					}

					stompClient.Run()

					return nil
				},
			},
			{
				Name:  "linx-consist",
				Usage: "run an instance of the LINX passenger train allocation and consist tracker",
				Action: func(c *cli.Context) error {
					env := util.GetEnvironmentVariables()
					if env["TRAVIGO_LINX_CONSIST_KAFKA_TOPIC"] == "" {
						log.Fatal().Msg("TRAVIGO_LINX_CONSIST_KAFKA_TOPIC must be set")
					}
					username, err := util.GetSecret("rail.linxConsist.kafka.username")
					if err != nil {
						return fmt.Errorf("load LINX Kafka username: %w", err)
					}
					password, err := util.GetSecret("rail.linxConsist.kafka.password")
					if err != nil {
						return fmt.Errorf("load LINX Kafka password: %w", err)
					}

					if err := database.Connect(); err != nil {
						return err
					}
					if err := redis_client.Connect(); err != nil {
						return err
					}

					brokers := env["TRAVIGO_LINX_CONSIST_KAFKA_BROKERS"]
					if brokers == "" {
						brokers = linxconsist.DefaultBootstrapServer
					}

					groupID := env["TRAVIGO_LINX_CONSIST_KAFKA_GROUP_ID"]
					if groupID == "" {
						groupID = "travigo-linx-consist"
					}

					log.Info().Msg("Starting LINX passenger train allocation and consist tracker")

					ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
					defer cancel()

					kafkaClient := linxconsist.KafkaClient{
						Brokers:  strings.Split(brokers, ","),
						Topic:    env["TRAVIGO_LINX_CONSIST_KAFKA_TOPIC"],
						GroupID:  groupID,
						Username: username,
						Password: password,
					}

					return kafkaClient.Run(ctx)
				},
			},
			{
				Name:  "nrod",
				Usage: "run an instance an instance of the Network Rail Open Data train tracker",
				Action: func(c *cli.Context) error {
					env := util.GetEnvironmentVariables()
					username, err := util.GetSecret("rail.networkRail.username")
					if err != nil {
						return fmt.Errorf("load Network Rail username: %w", err)
					}
					password, err := util.GetSecret("rail.networkRail.password")
					if err != nil {
						return fmt.Errorf("load Network Rail password: %w", err)
					}

					if err := database.Connect(); err != nil {
						return err
					}
					if err := redis_client.Connect(); err != nil {
						return err
					}

					log.Info().Msg("Starting Network Rail Open Data train tracker")

					stompClient := nrod.StompClient{
						Address:  "publicdatafeeds.networkrail.co.uk:61618",
						Username: username,
						Password: password,
					}

					stompClient.Run()

					signals := make(chan os.Signal, 1)
					signal.Notify(signals, syscall.SIGINT)
					defer signal.Stop(signals)

					<-signals // wait for signal
					go func() {
						<-signals // hard exit on second signal (in case shutdown gets stuck)
						os.Exit(1)
					}()

					// file, err := os.Open("/Users/aaronclaydon/projects/travigo/test-data/nrod.json")
					// if err != nil {
					// 	log.Fatal().Err(err).Msg("Failed to open file")
					// }
					// defer file.Close()

					// bytes, _ := io.ReadAll(file)
					// stompClient.ParseMessages(bytes)

					return nil
				},
			},
		},
	}
}
