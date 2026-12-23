package routes

import (
	"github.com/gofiber/fiber/v2"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataaggregator"
	"github.com/travigo/travigo/pkg/dataaggregator/query"
	"github.com/travigo/travigo/pkg/developerapi"
)

func StopGroupsRouter(router fiber.Router) {
	developerapi.Get(router, "/:identifier", "stop_groups.get", getStopGroup)
}

func getStopGroup(c *fiber.Ctx) error {
	identifier := c.Params("identifier")

	var stopGroup *ctdf.StopGroup
	stopGroup, err := dataaggregator.Lookup[*ctdf.StopGroup](query.StopGroup{
		PrimaryIdentifier: identifier,
	})

	if err != nil {
		return referenceLookupError(c, err)
	} else {
		if err := stopGroup.GetStops(); err != nil {
			return fiber.ErrServiceUnavailable
		}
		return c.JSON(stopGroup)
	}
}
