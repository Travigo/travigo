package routes

import (
	"crypto/sha256"
	"fmt"
	"net/url"
	"strings"

	"github.com/gofiber/fiber/v2"
	"github.com/liip/sheriff"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataaggregator"
	"github.com/travigo/travigo/pkg/dataaggregator/query"
	"github.com/travigo/travigo/pkg/developerapi"
)

func ServiceAlertRouter(router fiber.Router) {
	developerapi.Get(router, "/matching/:identifier", "service_alerts.matching", getMatchingIdentifierServiceAlerts)
	developerapi.Get(router, "/stop/:identifier", "service_alerts.stop", getStopServiceAlerts)
}

func filterIdenticalServiceAlerts(serviceAlerts []*ctdf.ServiceAlert) []*ctdf.ServiceAlert {
	var serviceAlertsFiltered []*ctdf.ServiceAlert
	uniqueMap := make(map[string]bool)

	for _, serviceAlert := range serviceAlerts {
		serviceAlert.StripHTML()
		hash := sha256.New()

		hash.Write([]byte(serviceAlert.AlertType))
		hash.Write([]byte(serviceAlert.Title))
		hash.Write([]byte(serviceAlert.Text))

		key := fmt.Sprintf("%x", hash.Sum(nil))

		if !uniqueMap[key] {
			uniqueMap[key] = true
			serviceAlertsFiltered = append(serviceAlertsFiltered, serviceAlert)
		}
	}

	return serviceAlertsFiltered
}

func getMatchingIdentifierServiceAlerts(c *fiber.Ctx) error {
	identifier, err := url.PathUnescape(c.Params("identifier"))
	if err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid matching identifiers"})
	}

	var serviceAlerts []*ctdf.ServiceAlert
	serviceAlerts, err = dataaggregator.Lookup[[]*ctdf.ServiceAlert](query.ServiceAlertsForMatchingIdentifiers{
		MatchingIdentifiers: strings.Split(identifier, ","),
	})

	serviceAlertsFiltered := filterIdenticalServiceAlerts(serviceAlerts)

	if err != nil {
		c.SendStatus(404)
		return c.JSON(fiber.Map{
			"error": err.Error(),
		})
	} else {
		if c.Query("view") == "web" {
			reduced, marshalErr := sheriff.Marshal(&sheriff.Options{Groups: []string{"web-alert-matching"}}, serviceAlertsFiltered)
			if marshalErr != nil {
				return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": marshalErr.Error()})
			}
			return c.JSON(reduced)
		}
		if c.Query("view") != "" {
			return sheriffViewError(c, fmt.Errorf("unsupported view %q", c.Query("view")))
		}
		return c.JSON(serviceAlertsFiltered)
	}
}

func getStopServiceAlerts(c *fiber.Ctx) error {
	identifier := c.Params("identifier")

	// First get the stop
	var stop *ctdf.Stop
	stop, err := dataaggregator.Lookup[*ctdf.Stop](query.Stop{
		Identifier: identifier,
	})

	if err != nil {
		c.SendStatus(404)
		return c.JSON(fiber.Map{
			"error": err.Error(),
		})
	}

	// Get the services for that stop
	var services []*ctdf.Service
	services, err = dataaggregator.Lookup[[]*ctdf.Service](query.ServicesByStop{
		Stop: stop,
	})
	if err != nil {
		return stopServicesLookupError(c, err)
	}

	// setup query for disruptions
	matchingIdentifiers := []string{
		identifier,
	}

	for _, service := range services {
		matchingIdentifiers = append(matchingIdentifiers, service.PrimaryIdentifier)
	}

	var serviceAlerts []*ctdf.ServiceAlert
	serviceAlerts, err = dataaggregator.Lookup[[]*ctdf.ServiceAlert](query.ServiceAlertsForMatchingIdentifiers{
		MatchingIdentifiers: matchingIdentifiers,
	})

	serviceAlertsFiltered := filterIdenticalServiceAlerts(serviceAlerts)

	if err != nil {
		c.SendStatus(404)
		return c.JSON(fiber.Map{
			"error": err.Error(),
		})
	} else {
		if c.Query("view") == "web" {
			reduced, marshalErr := sheriff.Marshal(&sheriff.Options{Groups: []string{"web-alert"}}, serviceAlertsFiltered)
			if marshalErr != nil {
				return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": marshalErr.Error()})
			}
			return c.JSON(reduced)
		}
		if c.Query("view") != "" {
			return sheriffViewError(c, fmt.Errorf("unsupported view %q", c.Query("view")))
		}
		return c.JSON(serviceAlertsFiltered)
	}
}
