package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/auth0/go-jwt-middleware/v2/validator"
	"github.com/gofiber/fiber/v2"
	"github.com/stretchr/testify/require"
)

func TestTransportContractRoutes(t *testing.T) {
	deny := func(c *fiber.Ctx) error { return c.SendStatus(401) }
	app := newServer(deny, deny)
	res, err := app.Test(httptest.NewRequest("GET", "/core/openapi.json", nil))
	require.NoError(t, err)
	defer res.Body.Close()
	var spec struct {
		Paths map[string]map[string]struct {
			ID string `json:"operationId"`
		}
	}
	require.NoError(t, json.NewDecoder(res.Body).Decode(&spec))
	parameter := regexp.MustCompile(`:[^/]+|\{[^}]+\}`)
	routes := map[string]string{}
	for _, r := range app.GetRoutes(true) {
		if r.Method != "GET" || r.Name == "" || strings.HasPrefix(r.Name, "browser.") {
			continue
		}
		require.NotContains(t, routes, r.Name)
		routes[r.Name] = parameter.ReplaceAllString(r.Path, "{}")
	}
	require.Len(t, routes, len(spec.Paths))
	for path, methods := range spec.Paths {
		require.Len(t, methods, 1)
		id := methods["get"].ID
		require.Equal(t, parameter.ReplaceAllString(path, "{}"), routes[id], id)
		delete(routes, id)
	}
	require.Empty(t, routes)
}

func TestCoreAccess(t *testing.T) {
	t.Setenv("TRAVIGO_WEB_ALLOWED_ORIGINS", "https://travigo.app")
	login := func(c *fiber.Ctx) error { return c.SendStatus(418) }
	app := newServer(login, login)
	for _, tc := range []struct {
		method, path, token, preflight string
		want                           int
	}{
		{"GET", "/core/preview/meta", "", "", 404},
		{"GET", "/core/preview/image.png", "Bearer trv_live_bad", "", 401},
		{"GET", "/core/stops/search", "Bearer invalid", "", 401},
		{"GET", "/core/stops/id/detailed", "Bearer trv_live_bad", "", 401},
		{"GET", "/core/account/fareprofile", "Bearer trv_live_bad", "", 401},
		{"GET", "/core/developers/apps", "Bearer trv_live_bad", "", 401},
		{"GET", "/core/datasources", "Bearer trv_live_bad", "", 401},
		{"GET", "/core/saved", "Bearer login", "", 418},
		{"GET", "/core/stops/id?x=trv%255Flive_abc", "", "", 400},
		{"POST", "/core/developers/apps", "Bearer login", "", 403},
		{"POST", "/core/browser/session", "", "", 200},
		{"OPTIONS", "/core/stops/search", "", "GET", 204},
		{"OPTIONS", "/core/stops/search", "", "DELETE", 403},
		{"OPTIONS", "/core/stops/", "", "GET", 204},
		{"OPTIONS", "/core/realtime_journeys/", "", "GET", 204},
		{"OPTIONS", "/core/stops/search/", "", "GET", 204},
		{"OPTIONS", "/core/developers/apps/id", "", "PATCH", 204},
		{"OPTIONS", "/core/developers/account", "", "DELETE", 403},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		if tc.token != "" {
			req.Header.Set("Authorization", tc.token)
		}
		if tc.preflight != "" {
			req.Header.Set("Origin", "https://travigo.app")
			req.Header.Set("Access-Control-Request-Method", tc.preflight)
		}
		res, err := app.Test(req)
		require.NoError(t, err)
		res.Body.Close()
		require.Equal(t, tc.want, res.StatusCode, tc.path)
	}
}

