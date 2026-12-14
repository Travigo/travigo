package api

import (
	"net/http"
	"os"
	"slices"
	"strings"

	"github.com/gofiber/fiber/v2"
)

const coreAllowedHeaders = "Authorization, Content-Type, X-Travigo-Session-ID, X-Travigo-Web"
const coreExposedHeaders = "Retry-After, Travigo-RateLimit-Limit, Travigo-RateLimit-Remaining, X-Request-ID"

type webOrigins map[string]bool

func allowedWebOrigins() webOrigins {
	configured := strings.TrimSpace(os.Getenv("TRAVIGO_WEB_ALLOWED_ORIGINS"))
	if configured == "" {
		configured = "https://travigo.app,https://www.travigo.app"
	}
	origins := webOrigins{}
	for _, origin := range append(strings.Split(configured, ","), os.Getenv("TRAVIGO_WEB_DEV_ORIGIN")) {
		if normalized := strings.TrimRight(strings.TrimSpace(origin), "/"); normalized != "" {
			origins[normalized] = true
		}
	}

	return origins
}

func (origins webOrigins) allowed(origin string) bool {
	return origins[strings.TrimRight(strings.TrimSpace(origin), "/")]
}

func (origins webOrigins) coreCORS() fiber.Handler {
	return func(c *fiber.Ctx) error {
		origin := strings.TrimSpace(c.Get(fiber.HeaderOrigin))
		if origin == "" {
			return c.Next()
		}
		if !origins.allowed(origin) {
			if c.Method() == fiber.MethodOptions {
				return c.SendStatus(http.StatusForbidden)
			}
			return c.Next()
		}

		c.Append(fiber.HeaderVary, fiber.HeaderOrigin)
		c.Set(fiber.HeaderAccessControlAllowOrigin, origin)
		// Keep credentialed CORS during rollout for older WebUI bundles that
		// still make transport calls with credentials enabled.
		c.Set(fiber.HeaderAccessControlAllowCredentials, "true")
		c.Set(fiber.HeaderAccessControlExposeHeaders, coreExposedHeaders)
		if c.Method() != fiber.MethodOptions {
			return c.Next()
		}

		methods := allowedCoreMethods(c)
		requestedMethod := strings.ToUpper(strings.TrimSpace(c.Get("Access-Control-Request-Method")))
		if requestedMethod == "" || !slices.Contains(methods, requestedMethod) {
			return c.SendStatus(http.StatusForbidden)
		}
		if !allowedCoreRequestHeaders(c.Get("Access-Control-Request-Headers")) {
			return c.SendStatus(http.StatusForbidden)
		}
		c.Set(fiber.HeaderAccessControlAllowMethods, strings.Join(methods, ", "))
		c.Set(fiber.HeaderAccessControlAllowHeaders, coreAllowedHeaders)
		c.Set(fiber.HeaderAccessControlMaxAge, "600")
		return c.SendStatus(http.StatusNoContent)
	}
}

func allowedCoreMethods(c *fiber.Ctx) []string {
	config := c.App().Config()
	path := c.Path()
	// Fiber routes requests against a path with trailing slashes removed when
	// strict routing is disabled, but RoutePatternMatch only normalises the
	// pattern. Mirror the router so preflights for routes such as /core/stops/
	// resolve to the same methods as the actual request.
	if !config.StrictRouting && len(path) > 1 {
		path = strings.TrimRight(path, "/")
	}

	var methods []string
	for _, route := range c.App().GetRoutes(true) {
		if route.Method != fiber.MethodHead && fiber.RoutePatternMatch(path, route.Path, config) && !slices.Contains(methods, route.Method) {
			methods = append(methods, route.Method)
		}
	}
	return methods
}

func allowedCoreRequestHeaders(value string) bool {
	allowed := strings.Split(strings.ToLower(coreAllowedHeaders), ", ")
	for _, header := range strings.Split(value, ",") {
		header = strings.ToLower(strings.TrimSpace(header))
		if header == "" {
			continue
		}
		if !slices.Contains(allowed, header) {
			return false
		}
	}
	return true
}

func (origins webOrigins) requirePortalOrigin() fiber.Handler {
	return func(c *fiber.Ctx) error {
		switch c.Method() {
		case fiber.MethodPost, fiber.MethodPut, fiber.MethodPatch, fiber.MethodDelete:
			if !origins.allowed(c.Get(fiber.HeaderOrigin)) {
				return c.Status(fiber.StatusForbidden).JSON(fiber.Map{"error": "The WebUI origin is not allowed"})
			}
		}
		return c.Next()
	}
}
