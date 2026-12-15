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
// realtime information for a service date or the previous three completed UTC dates and one service or operator.
func RealtimeJourneyCoverageRoute(c *fiber.Ctx) error {
	serviceID := c.Query("serviceid")
	operatorID := c.Query("operatorid")
	if (serviceID == "") == (operatorID == "") {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "specify exactly one of serviceid or operatorid"})
	}

	date, period := c.Query("date"), c.Query("period")
	ctx, cancel := context.WithTimeout(c.UserContext(), 10*time.Second)
	defer cancel()
	var coverage any
	var err error
	switch {
	case period == "live" && date == "":
		coverage, err = stats.LiveJourneyCoverage(ctx, time.Now(), serviceID, operatorID)
	case period == "previous3days" && date == "":
		coverage, err = stats.PreviousJourneyCoverage(ctx, time.Now(), serviceID, operatorID)
	case period == "":
		if date == "" {
			date = time.Now().UTC().Format(ctdf.YearMonthDayFormat)
		}
		if _, err := time.Parse(ctdf.YearMonthDayFormat, date); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "date must use YYYY-MM-DD"})
		}
		coverage, err = stats.GetRealtimeJourneyCoverage(ctx, date, serviceID, operatorID)
	default:
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "use date, period=live or period=previous3days"})
	}
	if errors.Is(err, stats.ErrRealtimeJourneyCoverageNotFound) {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": err.Error()})
	}
	if err != nil {
		log.Error().Err(err).Str("date", date).Msg("Failed to calculate realtime journey coverage")
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "failed to calculate realtime journey coverage"})
	}
	return c.JSON(coverage)
}
