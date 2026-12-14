package routes

import (
	"context"
	"net/url"
	"strings"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/recover"
	"github.com/valyala/fasthttp"
)

// NewMCPTransport creates an in-process router. Only the MCP server calls it,
// after authentication and quota admission. It never listens on a socket.
func NewMCPTransport() func(context.Context, string, map[string]string, url.Values) (int, []byte) {
	app := fiber.New(fiber.Config{Immutable: true})
	app.Use(recover.New(), func(c *fiber.Ctx) error {
		c.SetUserContext(c.Context().UserValue("queryContext").(context.Context))
		return c.Next()
	})
	app.Get("/stops.search", func(c *fiber.Ctx) error { return searchStopsWithOptions(c, true) })
	app.Get("/stops.get/:identifier", getStop)
	app.Get("/stops.departures/:identifier", getStopDepartures)
	app.Get("/stops.arrivals/:identifier", getStopArrivals)
	app.Get("/services.get/:identifier", getService)
	app.Get("/operators.get/:identifier", getOperator)
	app.Get("/journeys.get/:identifier", getJourney)
	app.Get("/realtime_journeys.get/:identifier", getRealtimeJourney)
	app.Get("/service_alerts.stop/:identifier", getStopServiceAlerts)
	app.Get("/service_alerts.matching/:identifier", getMatchingIdentifierServiceAlerts)
	app.Get("/planner.plan/:origin/:destination", getPlanBetweenStops)
	handle := app.Handler()
	return func(ctx context.Context, operation string, params map[string]string, query url.Values) (int, []byte) {
		path, ok := mcpPath(operation, params)
		if !ok {
			return 400, nil
		}
		var req fasthttp.RequestCtx
		req.Request.Header.SetMethod("GET")
		req.Request.SetRequestURI(path + "?" + query.Encode())
		req.SetUserValue("queryContext", ctx)
		handle(&req)
		return req.Response.StatusCode(), req.Response.Body()
	}
}

func mcpPath(operation string, params map[string]string) (string, bool) {
	if strings.ContainsAny(operation, "/?#%") {
		return "", false
	}
	path := "/" + operation
	keys := []string{"id"}
	switch operation {
	case "stops.search":
		keys = nil
	case "planner.plan":
		keys = []string{"origin", "destination"}
	case "service_alerts.matching":
		keys = []string{"identifiers"}
	}
	if len(params) != len(keys) {
		return "", false
	}
	for _, key := range keys {
		value := params[key]
		if value == "" || value == "." || value == ".." {
			return "", false
		}
		path += "/" + url.PathEscape(value)
	}
	return path, true
}
