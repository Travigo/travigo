package routes

import (
	"fmt"

	"github.com/gofiber/fiber/v2"
	"github.com/liip/sheriff"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataaggregator"
	"github.com/travigo/travigo/pkg/dataaggregator/query"
	"github.com/travigo/travigo/pkg/developerapi"
)

func OperatorGroupsRouter(router fiber.Router) {
	developerapi.Get(router, "/:identifier", "operator_groups.get", getOperatorGroup)
}

func getOperatorGroup(c *fiber.Ctx) error {
	identifier := c.Params("identifier")

	var operatorGroup *ctdf.OperatorGroup
	operatorGroup, err := dataaggregator.Lookup[*ctdf.OperatorGroup](query.OperatorGroup{
		Identifier: identifier,
	})

	if err != nil {
		return referenceLookupError(c, err)
	} else {
		if err := operatorGroup.GetReferences(); err != nil {
			return fiber.ErrServiceUnavailable
		}
		if c.Query("view") == "web" {
			reduced, marshalErr := sheriff.Marshal(&sheriff.Options{Groups: []string{"web-operator-group"}}, operatorGroup)
			if marshalErr != nil {
				return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": marshalErr.Error()})
			}
			return c.JSON(reduced)
		}
		if c.Query("view") != "" {
			return sheriffViewError(c, fmt.Errorf("unsupported view %q", c.Query("view")))
		}
		return c.JSON(operatorGroup)
	}
}
