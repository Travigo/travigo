package routes

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataaggregator"
	"github.com/travigo/travigo/pkg/dataaggregator/query"
	"github.com/travigo/travigo/pkg/departuregraph"
	"github.com/travigo/travigo/pkg/developerapi"
)

func PlannerRouter(router fiber.Router) {
	developerapi.Get(router, "/:origin/:destination", "planner.plan", getPlanBetweenStops)
}

func getPlanBetweenStops(c *fiber.Ctx) error {
	originIdentifier, err := url.PathUnescape(c.Params("origin"))
	if err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"field": "origin", "error": "origin path encoding is invalid"})
	}
	destinationIdentifier, err := url.PathUnescape(c.Params("destination"))
	if err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"field": "destination", "error": "destination path encoding is invalid"})
	}

	count, err := parsePlannerIntQuery(c, "count", "5")
	if err != nil {
		c.SendStatus(fiber.StatusBadRequest)
		return c.JSON(fiber.Map{
			"error": "Parameter count should be an integer",
		})
	}

	order := c.Query("order", "recommended")
	if order != "recommended" && order != "earliest" {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Parameter order should be recommended or earliest"})
	}

	maxChanges, err := parsePlannerIntQuery(c, "max_changes", "3")
	if err != nil {
		c.SendStatus(fiber.StatusBadRequest)
		return c.JSON(fiber.Map{
			"error": "Parameter max_changes should be an integer",
		})
	}

	maxTransferDistanceMetres, err := parsePlannerIntQuery(c, "max_transfer_distance_metres", "1000")
	if err != nil {
		c.SendStatus(fiber.StatusBadRequest)
		return c.JSON(fiber.Map{
			"error": "Parameter max_transfer_distance_metres should be an integer",
		})
	}

	maxJourneyDurationMinutes, err := parsePlannerIntQuery(c, "max_journey_duration_minutes", "720")
	if err != nil {
		c.SendStatus(fiber.StatusBadRequest)
		return c.JSON(fiber.Map{
			"error": "Parameter max_journey_duration_minutes should be an integer",
		})
	}

	originLocationStopCount, err := parsePlannerIntQuery(c, "origin_location_stop_count", "12")
	if err != nil {
		c.SendStatus(fiber.StatusBadRequest)
		return c.JSON(fiber.Map{
			"error": "Parameter origin_location_stop_count should be an integer",
		})
	}

	maxExpandedLabels, err := parsePlannerIntQuery(c, "max_expanded_labels", "200000")
	if err != nil {
		c.SendStatus(fiber.StatusBadRequest)
		return c.JSON(fiber.Map{
			"error": "Parameter max_expanded_labels should be an integer",
		})
	}

	maxSearchSeconds, err := parsePlannerIntQuery(c, "max_search_seconds", "16")
	if err != nil {
		c.SendStatus(fiber.StatusBadRequest)
		return c.JSON(fiber.Map{
			"error": "Parameter max_search_seconds should be an integer",
		})
	}
	includeFares, err := strconv.ParseBool(c.Query("include_fares", "false"))
	if err != nil {
		c.SendStatus(fiber.StatusBadRequest)
		return c.JSON(fiber.Map{"error": "Parameter include_fares should be a boolean"})
	}
	var fareAge *int
	if ageValue := strings.TrimSpace(c.Query("fare_age")); ageValue != "" {
		age, parseErr := strconv.Atoi(ageValue)
		if parseErr != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Parameter fare_age should be an integer between 0 and 120"})
		}
		fareAge = &age
	}
	var fareCards []ctdf.FareCardSelection
	if cardsValue := strings.TrimSpace(c.Query("fare_cards")); cardsValue != "" {
		if err := json.Unmarshal([]byte(cardsValue), &fareCards); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Parameter fare_cards should be a JSON array of card selections"})
		}
	}
	if err := (ctdf.UserFareProfile{Age: fareAge, DiscountCards: fareCards}).Validate(); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
	}

	startDateTimeString := c.Query("datetime")
	var arrivalBy time.Time
	if raw := c.Query("arrive_by"); raw != "" {
		arrivalBy, err = time.Parse(time.RFC3339, raw)
		if err != nil || arrivalBy.IsZero() || startDateTimeString != "" || maxJourneyDurationMinutes < 1 || maxJourneyDurationMinutes > 1440 {
			return c.Status(400).JSON(fiber.Map{"error": "Use arrive_by with an RFC3339 timestamp, no datetime and a duration of 1 to 1440 minutes"})
		}
	}
	var excluded []string
	if ref := strings.TrimSpace(c.Query("exclude_journey")); ref != "" {
		if len(ref) > 512 {
			return c.Status(400).JSON(fiber.Map{"error": "Invalid excluded journey"})
		}
		excluded = []string{ref}
	}

	returnAt, returnBy, err := plannerReturnTimes(c.Query("return_datetime"), c.Query("return_arrive_by"))
	if err != nil {
		return c.Status(400).JSON(fiber.Map{"error": err.Error()})
	}
	if (!returnAt.IsZero() || !returnBy.IsZero()) && count > 5 {
		return c.Status(400).JSON(fiber.Map{"error": "Request at most 5 plans per direction for return journeys."})
	}
	if !returnBy.IsZero() && (maxJourneyDurationMinutes < 1 || maxJourneyDurationMinutes > 1440) {
		return c.Status(400).JSON(fiber.Map{"error": "Use max_journey_duration_minutes between 1 and 1440 with return_arrive_by."})
	}

	// Get stops
	var originStop *ctdf.Stop
	var originLocation *ctdf.Location
	originLocation, originIsCoordinate, err := parsePlannerCoordinate(originIdentifier)
	if err != nil {
		c.SendStatus(fiber.StatusBadRequest)
		return c.JSON(fiber.Map{
			"field": "origin",
			"error": err.Error(),
		})
	}
	if !originIsCoordinate {
		originStop, err = dataaggregator.Lookup[*ctdf.Stop](query.Stop{
			Identifier: originIdentifier,
		})
		if err != nil {
			c.SendStatus(fiber.StatusNotFound)
			return c.JSON(fiber.Map{
				"field": "origin",
				"error": err.Error(),
			})
		}
	}
	var destinationStop *ctdf.Stop
	var destinationLocation *ctdf.Location
	destinationLocation, destinationIsCoordinate, err := parsePlannerCoordinate(destinationIdentifier)
	if err != nil {
		c.SendStatus(fiber.StatusBadRequest)
		return c.JSON(fiber.Map{
			"field": "destination",
			"error": err.Error(),
		})
	}
	if !destinationIsCoordinate {
		destinationStop, err = dataaggregator.Lookup[*ctdf.Stop](query.Stop{
			Identifier: destinationIdentifier,
		})
		if err != nil {
			c.SendStatus(fiber.StatusNotFound)
			return c.JSON(fiber.Map{
				"field": "destination",
				"error": err.Error(),
			})
		}
	}

	// Get start time
	var startDateTime time.Time
	if startDateTimeString == "" {
		startDateTime = time.Now()
	} else {
		startDateTime, err = time.Parse(time.RFC3339, startDateTimeString)

		if err != nil {
			c.SendStatus(fiber.StatusBadRequest)
			return c.JSON(fiber.Map{
				"error":    "Parameter datetime should be an RFS3339/ISO8601 datetime",
				"detailed": err,
			})
		}
	}

	if arrivalBy.IsZero() && ((!returnAt.IsZero() && !returnAt.After(startDateTime)) || (!returnBy.IsZero() && !returnBy.After(startDateTime))) {
		return c.Status(400).JSON(fiber.Map{"error": "Choose a return time after the outward departure."})
	}

	// Do the lookup
	var journeyPlans *ctdf.JourneyPlanResults

	journeyPlans, err = dataaggregator.Lookup[*ctdf.JourneyPlanResults](query.JourneyPlan{
		Context:                   c.UserContext(),
		OriginStop:                originStop,
		OriginLocation:            originLocation,
		DestinationStop:           destinationStop,
		DestinationLocation:       destinationLocation,
		Count:                     count,
		EarliestArrival:           order == "earliest",
		IncludeFares:              includeFares,
		FareRider:                 strings.TrimSpace(c.Query("fare_rider")),
		FareMedia:                 strings.TrimSpace(c.Query("fare_media")),
		FareAge:                   fareAge,
		FareCards:                 fareCards,
		StartDateTime:             startDateTime,
		ArrivalByDateTime:         arrivalBy,
		ReturnDateTime:            returnAt,
		ReturnArrivalBy:           returnBy,
		ExcludedJourneyRefs:       excluded,
		MaxChanges:                maxChanges,
		MaxTransferDistanceMetres: maxTransferDistanceMetres,
		MaxJourneyDuration:        time.Duration(maxJourneyDurationMinutes) * time.Minute,
		OriginLocationStopCount:   originLocationStopCount,
		MaxExpandedLabels:         maxExpandedLabels,
		MaxSearchDuration:         time.Duration(maxSearchSeconds) * time.Second,
	})
	if err != nil {
		status := fiber.StatusInternalServerError
		if errors.Is(err, departuregraph.ErrServiceUnavailable) {
			status = fiber.StatusServiceUnavailable
		}
		c.SendStatus(status)
		return c.JSON(fiber.Map{
			"error": err.Error(),
		})
	}

	preparePlannerFares(journeyPlans)
	if c.Query("view") == "web" {
		// Both directions use the same stops, operators and services.
		all := *journeyPlans
		if len(all.ReturnJourneyPlans) > 0 {
			all.JourneyPlans = slices.Concat(all.JourneyPlans, all.ReturnJourneyPlans)
		}
		hydratePlannerReferences(c.UserContext(), &all)
		if c.QueryBool("include_performance") {
			plannerPerformance(c.UserContext(), all.JourneyPlans, time.Now())
		}
		n := len(journeyPlans.JourneyPlans)
		journeyPlans.JourneyPlans, journeyPlans.ReturnJourneyPlans = all.JourneyPlans[:n:n], all.JourneyPlans[n:]
	}

	reducedJourneyPlans, marshalErr := marshalWithSheriffView(c, journeyPlans, []string{"basic"}, sheriffViews{
		"web": {"web-planner"},
	})
	if marshalErr != nil {
		return sheriffViewError(c, marshalErr)
	}

	return c.JSON(reducedJourneyPlans)
}

