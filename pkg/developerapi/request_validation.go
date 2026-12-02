package developerapi

import (
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gofiber/fiber/v2"
)

func validatePublicRequest(c *fiber.Ctx, operation *operationPolicy) error {
	segments := splitPath(c.Path())
	args := c.Context().QueryArgs()
	switch operation.ID {
	case "stops.search":
		name := c.Query("name")
		if strings.TrimSpace(name) == "" || utf8.RuneCountInString(name) > 100 {
			return fmt.Errorf("name is required and must be at most 100 characters")
		}
		if err := validateView(c, "web"); err != nil {
			return err
		}
		if args.Has("isllm") {
			return fmt.Errorf("isllm is not available to developer API keys")
		}
		transportTypes := append(args.PeekMulti("transport_type"), args.PeekMulti("transporttype")...)
		count := 0
		for _, value := range transportTypes {
			for _, transportType := range strings.Split(string(value), ",") {
				if strings.TrimSpace(transportType) == "" || utf8.RuneCountInString(strings.TrimSpace(transportType)) > 32 {
					return fmt.Errorf("transport types must contain 1 to 32 characters")
				}
				count++
			}
		}
		if count > 10 {
			return fmt.Errorf("at most 10 transport types may be selected")
		}
	case "stops.get":
		if args.Has("isllm") {
			return fmt.Errorf("isllm is not available to developer API keys")
		}
		if err := validateView(c, "summary", "detail"); err != nil {
			return err
		}
	case "stops.departures", "stops.arrivals":
		if args.Has("isllm") {
			return fmt.Errorf("isllm is not available to developer API keys")
		}
		if err := validateView(c, "compact"); err != nil {
			return err
		}
		if args.Has("count") {
			parsed, err := strconv.Atoi(c.Query("count"))
			if err != nil || parsed < 1 || parsed > 100 {
				return fmt.Errorf("count must be between 1 and 100")
			}
		}
		if args.Has("pagination") || args.Has("cursor") {
			return fmt.Errorf("board pagination is not supported")
		}
		if args.Has("datetime") {
			if _, err := time.Parse(time.RFC3339, c.Query("datetime")); err != nil {
				return fmt.Errorf("datetime must be an RFC3339 timestamp")
			}
		}
	case "journeys.get":
		if err := validateView(c, "web"); err != nil {
			return err
		}
		if args.Has("realtime_only") {
			realtimeOnly, err := strconv.ParseBool(c.Query("realtime_only"))
			if err != nil {
				return fmt.Errorf("realtime_only must be a boolean")
			}
			if realtimeOnly {
				return fmt.Errorf("realtime_only is not available in the initial developer contract")
			}
		}
		if args.Has("path_format") && c.Query("path_format") != "calls" {
			return fmt.Errorf("path_format must be calls")
		}
		if args.Has("date") {
			if _, err := time.Parse("2006-01-02", c.Query("date")); err != nil {
				return fmt.Errorf("date must be an ISO 8601 calendar date (YYYY-MM-DD)")
			}
		}
	case "realtime_journeys.get":
		if value := c.Query("path_format"); value != "" && value != "calls" {
			return fmt.Errorf("path_format is not available in the initial developer contract")
		}
	case "service_alerts.stop", "service_alerts.matching":
		if err := validateView(c, "web"); err != nil {
			return err
		}
		if operation.ID == "service_alerts.matching" {
			identifiers, err := url.PathUnescape(segments[len(segments)-1])
			if err != nil {
				return fmt.Errorf("matching identifiers are invalid")
			}
			ids := strings.Split(identifiers, ",")
			if len(ids) > 50 {
				return fmt.Errorf("at most 50 identifiers may be matched")
			}
			for _, id := range ids {
				if strings.TrimSpace(id) == "" || len(id) > 128 {
					return fmt.Errorf("matching identifiers must contain 1 to 128 characters")
				}
			}
		}
	case "services.get", "operators.get":
		if err := validateView(c, "web"); err != nil {
			return err
		}
	case "planner.plan":
		for _, name := range []string{"max_changes", "max_transfer_distance_metres", "max_journey_duration_minutes", "origin_location_stop_count", "max_expanded_labels", "max_search_seconds", "view", "include_fares", "fare_age", "fare_cards", "fare_rider", "fare_media"} {
			if args.Has(name) {
				return fmt.Errorf("%s is not available in the initial developer contract", name)
			}
		}
		if args.Has("datetime") {
			if _, err := time.Parse(time.RFC3339, c.Query("datetime")); err != nil {
				return fmt.Errorf("datetime must be an RFC3339 timestamp")
			}
		}
		for _, endpoint := range []string{"origin", "destination"} {
			value, ok := pathParameter(c.Path(), operation.Template, endpoint)
			if !ok {
				return fmt.Errorf("%s is missing", endpoint)
			}
			if err := validateEncodedPlannerEndpoint(value); err != nil {
				return fmt.Errorf("%s: %w", endpoint, err)
			}
		}
		count := 5
		if value := c.Query("count"); value != "" {
			parsed, err := strconv.Atoi(value)
			if err != nil || parsed < 1 || parsed > 5 {
				return fmt.Errorf("count must be between 1 and 5")
			}
			count = parsed
		}
		args.Set("count", strconv.Itoa(count))
		args.Set("max_changes", "3")
		args.Set("max_transfer_distance_metres", "1000")
		args.Set("max_journey_duration_minutes", "720")
		args.Set("origin_location_stop_count", "8")
		args.Set("max_expanded_labels", "50000")
		args.Set("max_search_seconds", "5")
	}
	return nil
}

func validatePlannerEndpoint(value string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return fmt.Errorf("must not be empty")
	}
	if !strings.Contains(value, ",") {
		return nil
	}
	coordinates := strings.Split(value, ",")
	if len(coordinates) != 2 {
		return fmt.Errorf("coordinates must be formatted as lon,lat")
	}
	longitude, err := strconv.ParseFloat(strings.TrimSpace(coordinates[0]), 64)
	if err != nil || math.IsNaN(longitude) || math.IsInf(longitude, 0) || longitude < -180 || longitude > 180 {
		return fmt.Errorf("longitude must be a number between -180 and 180")
	}
	latitude, err := strconv.ParseFloat(strings.TrimSpace(coordinates[1]), 64)
	if err != nil || math.IsNaN(latitude) || math.IsInf(latitude, 0) || latitude < -90 || latitude > 90 {
		return fmt.Errorf("latitude must be a number between -90 and 90")
	}
	return nil
}

func validateEncodedPlannerEndpoint(value string) error {
	decoded, err := url.PathUnescape(value)
	if err != nil {
		return fmt.Errorf("must use valid URL path encoding")
	}
	return validatePlannerEndpoint(decoded)
}

func validateView(c *fiber.Ctx, allowed ...string) error {
	view := c.Query("view")
	if view == "" {
		return nil
	}
	for _, candidate := range allowed {
		if view == candidate {
			return nil
		}
	}
	return fmt.Errorf("view %q is not supported for this operation", view)
}
