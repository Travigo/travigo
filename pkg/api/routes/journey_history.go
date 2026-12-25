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
	"github.com/travigo/travigo/pkg/realtime/journeyperformance"
	"github.com/travigo/travigo/pkg/realtime/railformation"
	"github.com/travigo/travigo/pkg/realtime/realtimestore"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type historyEntry struct {
	ID        string       `bson:"_id" json:"id"`
	UserID    string       `json:"-"`
	SavedAt   time.Time    `json:"savedAt"`
	Completed bool         `json:"completed" bson:",omitempty"`
	Legs      []historyLeg `json:"legs"`
}

type historyTime struct {
	At       time.Time `json:"at"`
	Evidence string    `json:"evidence"`
}

type historyLeg struct {
	ScheduleFingerprint string             `json:"scheduleFingerprint,omitempty"`
	ScheduledDeparture  time.Time          `json:"scheduledDeparture"`
	ScheduledArrival    time.Time          `json:"scheduledArrival"`
	Departure           *historyTime       `json:"departure,omitempty" bson:",omitempty"`
	Arrival             *historyTime       `json:"arrival,omitempty" bson:",omitempty"`
	Cancelled           bool               `json:"cancelled,omitempty" bson:",omitempty"`
	DistanceMetres      int                `json:"distanceMetres,omitempty" bson:",omitempty"`
	JourneyRef          string             `json:"journeyRef"`
	ServiceDate         string             `json:"serviceDate"`
	Board               int                `json:"board"`
	Alight              int                `json:"alight"`
	AmendedPath         bool               `json:"amendedPath,omitempty" bson:",omitempty"`
	ServiceRef          string             `json:"serviceRef,omitempty"`
	ServiceName         string             `json:"serviceName,omitempty" bson:",omitempty"`
	OriginName          string             `json:"originName"`
	DestinationName     string             `json:"destinationName"`
	OperatorRef         string             `json:"operatorRef"`
	OperatorName        string             `json:"operatorName"`
	TransportType       ctdf.TransportType `json:"transportType"`
	VehicleRef          string             `json:"vehicleRef,omitempty" bson:",omitempty"`
	Trains              []historyTrain     `json:"trains,omitempty" bson:",omitempty"`
}

type historyTrain struct {
	Class string `json:"class"`
	Unit  string `json:"unit"`
}

func snapshotTrip(ctx context.Context, user string, legs []journeyplanner.LegStatus, now time.Time) (historyEntry, error) {
	entry := historyEntry{UserID: user, SavedAt: now}
	refs := map[string]struct{}{}
	for _, leg := range legs {
		refs[leg.ServiceRef] = struct{}{}
	}
	services, err := readServiceReferences(ctx, refs, bson.M{"primaryidentifier": 1, "otheridentifiers": 1, "servicename": 1, "transporttype": 1, "operatorref": 1})
	if err != nil {
		return entry, err
	}
	operators := map[string]struct{}{}
	// Repeated PUTs for the same dated itinerary share one immutable snapshot.
	key := sha256.New()
	fmt.Fprintf(key, "%q", user)
	for _, leg := range legs {
		fmt.Fprintf(key, "/%q/%q/%q/%q/%d/%d", leg.JourneyRef, leg.ServiceDate, leg.Origin, leg.Destination, leg.Board, leg.Alight)
		j := leg.Journey
		saved := historyLeg{
			ScheduleFingerprint: journeyperformance.ScheduleFingerprint(j),
			ScheduledDeparture:  leg.ScheduledDeparture, ScheduledArrival: leg.ScheduledArrival, Cancelled: leg.Cancelled,
			JourneyRef: leg.JourneyRef, ServiceDate: leg.ServiceDate,
			Board: leg.Board, Alight: leg.Alight, AmendedPath: leg.AmendedPath,
			OriginName: leg.OriginName, DestinationName: leg.DestinationName,
			OperatorRef: j.OperatorRef, ServiceRef: leg.ServiceRef,
		}
		i := 0
		for from := range j.LegCalls() {
			if i >= leg.Alight {
				break
			}
			if i >= leg.Board {
				if from.Outgoing == nil || from.Outgoing.Distance <= 0 {
					saved.DistanceMetres = 0
					break
				}
				saved.DistanceMetres += from.Outgoing.Distance
			}
			i++
		}
		service := services[leg.ServiceRef]
		if service != nil {
			saved.ServiceRef = service.PrimaryIdentifier
			saved.ServiceName = service.ServiceName
			saved.TransportType = service.TransportType
			if saved.OperatorRef == "" {
				saved.OperatorRef = service.OperatorRef
			}
		}
		operators[saved.OperatorRef] = struct{}{}
		rail := j.DetailedRailInformation
		if live := j.RealtimeJourney; live != nil {
			saved.VehicleRef = live.VehicleRef
			overlay := *live
			overlay.Service = service
			realtimestore.ApplyRailDetailed(ctx, &overlay)
			if len(overlay.DetailedRailInformation.Trains) > 0 {
				rail = &overlay.DetailedRailInformation
			}
		}
		if rail != nil {
			day, _ := time.ParseInLocation(time.DateOnly, leg.ServiceDate, leg.ScheduledDeparture.Location())
			for _, train := range railformation.TrainsForSegment(rail.Trains, j, day, leg.Board, leg.Alight) {
				class := strings.TrimPrefix(train.VehicleType, "gb-railclass-")
				if class == "" {
					class = train.VehicleTypeName
				}
				if class != "" || train.ID != "" {
					saved.Trains = append(saved.Trains, historyTrain{Class: class, Unit: train.ID})
				}
			}
		}
		entry.Legs = append(entry.Legs, saved)
	}
	names, err := readOperatorReferences(ctx, operators)
	if err != nil {
		return entry, err
	}
	for i, leg := range entry.Legs {
		if op := names[leg.OperatorRef]; op != nil {
			entry.Legs[i].OperatorName = op.PrimaryName
		}
	}
	entry.ID = fmt.Sprintf("%x", key.Sum(nil))
	return entry, nil
}