// Enforce the same invariant for every planner view and source. The client
// may show complete component fares when the whole journey is unpriced.
func preparePlannerFares(plans *ctdf.JourneyPlanResults) {
	if plans == nil {
		return
	}
	prepare := func(q *ctdf.FareQuote) {
		if q == nil {
			return
		}
		if q.Certainty == ctdf.FareCertaintyPartial || q.Certainty == ctdf.FareCertaintyUnavailable {
			q.Price = nil
			q.Alternatives = nil
		}
		for j := range q.Components {
			c := &q.Components[j]
			if c.Certainty == ctdf.FareCertaintyPartial || c.Certainty == ctdf.FareCertaintyUnavailable {
				c.Price = nil
				c.Alternatives = nil
			}
		}
	}
	for _, p := range plans.JourneyPlans {
		prepare(p.Fare)
	}
	for _, p := range plans.ReturnJourneyPlans {
		prepare(p.Fare)
	}
	for _, p := range plans.RoundTrips {
		prepare(p.Fare)
	}
}

func parsePlannerIntQuery(c *fiber.Ctx, key string, defaultValue string) (int, error) {
	return strconv.Atoi(c.Query(key, defaultValue))
}

func parsePlannerCoordinate(value string) (*ctdf.Location, bool, error) {
	value = strings.TrimSpace(value)
	if !strings.Contains(value, ",") {
		return nil, false, nil
	}

	parts := strings.Split(value, ",")
	if len(parts) != 2 {
		return nil, true, fmt.Errorf("origin coordinates must be formatted as lon,lat")
	}

	lon, err := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
	if err != nil {
		return nil, true, fmt.Errorf("origin longitude must be a number")
	}
	lat, err := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
	if err != nil {
		return nil, true, fmt.Errorf("origin latitude must be a number")
	}
	if math.IsNaN(lon) || math.IsInf(lon, 0) || lon < -180 || lon > 180 {
		return nil, true, fmt.Errorf("origin longitude must be between -180 and 180")
	}
	if math.IsNaN(lat) || math.IsInf(lat, 0) || lat < -90 || lat > 90 {
		return nil, true, fmt.Errorf("origin latitude must be between -90 and 90")
	}

	return &ctdf.Location{
		Type:        "Point",
		Coordinates: []float64{lon, lat},
	}, true, nil
}

func plannerReturnTimes(depart, arrive string) (time.Time, time.Time, error) {
	var at, by time.Time
	if depart == "" && arrive == "" {
		return at, by, nil
	}
	if depart == "" {
		by, _ = time.Parse(time.RFC3339, arrive)
	} else if arrive == "" {
		at, _ = time.Parse(time.RFC3339, depart)
	}
	if at.IsZero() && by.IsZero() {
		return at, by, fmt.Errorf("Use either return_datetime or return_arrive_by with an RFC3339 timestamp.")
	}
	return at, by, nil
}
