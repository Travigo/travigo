package mcpserver

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/travigo/travigo/pkg/api/routes"
	dataaggregator "github.com/travigo/travigo/pkg/dataaggregator/global"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/elastic_client"
	"github.com/travigo/travigo/pkg/redis_client"
	"github.com/urfave/cli/v2"
)

func RegisterCLI() *cli.Command {
	return &cli.Command{Name: "mcp", Usage: "Travigo transport tools for MCP clients", Subcommands: []*cli.Command{usageCommand(), {
		Name: "run", Usage: "Serve authenticated MCP over Streamable HTTP",
		Flags:  []cli.Flag{&cli.StringFlag{Name: "listen", Value: ":8080"}},
		Action: run,
	}}}
}

func run(c *cli.Context) error {
	resource := os.Getenv("MCP_RESOURCE_URL")
	a, err := newAuth(os.Getenv("AUTH0_DOMAIN"), resource)
	if err != nil {
		return err
	}
	if err := database.Connect(); err != nil {
		return err
	}
	if err := elastic_client.Connect(false); err != nil {
		return err
	}
	if err := redis_client.Connect(); err != nil {
		return err
	}
	if err := dataaggregator.Setup(); err != nil {
		return err
	}
	redis_client.ConnectAdmission()
	defer redis_client.AdmissionClient.Close()
	srv := &http.Server{Addr: c.String("listen"), Handler: newHandler(a, transportQuery(routes.NewMCPTransport())),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 40 * time.Second, IdleTimeout: 60 * time.Second,
	}
	ctx, stop := signal.NotifyContext(c.Context, os.Interrupt, syscall.SIGTERM)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- srv.ListenAndServe() }()
	select {
	case err := <-done:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		return srv.Shutdown(shutdown)
	}
}