func TestPortalRequiresVerifiedWebUIUser(t *testing.T) {
	client := "web"
	validate := func(ctx context.Context, token string) (any, error) {
		if token == "invalid" {
			return nil, errors.New("invalid")
		}
		claims := &validator.ValidatedClaims{CustomClaims: &CustomClaims{ClientID: token}}
		claims.RegisteredClaims.Issuer = "issuer"
		claims.RegisteredClaims.Subject = "user"
		if token == "machine" {
			claims.RegisteredClaims.Subject = "id@clients"
			claims.CustomClaims = &CustomClaims{ClientID: client, GrantType: "client-credentials"}
		}
		return claims, nil
	}
	app := fiber.New()
	ok := func(c *fiber.Ctx) error { return c.SendStatus(204) }
	app.Get("/personal", loginMiddleware(validate, "", nil), ok)
	app.Get("/portal", loginMiddleware(validate, "local", &client), ok)
	for _, tc := range []struct {
		path, token string
		want        int
	}{
		{"/personal", "Bearer other", 204}, {"/portal", "Bearer other", 401}, {"/portal", "Bearer machine", 401},
		{"/portal", "Bearer web", 204}, {"/portal", "Bearer invalid", 401}, {"/personal", "Basic abc", 401},
		{"/personal", "Bearer trv_live_abc", 401}, {"/personal", "Bearer repeated", 401},
	} {
		req := httptest.NewRequest("GET", tc.path, nil)
		req.Header.Add("Authorization", tc.token)
		if tc.token == "Bearer repeated" {
			req.Header.Add("Authorization", "Bearer other")
		}
		res, err := app.Test(req)
		require.NoError(t, err)
		res.Body.Close()
		require.Equal(t, tc.want, res.StatusCode, tc.token)
	}
	t.Setenv("TRAVIGO_SINGLE_USER_MODE", "test")
	require.ErrorContains(t, SetupServer(":8080"), "loopback")
}

func TestTransportSearchUsesRegisteredHandler(t *testing.T) {
	t.Setenv("TRAVIGO_TRUSTED_PROXY_CIDRS", "")
	deny := func(c *fiber.Ctx) error { return c.SendStatus(401) }
	app := newServer(deny, deny)
	req := httptest.NewRequest("GET", "/core/stops/search", nil)
	req.Header.Set("X-Travigo-Session-ID", "search-test")
	res, err := app.Test(req)
	require.NoError(t, err)
	defer res.Body.Close()
	require.Equal(t, 400, res.StatusCode)
	var body map[string]string
	require.NoError(t, json.NewDecoder(res.Body).Decode(&body))
	require.Contains(t, body["error"], "name")
	require.Equal(t, "10", res.Header.Get("Travigo-RateLimit-Limit"))
}

func TestPortalPreservesExistingAccountAcrossAuth0Domains(t *testing.T) {
	const canonical = "https://travigo.uk.auth0.com/"
	client := "web"
	app := fiber.New()
	validate := func(_ context.Context, token string) (any, error) {
		claims := &validator.ValidatedClaims{CustomClaims: &CustomClaims{ClientID: client}}
		claims.RegisteredClaims.Issuer = "https://" + token + "/"
		claims.RegisteredClaims.Subject = "auth0|rider"
		return claims, nil
	}
	app.Get("/owner", loginMiddleware(validate, "", &client), func(c *fiber.Ctx) error {
		return c.SendString(c.Locals("account_issuer").(string) + c.Locals("account_userid").(string))
	})
	for _, domain := range []string{"travigo.uk.auth0.com", "auth.travigo.app"} {
		req := httptest.NewRequest("GET", "/owner", nil)
		req.Header.Set("Authorization", "Bearer "+domain)
		res, err := app.Test(req)
		require.NoError(t, err)
		defer res.Body.Close()
		require.Equal(t, 200, res.StatusCode)
		got, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		require.Equal(t, canonical+"auth0|rider", string(got))
	}
}

func TestHealthBypassesAuthentication(t *testing.T) {
	deny := func(c *fiber.Ctx) error { return c.SendStatus(401) }
	res, err := newServer(deny, deny).Test(httptest.NewRequest("GET", "/health", nil))
	require.NoError(t, err)
	defer res.Body.Close()
	require.Equal(t, 200, res.StatusCode)
}

func TestRequestContextCancelledAfterHandler(t *testing.T) {
	deny := func(c *fiber.Ctx) error { return c.SendStatus(401) }
	app := newServer(deny, deny)
	var ctx context.Context
	app.Get("/context-test", func(c *fiber.Ctx) error {
		ctx = c.UserContext()
		return ctx.Err()
	})

	res, err := app.Test(httptest.NewRequest("GET", "/context-test", nil))
	require.NoError(t, err)
	defer res.Body.Close()
	require.Equal(t, fiber.StatusOK, res.StatusCode)
	require.NotNil(t, ctx)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
}
