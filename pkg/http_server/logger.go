package http_server

import (
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/rs/zerolog/log"
)

func NewLogger() fiber.Handler {
	return func(c *fiber.Ctx) (err error) {
		startTime := time.Now()
		err = c.Next()

		msg := "HTTP Request"
		if err != nil {
			msg = err.Error()
			err = c.App().ErrorHandler(c, err)
		}

		code := c.Response().StatusCode()

		ipAddress := ""
		if remoteIP := c.Context().RemoteIP(); remoteIP != nil {
			ipAddress = remoteIP.String()
		}

		requestLogger := log.With().
			Int("status", code).
			Str("method", c.Method()).
			Str("path", redactCredentialPath(c.Path())).
			Str("ip", ipAddress).
			Str("latency", time.Since(startTime).String()).
			Str("user-agent", c.Get(fiber.HeaderUserAgent)).
			Logger()

		switch {
		case code >= fiber.StatusBadRequest && code < fiber.StatusInternalServerError:
			requestLogger.Warn().Msg(msg)
		case code >= http.StatusInternalServerError:
			requestLogger.Error().Msg(msg)
		default:
			requestLogger.Info().Msg(msg)
		}

		return err
	}
}

func redactCredentialPath(path string) string {
	segments := strings.Split(path, "/")
	for i, segment := range segments {
		candidate := segment
		for range 3 {
			if strings.Contains(strings.ToLower(candidate), "trv_live_") {
				segments[i] = "[credential]"
				break
			}
			decoded, err := url.PathUnescape(candidate)
			if err != nil || decoded == candidate {
				decoded, err = url.QueryUnescape(candidate)
			}
			if err != nil || decoded == candidate {
				break
			}
			candidate = decoded
		}
		if strings.Contains(strings.ToLower(candidate), "trv_live_") {
			segments[i] = "[credential]"
		}
	}
	return strings.Join(segments, "/")
}
