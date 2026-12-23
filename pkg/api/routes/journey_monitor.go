package routes

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataaggregator/source/journeyplanner"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func JourneyMonitorRouter(r fiber.Router) {
	r.Get("/", activeTrip)
	r.Put("/", activeTrip)
	r.Delete("/", activeTrip)
}

func activeTrip(c *fiber.Ctx) error {
	c.Set("Cache-Control", "private, no-store")
	user := c.Locals("account_userid").(string)
	id := fmt.Sprintf("monitor-%x", sha256.Sum256([]byte(user)))
	ctx, cancel := context.WithTimeout(c.UserContext(), 8*time.Second)
	defer cancel()
	collection := database.GetCollection("user_journey_monitors")
	now := time.Now()
	filter := bson.M{"_id": id, "userid": user}
	var trip ctdf.JourneyMonitor
	switch c.Method() {
	case "DELETE":
		if _, err := collection.DeleteOne(ctx, filter); err != nil {
			return fiber.ErrServiceUnavailable
		}
		notifySubscriptionChange(id)
		return c.SendStatus(204)
	case "PUT":
		if err := c.BodyParser(&trip); err != nil {
			return fiber.ErrBadRequest
		}
		trip.ID, trip.UserID = id, user
		for key, value := range trip.Search {
			switch key {
			case "origin", "originType", "destination", "datetime", "timeMode", "readyAfter", "maxChanges", "maxWalking", "originTimezone", "destinationTimezone":
				if len(value) > 512 {
					return fiber.ErrBadRequest
				}
			default:
				delete(trip.Search, key)
			}
		}
	default:
		filter["expiresat"] = bson.M{"$gt": now}
		err := collection.FindOne(ctx, filter).Decode(&trip)
		if errors.Is(err, mongo.ErrNoDocuments) {
			return c.SendStatus(204)
		}
		if err != nil {
			return fiber.ErrServiceUnavailable
		}
	}
	legs, err := journeyplanner.MonitorStatus(ctx, trip.Legs, now)
	if errors.Is(err, journeyplanner.ErrInvalidTrip) {
		if c.Method() == "GET" {
			return c.JSON(fiber.Map{"unavailable": true, "legs": trip.Legs, "search": trip.Search, "expiresAt": trip.ExpiresAt})
		}
		return c.Status(422).JSON(fiber.Map{"error": err.Error()})
	}
	if err != nil {
		return fiber.ErrServiceUnavailable
	}
	if c.Method() == "PUT" {
		for i, leg := range legs {
			trip.Legs[i] = leg.MonitorLeg
		}
		end := legs[len(legs)-1].Arrival
		if end.Before(now) || end.After(now.Add(48*time.Hour)) {
			return c.Status(422).JSON(fiber.Map{"error": "Choose a trip ending within the next 48 hours."})
		}
		trip.ScheduledEnd = legs[len(legs)-1].ScheduledArrival
		trip.ExpiresAt = end.Add(time.Hour)
		if _, err := collection.ReplaceOne(ctx, filter, trip, options.Replace().SetUpsert(true)); err != nil {
			return fiber.ErrServiceUnavailable
		}
		notifySubscriptionChange(id)
	} else if end := legs[len(legs)-1].Arrival.Add(time.Hour); end.After(trip.ExpiresAt) {
		filter["expiresat"] = trip.ExpiresAt
		res, err := collection.UpdateOne(ctx, filter, bson.M{"$max": bson.M{"expiresat": end}})
		if err != nil {
			return fiber.ErrServiceUnavailable
		}
		if res.ModifiedCount > 0 {
			trip.ExpiresAt = end
			notifySubscriptionChange(id)
		}
	}
	refs := make(map[string]struct{})
	for _, leg := range legs {
		refs[leg.Origin] = struct{}{}
		refs[leg.Destination] = struct{}{}
	}
	stops := loadStopsByReferencesContext(ctx, refs, bson.M{"primaryidentifier": 1, "primaryname": 1, "otheridentifiers": 1, "platforms.primaryidentifier": 1})
	for i, leg := range legs {
		if stop := stops[leg.Origin]; stop != nil {
			legs[i].OriginName = stop.PrimaryName
		}
		if stop := stops[leg.Destination]; stop != nil {
			legs[i].DestinationName = stop.PrimaryName
		}
	}
	return c.JSON(fiber.Map{"legs": legs, "search": trip.Search, "expiresAt": trip.ExpiresAt})
}
