package routes

import (
	"strconv"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/stats"
)

const (
	defaultRealtimeJourneyPerformanceLimit = 25
	maxRealtimeJourneyPerformanceLimit     = 100
	maxRealtimeJourneyPerformanceDays      = 7
)

// RealtimeJourneyPerformanceRoute returns terminal punctuality by evidence class
// and the observed stop events for a service.
func RealtimeJourneyPerformanceRoute(c *fiber.Ctx) error {
	serviceID := c.Query("serviceid")
	journeyID := c.Query("journeyid")
	if (serviceID == "") == (journeyID == "") {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "specify exactly one of serviceid or journeyid"})
	}

	to := c.Query("to")
	if to == "" {
		serviceTimezone, err := stats.GetRealtimeJourneyPerformanceTimezone(c.UserContext(), serviceID, journeyID)
		if err != nil {
			log.Error().Err(err).Str("service", serviceID).Str("journey", journeyID).Msg("Failed to resolve journey service timezone")
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "failed to resolve journey service timezone"})
		}
		location := time.UTC
		if serviceTimezone != "" {
			if loaded, err := time.LoadLocation(serviceTimezone); err == nil {
				location = loaded
			}
		}
		to = time.Now().In(location).Format(ctdf.YearMonthDayFormat)
	}
	toDate, err := time.Parse(ctdf.YearMonthDayFormat, to)
	if err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "to must use YYYY-MM-DD"})
	}
	from := c.Query("from")
	if from == "" {
		from = toDate.AddDate(0, 0, -(maxRealtimeJourneyPerformanceDays - 1)).Format(ctdf.YearMonthDayFormat)
	}
	fromDate, err := time.Parse(ctdf.YearMonthDayFormat, from)
	if err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "from must use YYYY-MM-DD"})
	}
	if fromDate.After(toDate) {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "from must be on or before to"})
	}
	if toDate.Sub(fromDate) >= maxRealtimeJourneyPerformanceDays*24*time.Hour {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "date range cannot exceed 7 days"})
	}

	limit := int64(defaultRealtimeJourneyPerformanceLimit)
	if limitValue := c.Query("limit"); limitValue != "" {
		parsedLimit, err := strconv.ParseInt(limitValue, 10, 64)
		if err != nil || parsedLimit < 1 || parsedLimit > maxRealtimeJourneyPerformanceLimit {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "limit must be between 1 and 100"})
		}
		limit = parsedLimit
	}

	performance, err := stats.GetRealtimeJourneyPerformance(c.UserContext(), serviceID, journeyID, from, to, limit)
	if err != nil {
		log.Error().Err(err).Str("service", serviceID).Str("journey", journeyID).Msg("Failed to read realtime journey performance")
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "failed to read realtime journey performance"})
	}
	return c.JSON(performance)
}
