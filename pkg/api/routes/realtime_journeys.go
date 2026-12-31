package routes

import (
	"context"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/developerapi"
	"github.com/travigo/travigo/pkg/realtime/realtimestore"
)

func RealtimeJourneysRouter(router fiber.Router) {
	developerapi.Get(router, "/", "realtime_journeys.list", listRealtimeJourney)
	developerapi.Get(router, "/:identifier", "realtime_journeys.get", getRealtimeJourney)
}

type realtimeJourneyMinimised struct {
	Journey struct {
		PrimaryIdentifier string

		Service *struct {
			// PrimaryIdentifier string `groups:"basic"`
			ServiceName string
		}

		Operator *struct {
			// PrimaryIdentifier string `groups:"basic"`
			PrimaryName string
		}

		DestinationDisplay string
	}

	VehicleLocation           ctdf.Location
	VehicleBearing            float64
	VehicleLocationObservedAt *time.Time `json:",omitempty"`
	VehicleLocationSource     string     `json:",omitempty"`
	VehicleLocationConfidence string     `json:",omitempty"`
}

func newRealtimeJourneyMinimised(realtimeJourney *ctdf.RealtimeJourney) realtimeJourneyMinimised {
	minimised := realtimeJourneyMinimised{}
	if realtimeJourney == nil {
		return minimised
	}

	minimised.VehicleLocation = realtimeJourney.VehicleLocation
	minimised.VehicleBearing = realtimeJourney.VehicleBearing
	minimised.VehicleLocationObservedAt = realtimeJourney.VehicleLocationObservedAt
	minimised.VehicleLocationSource = realtimeJourney.VehicleLocationSource
	minimised.VehicleLocationConfidence = realtimeJourney.VehicleLocationConfidence
	if realtimeJourney.Journey == nil {
		return minimised
	}

	minimised.Journey.PrimaryIdentifier = realtimeJourney.Journey.PrimaryIdentifier
	minimised.Journey.DestinationDisplay = realtimeJourney.Journey.DestinationDisplay
	if realtimeJourney.Journey.Service != nil {
		minimised.Journey.Service = &struct {
			ServiceName string
		}{ServiceName: realtimeJourney.Journey.Service.ServiceName}
	}
	if realtimeJourney.Journey.Operator != nil {
		minimised.Journey.Operator = &struct {
			PrimaryName string
		}{PrimaryName: realtimeJourney.Journey.Operator.PrimaryName}
	}

	return minimised
}

func listRealtimeJourney(c *fiber.Ctx) error {
	boundsQuery, err := getLocationQuery(c)
	if err != nil {
		c.SendStatus(fiber.StatusBadRequest)
		return c.JSON(fiber.Map{
			"error": err.Error(),
		})
	}

	var realtimeJourneys []realtimeJourneyMinimised

	realtimeJourneyResults, err := realtimestore.FindActiveWithinBounds(c.UserContext(), boundsQuery)
	if err != nil {
		log.Error().Err(err).Msg("Failed to query realtime journeys")
		c.SendStatus(fiber.StatusInternalServerError)
		return c.JSON(fiber.Map{
			"error": err.Error(),
		})
	}
	populateRealtimeJourneyListReferences(c.UserContext(), realtimeJourneyResults)

	for _, realtimeJourney := range realtimeJourneyResults {
		if realtimeJourney.IsActive() && realtimeJourney.Journey != nil {
			realtimeJourneys = append(realtimeJourneys, newRealtimeJourneyMinimised(realtimeJourney))
		}
	}

	c.JSON(realtimeJourneys)
	return nil
}

func populateRealtimeJourneyListReferences(ctx context.Context, realtimeJourneys []*ctdf.RealtimeJourney) {
	operatorRefs := map[string]struct{}{}
	serviceRefs := map[string]struct{}{}
	for _, realtimeJourney := range realtimeJourneys {
		if realtimeJourney == nil || realtimeJourney.Journey == nil {
			continue
		}
		if realtimeJourney.Journey.Operator == nil && realtimeJourney.Journey.OperatorRef != "" {
			operatorRefs[realtimeJourney.Journey.OperatorRef] = struct{}{}
		}
		if realtimeJourney.Journey.Service == nil && realtimeJourney.Journey.ServiceRef != "" {
			serviceRefs[realtimeJourney.Journey.ServiceRef] = struct{}{}
		}
	}

	operatorsByID := loadOperatorsByReferences(ctx, operatorRefs)
	servicesByID := loadServicesByReferences(ctx, serviceRefs)
	for _, realtimeJourney := range realtimeJourneys {
		if realtimeJourney == nil || realtimeJourney.Journey == nil {
			continue
		}
		if realtimeJourney.Journey.Operator == nil {
			realtimeJourney.Journey.Operator = operatorsByID[realtimeJourney.Journey.OperatorRef]
		}
		if realtimeJourney.Journey.Service == nil {
			realtimeJourney.Journey.Service = servicesByID[realtimeJourney.Journey.ServiceRef]
		}
	}
}

func getRealtimeJourney(c *fiber.Ctx) error {
	if err := validateJourneyPathFormat(c); err != nil {
		return sheriffViewError(c, err)
	}
	identifier := c.Params("identifier")

	realtimeJourney, err := realtimestore.FindByIdentifier(c.UserContext(), identifier)
	if err != nil {
		c.SendStatus(fiber.StatusNotFound)
		return c.JSON(fiber.Map{
			"error": err.Error(),
		})
	} else {
		if realtimeJourney.Journey != nil {
			realtimeJourney.Journey.GetTracks()
		}
		if c.Query("path_format") == "calls" {
			return c.JSON(realtimeJourney)
		}
		return c.JSON(legacyRealtimeJSON(realtimeJourney))
	}
}
