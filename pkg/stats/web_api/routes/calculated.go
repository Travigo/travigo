package routes

import (
	"github.com/gofiber/fiber/v2"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
)

func CalculatedRoute(c *fiber.Ctx) error {
	if view := c.Query("view"); view != "" && view != "web" {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "unsupported view"})
	}
	collection := database.GetCollection("stats")

	var statsRecords []bson.M
	cursor, err := collection.Find(c.UserContext(), bson.M{})
	if err != nil {
		return fiber.ErrServiceUnavailable
	}
	if err := cursor.All(c.UserContext(), &statsRecords); err != nil {
		return fiber.ErrServiceUnavailable
	}

	statsRecordsMap := map[string]bson.M{}
	for _, statsRecord := range statsRecords {
		statsType, ok := statsRecord["type"].(string)
		if !ok {
			return fiber.ErrInternalServerError
		}
		if c.Query("view") == "web" {
			delete(statsRecord, "_id")
			delete(statsRecord, "type")
		}
		statsRecordsMap[statsType] = statsRecord
	}

	return c.JSON(statsRecordsMap)
}
