package routes

import (
	"errors"
	"strconv"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/stats"
)

const maxRealtimeJourneyDailySnapshotLimit = 366

// RealtimeJourneyDailyRoute returns daily service-level distinct journey-run
// counts by service date. The default response covers the latest 30 dates.
func RealtimeJourneyDailyRoute(c *fiber.Ctx) error {
	today := time.Now().UTC()
	from := c.Query("from")
	to := c.Query("to")
	if to == "" {
		to = today.Format(ctdf.YearMonthDayFormat)
	}
	toDate, err := time.Parse(ctdf.YearMonthDayFormat, to)
	if err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "to must use YYYY-MM-DD"})
	}
	if from == "" {
		from = toDate.AddDate(0, 0, -29).Format(ctdf.YearMonthDayFormat)
	}
	fromDate, err := time.Parse(ctdf.YearMonthDayFormat, from)
	if err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "from must use YYYY-MM-DD"})
	}
	if fromDate.After(toDate) {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "from must be on or before to"})
	}

	limit := int64(30)
	if limitValue := c.Query("limit"); limitValue != "" {
		parsedLimit, err := strconv.ParseInt(limitValue, 10, 64)
		if err != nil || parsedLimit < 1 || parsedLimit > maxRealtimeJourneyDailySnapshotLimit {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "limit must be between 1 and 366"})
		}
		limit = parsedLimit
	}

	snapshots, err := stats.GetRealtimeJourneyDailySnapshots(c.UserContext(), from, to, c.Query("serviceid"), limit)
	if errors.Is(err, stats.ErrRealtimeJourneyDailyResponseTooLarge) {
		return c.Status(fiber.StatusRequestEntityTooLarge).JSON(fiber.Map{"error": "choose a shorter date range or specify serviceid"})
	}
	if err != nil {
		log.Error().Err(err).Msg("Failed to read daily realtime journey stats")
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "failed to read daily realtime journey stats"})
	}
	return c.JSON(snapshots)
}
