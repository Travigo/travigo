package routes

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/gofiber/fiber/v2"
	"github.com/liip/sheriff"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataaggregator"
	"github.com/travigo/travigo/pkg/dataaggregator/query"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/developerapi"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

type operatorRegions struct {
	Name      string
	Operators []interface{}
}

func OperatorsRouter(router fiber.Router) {
	developerapi.Get(router, "/", "operators.list", listOperators)
	developerapi.Get(router, "/:identifier", "operators.get", getOperator)
	developerapi.Get(router, "/:identifier/services", "operators.services", getOperatorServices)
}

func listOperators(c *fiber.Ctx) error {
	if err := validateSheriffView(c, sheriffViews{"web": {"web-operator-list"}}); err != nil {
		return sheriffViewError(c, err)
	}

	regions := map[string]string{
		"UK:REGION:LONDON":       "London",
		"UK:REGION:SOUTHWEST":    "South West England",
		"UK:REGION:WESTMIDLANDS": "West Midlands",
		"UK:REGION:WALES":        "Wales",
		"UK:REGION:YORKSHIRE":    "Yorkshire",
		"UK:REGION:NORTHWEST":    "North West England",
		"UK:REGION:NORTHEAST":    "North East England",
		"UK:REGION:SCOTLAND":     "Scotland",
		"UK:REGION:SOUTHEAST":    "South East England",
		"UK:REGION:EASTANGLIA":   "East Anglia",
		"UK:REGION:EASTMIDLANDS": "East Midlands",
		// "UK:REGION:NORTHERNIRELAND": "Northern Ireland",
	}
	regionOperators := map[string]*operatorRegions{} //[]*ctdf.Operator{}
	// The below query can return the same operator many times
	// this map allows us to efficiently check if we've already added operator to a region
	operatorInRegionCheck := map[string]map[string]bool{} // REGION OPERATOR BOOL
	for key, name := range regions {
		regionOperators[key] = &operatorRegions{
			Name:      name,
			Operators: []interface{}{},
		}
		operatorInRegionCheck[key] = map[string]bool{}
	}

	operatorsCollection := database.GetCollection("operators")
	servicesCollection := database.GetCollection("services")

	operatorNames, err := servicesCollection.Distinct(c.UserContext(), "operatorref", bson.D{})
	if err != nil {
		return fiber.ErrServiceUnavailable
	}
	operators, err := operatorsCollection.Find(c.UserContext(), bson.M{"otheridentifiers": bson.M{"$in": operatorNames}})
	if err != nil {
		return fiber.ErrServiceUnavailable
	}
	defer operators.Close(c.UserContext())
	for operators.Next(c.UserContext()) {
		var operator *ctdf.Operator
		if err := operators.Decode(&operator); err != nil {
			return fiber.ErrServiceUnavailable
		}

		for _, region := range operator.Regions {

			if regionOperators[region] != nil && !operatorInRegionCheck[region][operator.PrimaryIdentifier] {
				reducedOperator, marshalErr := marshalWithSheriffView(c, operator, []string{"basic"}, sheriffViews{
					"web": {"web-operator-list"},
				})
				if marshalErr != nil {
					return sheriffViewError(c, marshalErr)
				}

				regionOperators[region].Operators = append(regionOperators[region].Operators, reducedOperator)
				operatorInRegionCheck[region][operator.PrimaryIdentifier] = true
			}
		}
	}

	if operators.Err() != nil {
		return fiber.ErrServiceUnavailable
	}
	// Alphabetically sort operators by name
	// Code is a bit vom
	for _, operatorRegion := range regionOperators {
		sort.SliceStable(operatorRegion.Operators, func(i, j int) bool {
			return strings.Compare(
				operatorRegion.Operators[i].(map[string]interface{})["PrimaryName"].(string),
				operatorRegion.Operators[j].(map[string]interface{})["PrimaryName"].(string)) < 0
		})
	}

	return c.JSON(regionOperators)
}

func getOperator(c *fiber.Ctx) error {
	identifier := c.Params("identifier")

	operator, err := getOperatorById(identifier)

	if err != nil {
		return referenceLookupError(c, err)
	} else {
		if err := operator.GetReferences(); err != nil {
			return fiber.ErrServiceUnavailable
		}

		reducedOperator, marshalErr := marshalWithSheriffView(c, operator, []string{"basic", "detailed"}, sheriffViews{
			"web": {"web-operator-detail"},
		})
		if marshalErr != nil {
			return sheriffViewError(c, marshalErr)
		}
		return c.JSON(reducedOperator)
	}
}

func getOperatorServices(c *fiber.Ctx) error {
	identifier := c.Params("identifier")

	operator, err := getOperatorById(identifier)

	if err != nil {
		return referenceLookupError(c, err)
	} else {
		var services []*ctdf.Service

		servicesCollection := database.GetCollection("services")
		cursor, err := servicesCollection.Find(c.UserContext(), bson.M{"operatorref": bson.M{"$in": operator.OtherIdentifiers}})

		if err != nil {
			return fiber.ErrServiceUnavailable
		}
		if err := cursor.All(c.UserContext(), &services); err != nil {
			return fiber.ErrServiceUnavailable
		}
		if c.Query("view") == "web" {
			reducedServices, marshalErr := sheriff.Marshal(&sheriff.Options{Groups: []string{"web-service-summary"}}, services)
			if marshalErr != nil {
				return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": marshalErr.Error()})
			}
			return c.JSON(reducedServices)
		}
		if c.Query("view") != "" {
			return sheriffViewError(c, fmt.Errorf("unsupported view %q", c.Query("view")))
		}
		return c.JSON(services)
	}
}

func getOperatorById(identifier string) (*ctdf.Operator, error) {
	var operator *ctdf.Operator
	operator, err := dataaggregator.Lookup[*ctdf.Operator](query.Operator{
		AnyIdentifier: identifier,
	})

	return operator, err
}

func referenceLookupError(c *fiber.Ctx, err error) error {
	if errors.Is(err, mongo.ErrNoDocuments) {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Record not found"})
	}
	return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{"error": "Lookup unavailable"})
}
