package api

import (
	"net/http"
	"os"
	"strings"

	"github.com/gofiber/fiber/v2"
	"github.com/travigo/travigo/pkg/developerapi"
)

const coreAllowedHeaders = "Authorization, Content-Type, X-Travigo-Session-ID, X-Travigo-Web"
const coreExposedHeaders = "Retry-After, Travigo-RateLimit-Limit, Travigo-RateLimit-Remaining, X-Request-ID"

func coreCORS() fiber.Handler {
	return func(c *fiber.Ctx) error {
		origin := strings.TrimSpace(c.Get(fiber.HeaderOrigin))
		if origin == "" {
			return c.Next()
		}
		if !isAllowedWebOrigin(origin) {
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

		methods := allowedCoreMethods(c.Path())
		requestedMethod := strings.ToUpper(strings.TrimSpace(c.Get("Access-Control-Request-Method")))
		if requestedMethod == "" || !containsString(methods, requestedMethod) {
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

func allowedCoreMethods(path string) []string {
	path = strings.ToLower(path)
	if strings.HasPrefix(path, "/core/developers/") || path == "/core/developers" {
		return []string{"GET", "POST", "PATCH", "DELETE"}
	}
	if strings.HasPrefix(path, "/core/browser/session") {
		return []string{"POST", "DELETE"}
	}
	if developerapi.IsSharedTransportPath(path) || path == "/core/openapi.json" {
		return []string{"GET"}
	}
	return []string{"GET", "POST", "PUT", "PATCH", "DELETE"}
}

func allowedCoreRequestHeaders(value string) bool {
	allowed := map[string]struct{}{
		"authorization": {}, "content-type": {}, "x-travigo-session-id": {}, "x-travigo-web": {},
	}
	for _, header := range strings.Split(value, ",") {
		header = strings.ToLower(strings.TrimSpace(header))
		if header == "" {
			continue
		}
		if _, ok := allowed[header]; !ok {
			return false
		}
	}
	return true
}

func isAllowedWebOrigin(origin string) bool {
	normalized := strings.TrimRight(origin, "/")
	configured := strings.TrimSpace(os.Getenv("TRAVIGO_WEB_ALLOWED_ORIGINS"))
	if configured == "" {
		configured = "https://travigo.app,https://www.travigo.app"
	}
	for _, allowed := range strings.Split(configured, ",") {
		if normalized == strings.TrimRight(strings.TrimSpace(allowed), "/") && allowed != "" {
			return true
		}
	}
	developmentOrigin := strings.TrimRight(strings.TrimSpace(os.Getenv("TRAVIGO_WEB_DEV_ORIGIN")), "/")
	return developmentOrigin != "" && strings.EqualFold(normalized, developmentOrigin)
}

func requirePortalOrigin() fiber.Handler {
	return func(c *fiber.Ctx) error {
		switch c.Method() {
		case fiber.MethodPost, fiber.MethodPut, fiber.MethodPatch, fiber.MethodDelete:
			if !isAllowedWebOrigin(strings.TrimSpace(c.Get(fiber.HeaderOrigin))) {
				return c.Status(fiber.StatusForbidden).JSON(fiber.Map{"error": "The WebUI origin is not allowed"})
			}
		}
		return c.Next()
	}
}

func containsString(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}