func journeyHistory(c *fiber.Ctx) error {
	c.Set("Cache-Control", "private, no-store")
	ctx, cancel := context.WithTimeout(c.UserContext(), 8*time.Second)
	defer cancel()
	filter := bson.M{"userid": c.Locals("account_userid").(string)}
	if id := c.Query("after"); id != "" {
		at, err := time.Parse(time.RFC3339Nano, c.Query("savedAt"))
		if err != nil || len(id) != 64 {
			return fiber.ErrBadRequest
		}
		filter["$or"] = bson.A{bson.M{"savedat": bson.M{"$lt": at}}, bson.M{"savedat": at, "_id": bson.M{"$lt": id}}}
	}
	cursor, err := database.GetCollection("user_journey_history").Find(ctx, filter, options.Find().SetSort(bson.D{{Key: "savedat", Value: -1}, {Key: "_id", Value: -1}}).SetLimit(50))
	if err != nil {
		return fiber.ErrServiceUnavailable
	}
	defer cursor.Close(ctx)
	entries := []historyEntry{}
	if err := cursor.All(ctx, &entries); err != nil {
		return fiber.ErrServiceUnavailable
	}
	// Performance is supplemental. A failed lookup should not hide the saved trips.
	_ = historyObservations(ctx, entries)
	return c.JSON(entries)
}

// Read only the two relevant calls, including the exact schedule version.
// Keep confirmed times with a trip once the passenger marks it as travelled.
func historyObservations(ctx context.Context, entries []historyEntry) error {
	calls := newCallLookup()
	for _, entry := range entries {
		for _, leg := range entry.Legs {
			calls.add(leg.JourneyRef, leg.ServiceDate, leg.ScheduleFingerprint, leg.Board, leg.Alight)
		}
	}
	if err := calls.load(ctx); err != nil {
		return err
	}
	for _, entry := range entries {
		for i := range entry.Legs {
			leg := &entry.Legs[i]
			from, to := calls.stops(leg.JourneyRef, leg.ServiceDate, leg.ScheduleFingerprint, leg.Board, leg.Alight)
			if from.Departure != nil && from.Departure.ScheduledAt.Equal(leg.ScheduledDeparture) {
				leg.Departure = &historyTime{from.Departure.ActualAt, from.Departure.EvidenceClass}
			}
			if to.Arrival != nil && to.Arrival.ScheduledAt.Equal(leg.ScheduledArrival) {
				leg.Arrival = &historyTime{to.Arrival.ActualAt, to.Arrival.EvidenceClass}
			}
		}
	}
	return nil
}

func completeHistory(c *fiber.Ctx) error {
	c.Set("Cache-Control", "private, no-store")
	ctx, cancel := context.WithTimeout(c.UserContext(), 8*time.Second)
	defer cancel()
	col := database.GetCollection("user_journey_history")
	filter := bson.M{"userid": c.Locals("account_userid").(string), "_id": c.Params("id")}
	var entry historyEntry
	if err := col.FindOne(ctx, filter).Decode(&entry); err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return fiber.ErrNotFound
		}
		return fiber.ErrServiceUnavailable
	}
	if len(entry.Legs) == 0 || entry.Legs[len(entry.Legs)-1].ScheduledArrival.After(time.Now()) {
		return fiber.ErrUnprocessableEntity
	}
	if err := historyObservations(ctx, []historyEntry{entry}); err != nil {
		return fiber.ErrServiceUnavailable
	}
	entry.Completed = c.QueryBool("value", true)
	filter["savedat"] = entry.SavedAt
	result, err := col.UpdateOne(ctx, filter, bson.M{"$set": bson.M{"completed": entry.Completed, "legs": entry.Legs}})
	if err != nil {
		return fiber.ErrServiceUnavailable
	}
	if result.MatchedCount == 0 {
		return fiber.ErrConflict
	}
	return c.JSON(entry)
}

func removeHistory(c *fiber.Ctx) error {
	c.Set("Cache-Control", "private, no-store")
	ctx, cancel := context.WithTimeout(c.UserContext(), 8*time.Second)
	defer cancel()
	filter := bson.M{"userid": c.Locals("account_userid").(string)}
	if id := c.Params("id"); id != "all" {
		filter["_id"] = id
	} else if raw := c.Query("before"); raw != "" {
		before, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return fiber.ErrBadRequest
		}
		filter["savedat"] = bson.M{"$lt": before}
	}
	if _, err := database.GetCollection("user_journey_history").DeleteMany(ctx, filter); err != nil {
		return fiber.ErrServiceUnavailable
	}
	return c.SendStatus(204)
}
