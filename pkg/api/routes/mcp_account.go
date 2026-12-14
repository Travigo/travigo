package routes

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/recover"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataaggregator"
	"github.com/travigo/travigo/pkg/dataaggregator/query"
	"github.com/valyala/fasthttp"
)

var accountRecordID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,160}$`)

// NewMCPAccountTransport reuses only the account handlers needed by MCP.
// The subject is supplied by the verified session, never by the tool arguments.
// This router is never mounted on the API or the transport tool dispatcher.
func NewMCPAccountTransport() func(context.Context, string, string, string, []byte) (int, []byte) {
	app := fiber.New(fiber.Config{Immutable: true})
	app.Use(recover.New(), func(c *fiber.Ctx) error {
		c.SetUserContext(c.Context().UserValue("ctx").(context.Context))
		return c.Next()
	})
	app.Get("/saved", func(c *fiber.Ctx) error { return listSavedObjectsWithOptions(c, true) })
	app.Get("/commutes", listCommutes)
	app.Get("/notifications", listNotificationSubscriptions)
	app.Post("/saved", createSavedObject)
	app.Post("/commutes", createCommute)
	app.Post("/notifications", createNotificationSubscription)
	app.Put("/saved/:identifier", replaceSavedObject)
	app.Put("/commutes/:identifier", updateCommute)
	app.Put("/notifications/:identifier", updateNotificationSubscription)
	app.Delete("/saved/:identifier", deleteSavedObject)
	app.Delete("/commutes/:identifier", deleteCommute)
	app.Delete("/notifications/:identifier", deleteNotificationSubscription)
	handle := app.Handler()
	return func(ctx context.Context, subject, operation, recordID string, body []byte) (int, []byte) {
		if subject == "" {
			return http.StatusUnauthorized, nil
		}
		var req fasthttp.RequestCtx
		group, action, _ := strings.Cut(operation, "_")
		switch group {
		case "saved", "commutes", "notifications":
		default:
			return 400, nil
		}
		path := "/" + group
		switch action {
		case "list":
			req.Request.Header.SetMethod("GET")
		case "create":
			req.Request.Header.SetMethod("POST")
		case "update", "delete":
			if !accountRecordID.MatchString(recordID) {
				return 400, nil
			}
			path += "/" + recordID
			if action == "update" {
				req.Request.Header.SetMethod("PUT")
			} else {
				req.Request.Header.SetMethod("DELETE")
			}
		default:
			return 400, nil
		}
		req.Request.SetRequestURI(path)
		if action == "create" || action == "update" {
			req.Request.Header.SetContentType("application/json")
			req.Request.SetBody(body)
		}
		req.SetUserValue("ctx", ctx)
		req.SetUserValue("account_userid", subject)
		handle(&req)
		return req.Response.StatusCode(), req.Response.Body()
	}
}

// Keep the identifiers needed for follow-up tools without web service lists or journey paths.
func compactSavedObjects(saved []*ctdf.SavedObject) []fiber.Map {
	items := make([]fiber.Map, 0, len(saved))
	for _, item := range saved {
		result := fiber.Map{"id": item.PrimaryIdentifier, "Type": item.Type, "ObjectIdentifier": item.ObjectIdentifier}
		switch strings.ToLower(item.Type) {
		case "stop", "stops":
			if stop, _ := dataaggregator.Lookup[*ctdf.Stop](query.Stop{Identifier: item.ObjectIdentifier}); stop != nil {
				result["name"] = stop.PrimaryName
			}
		case "journey", "journeys":
			if j, _ := dataaggregator.Lookup[*ctdf.Journey](query.Journey{PrimaryIdentifier: item.ObjectIdentifier}); j != nil {
				result["destination"] = j.DestinationDisplay
				result["service_id"] = j.ServiceRef
				if len(j.Calls) > 0 {
					result["origin_stop_id"] = j.Calls[0].StopRef
				}
				if !j.DepartureTime.IsZero() {
					result["departure"] = j.DepartureTime.Format(time.TimeOnly)
				}
			}
		}
		items = append(items, result)
	}
	return items
}
