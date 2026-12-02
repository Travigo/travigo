package api

import (
	"context"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/compress"
	"github.com/travigo/travigo/pkg/api/routes"
	"github.com/travigo/travigo/pkg/developerapi"
	"github.com/travigo/travigo/pkg/http_server"
)

func SetupServer(listen string) error {
	webApp := fiber.New()
	webApp.Use(coreCORS())
	webApp.Use(http_server.NewLogger())
	webApp.Use(compress.New(compress.Config{Level: compress.LevelBestSpeed}))
	webApp.Use(developerapi.TransportMiddleware())

	group := webApp.Group("/core")

	group.Get("version", routes.APIVersion)
	group.Get("/openapi.json", developerapi.OpenAPI)
	developerapi.RegisterBrowserSessions(group)
	developerapi.Register(group.Group("/developers", requirePortalOrigin(), EnsureValidToken()))

	routes.StopsRouter(group.Group("/stops"))
	routes.StopGroupsRouter(group.Group("/stop_groups"))

	routes.OperatorsRouter(group.Group("/operators"))
	routes.OperatorGroupsRouter(group.Group("/operator_groups"))

	routes.ServicesRouter(group.Group("/services"))

	routes.JourneysRouter(group.Group("/journeys"))

	routes.RealtimeJourneysRouter(group.Group("/realtime_journeys"))

	routes.PlannerRouter(group.Group("/planner"))

	routes.ServiceAlertRouter(group.Group("/service_alerts"))

	routes.AccountRouter(group.Group("/account", EnsureValidToken()))

	routes.NotificationSubscriptionsRouter(group.Group("/notification_subscriptions", EnsureValidToken()))
	routes.CommutesRouter(group.Group("/commutes", EnsureValidToken()))

	routes.SavedRouter(group.Group("/saved", EnsureValidToken()))

	routes.DatasourcesRouter(group.Group("/datasources"))

	routes.RedisRouter(group.Group("/redis", EnsureValidToken()))
	if err := developerapi.ValidateContract(); err != nil {
		return err
	}
	if err := developerapi.ValidateFiberRoutes(webApp.Stack()); err != nil {
		return err
	}

	developerapi.StartUsageRecorder()
	listenResult := make(chan error, 1)
	go func() { listenResult <- webApp.Listen(listen) }()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(signals)
	select {
	case err := <-listenResult:
		usageCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		developerapi.StopUsageRecorder(usageCtx)
		return err
	case <-signals:
		shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 15*time.Second)
		shutdownErr := webApp.ShutdownWithContext(shutdownCtx)
		cancelShutdown()
		select {
		case <-listenResult:
		case <-time.After(time.Second):
		}
		usageCtx, cancelUsage := context.WithTimeout(context.Background(), 10*time.Second)
		developerapi.StopUsageRecorder(usageCtx)
		cancelUsage()
		return shutdownErr
	}
}
