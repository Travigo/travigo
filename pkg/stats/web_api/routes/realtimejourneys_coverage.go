package routes

import (
	"context"
	"errors"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/stats"
)

// RealtimeJourneyCoverageRoute reports the share of scheduled journeys with
// realtime information for a recent service date and one service or operator.
func RealtimeJourneyCoverageRoute(c *fiber.Ctx) error {
	serviceID := c.Query("serviceid")
	operatorID := c.Query("operatorid")
	if (serviceID == "") == (operatorID == "") {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "specify exactly one of serviceid or operatorid"})
	}

	date := c.Query("date")
	if date == "" {
		date = time.Now().UTC().Format(ctdf.YearMonthDayFormat)
	}
	if _, err := time.Parse(ctdf.YearMonthDayFormat, date); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "date must use YYYY-MM-DD"})
	}

	ctx, cancel := context.WithTimeout(c.UserContext(), 10*time.Second)
	defer cancel()
	coverage, err := stats.GetRealtimeJourneyCoverage(ctx, date, serviceID, operatorID)
	if errors.Is(err, stats.ErrRealtimeJourneyCoverageNotFound) {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": err.Error()})
	}
	if err != nil {
		log.Error().Err(err).Str("date", date).Msg("Failed to calculate realtime journey coverage")
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "failed to calculate realtime journey coverage"})
	}
	return c.JSON(coverage)
}
