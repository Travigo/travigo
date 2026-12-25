package routes

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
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
	r.Get("/history", journeyHistory)
	r.Delete("/history/:id", removeHistory)
	r.Put("/history/:id/completed", completeHistory)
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
		expected := c.Query("historyId")
		keep := c.QueryBool("keepHistory")
		err := writeTrip(ctx, func(ctx context.Context) error {
			var current ctdf.JourneyMonitor
			err := collection.FindOne(ctx, filter).Decode(&current)
			if errors.Is(err, mongo.ErrNoDocuments) {
				// The TTL index may have removed the monitor since the user saw Undo.
				if expected == "" || keep {
					return nil
				}
				_, err = database.GetCollection("user_journey_history").DeleteOne(ctx, bson.M{"userid": user, "_id": expected})
				return err
			}
			if err != nil {
				return err
			}
			if expected != current.HistoryID {
				return fiber.ErrConflict
			}
			match := bson.M{"_id": id, "userid": user}
			if current.HistoryID != "" {
				match["historyid"] = current.HistoryID
			} else {
				match["historyid"] = bson.M{"$exists": false}
			}
			result, err := collection.DeleteOne(ctx, match)
			if err != nil {
				return err
			}
			if result.DeletedCount == 0 {
				return fiber.ErrConflict
			}
			if !keep && expected != "" {
				_, err = database.GetCollection("user_journey_history").DeleteOne(ctx, bson.M{"userid": user, "_id": expected})
			}
			return err
		})
		if errors.Is(err, fiber.ErrConflict) {
			return c.Status(409).JSON(fiber.Map{"error": "Your monitored trip changed. Refresh before trying again."})
		}
		if err != nil {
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
			return c.JSON(fiber.Map{"unavailable": true, "historyId": trip.HistoryID, "legs": trip.Legs, "search": trip.Search, "expiresAt": trip.ExpiresAt})
		}
		return c.Status(422).JSON(fiber.Map{"error": err.Error()})
	}
	if err != nil {
		return fiber.ErrServiceUnavailable
	}
	refs := make(map[string]struct{})
	for _, leg := range legs {
		refs[leg.Origin] = struct{}{}
		refs[leg.Destination] = struct{}{}
	}
	stops, err := readStopReferences(ctx, refs, bson.M{"primaryidentifier": 1, "primaryname": 1, "otheridentifiers": 1, "platforms.primaryidentifier": 1, "location": 1})
	if err != nil {
		return fiber.ErrServiceUnavailable
	}
	for i, leg := range legs {
		if stop := stops[leg.Origin]; stop != nil {
			legs[i].OriginName = stop.PrimaryName
		}
		if stop := stops[leg.Destination]; stop != nil {
			legs[i].DestinationName = stop.PrimaryName
		}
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
		entry, err := snapshotTrip(ctx, user, legs, now)
		if err != nil {
			return fiber.ErrServiceUnavailable
		}
		for i, leg := range legs {
			a, b := stops[leg.Origin], stops[leg.Destination]
			if entry.Legs[i].DistanceMetres == 0 && a != nil && b != nil && a.Location != nil && b.Location != nil && len(a.Location.Coordinates) == 2 && len(b.Location.Coordinates) == 2 {
				entry.Legs[i].DistanceMetres = int(a.Location.Distance(b.Location))
			}
		}
		trip.HistoryID = entry.ID
		history := database.GetCollection("user_journey_history")
		key := bson.M{"userid": user, "_id": entry.ID}
		err = writeTrip(ctx, func(ctx context.Context) error {
			result, err := history.UpdateOne(ctx, key, bson.M{"$setOnInsert": entry}, options.Update().SetUpsert(true))
			if err != nil {
				return err
			}
			_, err = collection.ReplaceOne(ctx, filter, trip, options.Replace().SetUpsert(true))
			if err != nil && result.UpsertedCount > 0 && mongo.SessionFromContext(ctx) == nil {
				_, _ = history.DeleteOne(ctx, key)
			}
			return err
		})
		if err != nil {
			return fiber.ErrServiceUnavailable
		}
		notifySubscriptionChange(id)
	} else if end := legs[len(legs)-1].Arrival.Add(time.Hour); end.After(trip.ExpiresAt) {
		filter["expiresat"] = trip.ExpiresAt
		if trip.HistoryID != "" {
			filter["historyid"] = trip.HistoryID
		}
		res, err := collection.UpdateOne(ctx, filter, bson.M{"$max": bson.M{"expiresat": end}})
		if err != nil {
			return fiber.ErrServiceUnavailable
		}
		if res.ModifiedCount > 0 {
			trip.ExpiresAt = end
			notifySubscriptionChange(id)
		}
	}
	return c.JSON(fiber.Map{"historyId": trip.HistoryID, "legs": legs, "search": trip.Search, "expiresAt": trip.ExpiresAt})
}

// Commit the monitor and its durable snapshot together before notifying workers.
func writeTrip(ctx context.Context, write func(context.Context) error) error {
	session, err := database.Instance.Client.StartSession()
	if err != nil {
		return err
	}
	defer session.EndSession(ctx)
	_, err = session.WithTransaction(ctx, func(sc mongo.SessionContext) (any, error) { return nil, write(sc) })
	// A standalone MongoDB rejects the first transaction command before any
	// writes. Keep local standalone installations working with ordered writes.
	var command mongo.CommandError
	if errors.As(err, &command) && command.Code == 20 && strings.Contains(command.Message, "Transaction numbers") {
		return write(ctx)
	}
	return err
}
