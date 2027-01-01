package api

import (
	"context"
	"errors"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/compress"
	"github.com/travigo/travigo/pkg/api/routes"
	"github.com/travigo/travigo/pkg/developerapi"
	"github.com/travigo/travigo/pkg/http_server"
)

func newServer(login, portal fiber.Handler) *fiber.App {
	webApp := fiber.New()
	// The listener starts only after all startup dependencies are initialised.
	webApp.Get("/health", func(c *fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
	origins := allowedWebOrigins()
	webApp.Use(origins.coreCORS())
	webApp.Use(http_server.NewLogger())
	webApp.Use(compress.New(compress.Config{Level: compress.LevelBestSpeed}))
	webApp.Use(func(c *fiber.Ctx) error {
		ctx, cancel := context.WithCancel(c.UserContext())
		defer cancel()
		c.SetUserContext(ctx)
		return c.Next()
	})
	webApp.Use(developerapi.CheckCredentials)

	group := webApp.Group("/core")

	group.Get("/openapi.json", developerapi.OpenAPI)
	routes.StopsRouter(group.Group("/stops"))
	routes.StopGroupsRouter(group.Group("/stop_groups"))

	routes.OperatorsRouter(group.Group("/operators"))
	routes.OperatorGroupsRouter(group.Group("/operator_groups"))

	routes.ServicesRouter(group.Group("/services"))

	routes.JourneysRouter(group.Group("/journeys"))

	routes.RealtimeJourneysRouter(group.Group("/realtime_journeys"))

	routes.PlannerRouter(group.Group("/planner"))

	routes.ServiceAlertRouter(group.Group("/service_alerts"))

	group.Use(developerapi.RejectAppKeys)
	// Only /core is published by the API HTTPRoute. Metadata is fetched by
	// the WebUI service, while chat clients download the rendered PNG directly.
	webApp.Get("/internal/preview/meta", routes.PreviewMeta)
	group.Get("/preview/image.png", routes.PreviewImage)
	group.Get("version", routes.APIVersion)
	developerapi.RegisterBrowserSessions(group)
	developerapi.Register(group.Group("/developers", origins.requirePortalOrigin(), portal))
	routes.AccountRouter(group.Group("/account", login))

	routes.NotificationSubscriptionsRouter(group.Group("/notification_subscriptions", login))
	routes.JourneyMonitorRouter(group.Group("/journey_monitor", login))
	routes.CommutesRouter(group.Group("/commutes", login))

	routes.SavedRouter(group.Group("/saved", login))

	routes.DatasourcesRouter(group.Group("/datasources"))

	routes.RedisRouter(group.Group("/redis", login))
	return webApp
}

func SetupServer(listen string) error {
	localUser := os.Getenv("TRAVIGO_SINGLE_USER_MODE")
	if localUser != "" {
		host, _, err := net.SplitHostPort(listen)
		if err != nil || !net.ParseIP(host).IsLoopback() {
			return errors.New("TRAVIGO_SINGLE_USER_MODE requires a loopback listener")
		}
	}
	clientID := strings.TrimSpace(os.Getenv("AUTH0_ALLOWED_CLIENT_ID"))
	var validate func(context.Context, string) (any, error)
	if localUser != "" && strings.TrimSpace(os.Getenv("AUTH0_DOMAIN")) == "" {
		// Local single-user mode skips token validation on legacy routes only.
		validate = func(context.Context, string) (any, error) {
			return nil, errors.New("Auth0 is not configured")
		}
	} else {
		jwtValidator, err := newJWTValidator()
		if err != nil {
			return err
		}
		validate = jwtValidator.ValidateToken
	}
	webApp := newServer(loginMiddleware(validate, localUser, nil), loginMiddleware(validate, "", &clientID))
	stopRecorder := developerapi.StartUsageRecorder()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		stopRecorder(ctx)
	}()
	listenResult := make(chan error, 1)
	go func() { listenResult <- webApp.Listen(listen) }()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(signals)
	select {
	case err := <-listenResult:
		return err
	case <-signals:
		shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 15*time.Second)
		shutdownErr := webApp.ShutdownWithContext(shutdownCtx)
		cancelShutdown()
		select {
		case <-listenResult:
		case <-time.After(time.Second):
		}
		return shutdownErr
	}
}
