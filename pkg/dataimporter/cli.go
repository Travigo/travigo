package dataimporter

import (
	"math/rand/v2"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"github.com/travigo/travigo/pkg/dataimporter/manager"
	"github.com/travigo/travigo/pkg/dataimporter/tdmappings"

	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/redis_client"
	"github.com/urfave/cli/v2"
	"golang.org/x/time/rate"

	"github.com/rs/zerolog/log"

	_ "time/tzdata"
)

func RegisterCLI() *cli.Command {
	return &cli.Command{
		Name:  "data-importer",
		Usage: "Download & convert third party datasets into CTDF",
		Subcommands: []*cli.Command{
			tdmappings.Command(),
			{
				Name:  "dataset",
				Usage: "Import a dataset",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:     "id",
						Usage:    "ID of the dataset",
						Required: true,
					},
					&cli.StringFlag{
						Name:     "repeat-every",
						Usage:    "Repeat this file import every X seconds",
						Required: false,
					},
					&cli.BoolFlag{
						Name:  "force",
						Usage: "Force the import of the dataset",
					},
					&cli.StringFlag{Name: "source-override", Usage: "Internal staged source URL"},
					&cli.BoolFlag{
						Name:  "skip-cleanup",
						Usage: "Skip cleaning up of old records",
					},
					&cli.BoolFlag{
						Name:  "mem-stats",
						Usage: "Report memory & GC usage after each import (for benchmarking)",
					},
					&cli.IntFlag{
						Name:  "max-cpus",
						Usage: "Maximum number of CPU cores used by the importer (0 uses the runtime default)",
						Value: 0,
					},
					&cli.IntFlag{
						Name:  "memory-limit-mb",
						Usage: "Soft Go heap limit in MiB (0 disables the limit)",
						Value: 0,
					},
				},
				Action: func(c *cli.Context) error {
					datasetid := c.String("id")
					dataset, err := manager.GetDataset(datasetid)
					if err != nil {
						return err
					}
					// Live feed ingestion must not wait for schedule index builds.
					if dataset.ImportDestination == datasets.ImportDestinationRealtimeQueue {
						if err := database.Connect(); err != nil {
							return err
						}
					} else if err := database.ConnectAndCreateIndexes(); err != nil {
						return err
					}
					if err := redis_client.Connect(); err != nil {
						log.Fatal().Err(err).Msg("Failed to connect to Redis")
					}

					forceImport := c.Bool("force")
					skipCleanup := c.Bool("skip-cleanup")
					memStats := c.Bool("mem-stats")
					maxCPUs := c.Int("max-cpus")
					if maxCPUs > 0 {
						previousMaxProcs := runtime.GOMAXPROCS(maxCPUs)
						defer runtime.GOMAXPROCS(previousMaxProcs)
					}

					memoryLimitBytes := int64(c.Int("memory-limit-mb")) * 1024 * 1024
					if memoryLimitBytes > 0 {
						previousMemoryLimit := debug.SetMemoryLimit(memoryLimitBytes)
						defer debug.SetMemoryLimit(previousMemoryLimit)
					}
					resourceLog := log.Info().Int("max_cpus", maxCPUs).Int64("memory_limit_bytes", memoryLimitBytes)
					if maxCPUs > 0 || memoryLimitBytes > 0 {
						resourceLog.Msg("Configured importer resource limits")
					} else {
						resourceLog.Msg("Importer resource limits disabled")
					}

					repeatEvery := c.String("repeat-every")
					repeat := repeatEvery != ""
					var repeatDuration time.Duration
					if repeat {
						var err error
						repeatDuration, err = time.ParseDuration(repeatEvery)

						if err != nil {
							return err
						}
					}

					for {
						startTime := time.Now()

						var profiler *memoryProfiler
						if memStats {
							profiler = startMemoryProfiler(1 * time.Second)
						}

						var err error
						if sourceOverride := c.String("source-override"); sourceOverride != "" {
							err = manager.ImportDatasetWithSourceOverride(c.Context, &dataset, forceImport, skipCleanup, sourceOverride)
						} else {
							err = manager.ImportDataset(&dataset, forceImport, skipCleanup)
						}

						executionDuration := time.Since(startTime)
						if profiler != nil {
							profiler.Report(executionDuration)
						}

						if err != nil {
							if c.String("source-override") != "" && dataset.Format == datasets.DataSetFormatGTFSSchedule && manager.InvalidStagedSource(err) {
								return cli.Exit(err, manager.InvalidSourceExitCode)
							}
							return err
						}
						if !repeat {
							break
						}

						log.Info().Msgf("Operation took %s", executionDuration.String())

						waitTime := repeatDuration - executionDuration

						if waitTime.Seconds() > 0 {
							time.Sleep(waitTime)
						}
					}

					return nil
				},
			},
			{
				Name:  "multi-realtime",
				Usage: "Import mutliple realtime datasets",
				Flags: []cli.Flag{},
				Action: func(c *cli.Context) error {
					// Schedule importers create indexes; live feeds must start immediately.
					if err := database.Connect(); err != nil {
						return err
					}
					if err := redis_client.Connect(); err != nil {
						log.Fatal().Err(err).Msg("Failed to connect to Redis")
					}

					allDatasets := manager.GetRegisteredDataSets()

					// Malaysia limits GTFS realtime to four requests per minute
					// across all operators, including simultaneous startup polls.
					malaysiaRealtime := rate.NewLimiter(rate.Every(16*time.Second), 1)
					for _, dataset := range allDatasets {
						if dataset.ImportDestination != datasets.ImportDestinationRealtimeQueue {
							continue
						}

						go func(dataset datasets.DataSet) {
							var repeatDuration time.Duration

							if dataset.RefreshInterval.Seconds() > 0 {
								repeatDuration = dataset.RefreshInterval
							} else if dataset.SupportedObjects.RealtimeJourneys {
								repeatDuration = 2 * time.Minute
							} else if dataset.SupportedObjects.ServiceAlerts {
								repeatDuration = 10 * time.Minute
							}

							log.Info().Str("interval", repeatDuration.String()).Str("id", dataset.Identifier).Msg("Loaded realtime dataset")

							for {
								if dataset.DataSourceRef == "my-data-gov" {
									if err := malaysiaRealtime.Wait(c.Context); err != nil {
										return
									}
								}
								startTime := time.Now()

								err := manager.ImportDataset(&dataset, false, true)

								if err != nil {
									// TODO report failure here
									log.Error().Err(err).Str("id", dataset.Identifier).Msg("Failed to import dataset")
									time.Sleep(1 * time.Minute)
								}

								executionDuration := time.Since(startTime)
								log.Info().Str("id", dataset.Identifier).Msgf("Operation took %s", executionDuration.String())

								waitTime := repeatDuration - executionDuration + (time.Duration(rand.IntN(10)) * time.Second)

								if waitTime.Seconds() > 0 {
									time.Sleep(waitTime)
								}

								// A completed import releases the feed body before any queue wait.
								if dataset.Format == datasets.DataSetFormatGTFSRealtime || dataset.Format == datasets.DataSetFormatSiriVM || dataset.Format == datasets.DataSetFormatSiriLite {
									if err := redis_client.WaitForRealtimeQueueDrain(c.Context); err != nil {
										if c.Context.Err() != nil {
											return
										}
										log.Warn().Err(err).Str("id", dataset.Identifier).Msg("Failed to check realtime queue before next poll")
									}
								}
							}
						}(dataset)
					}

					signals := make(chan os.Signal, 1)
					signal.Notify(signals, syscall.SIGINT)
					defer signal.Stop(signals)

					<-signals // wait for signal
					go func() {
						<-signals // hard exit on second signal (in case shutdown gets stuck)
						os.Exit(1)
					}()

					return nil
				},
			},
		},
	}
}
