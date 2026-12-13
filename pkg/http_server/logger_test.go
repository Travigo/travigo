package http_server

import (
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/stretchr/testify/require"
)

func TestLoggerPreservesHandlerErrors(t *testing.T) {
	app := fiber.New()
	app.Use(NewLogger())
	app.Get("/", func(c *fiber.Ctx) error { return fiber.ErrServiceUnavailable })
	res, err := app.Test(httptest.NewRequest("GET", "/", nil))
	require.NoError(t, err)
	defer res.Body.Close()
	require.Equal(t, 503, res.StatusCode)
	require.Equal(t, "/core/stops/[credential]", redactCredentialPath("/core/stops/trv%255Flive_secret"))
}
