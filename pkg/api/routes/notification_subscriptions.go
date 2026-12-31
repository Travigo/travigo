package routes

import (
	"context"
	"fmt"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/liip/sheriff"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataaggregator"
	"github.com/travigo/travigo/pkg/dataaggregator/query"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/redis_client"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const defaultUserNotificationSubscriptionLimit int64 = 25

type notificationSubscriptionRequest struct {
	ServiceDate string                                  `json:"serviceDate"`
	EventType   ctdf.EventType                          `json:"eventType"`
	DaysOfWeek  []string                                `json:"daysOfWeek"`
	Values      ctdf.UserNotificationSubscriptionValues `json:"values"`
}

type notificationSubscriptionQuota struct {
	SupportsServiceDate bool  `json:"supportsServiceDate"`
	Used                int64 `json:"used"`
	Limit               int64 `json:"limit"`
	Remaining           int64 `json:"remaining"`
}

func NotificationSubscriptionsRouter(router fiber.Router) {
	router.Get("/", listNotificationSubscriptions)
	router.Get("/quota", getNotificationSubscriptionQuota)
	router.Post("/", createNotificationSubscription)
	router.Put("/:identifier", updateNotificationSubscription)
	router.Delete("/:identifier", deleteNotificationSubscription)
}

// NotificationSubscriptionLimitForUser is the single place where a user's
// subscription allowance is determined. It can later incorporate account plans
// or entitlements without changing the API handlers.
func NotificationSubscriptionLimitForUser(_ string) int64 {
	return defaultUserNotificationSubscriptionLimit
}

func listNotificationSubscriptions(c *fiber.Ctx) error {
	userID := c.Locals("account_userid").(string)
	subscriptions, err := getUserNotificationSubscriptions(c.UserContext(), userID)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
	}

	if subscriptions == nil {
		subscriptions = []ctdf.UserNotificationSubscription{}
	}

	return writeNotificationSubscriptions(c, subscriptions)
}

func getNotificationSubscriptionQuota(c *fiber.Ctx) error {
	userID := c.Locals("account_userid").(string)
	used, err := getUserNotificationSubscriptionCount(c.UserContext(), userID)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
	}

	return c.JSON(buildNotificationSubscriptionQuota(userID, used))
}

func createNotificationSubscription(c *fiber.Ctx) error {
	if view := c.Query("view"); view != "" && view != "web" {
		return sheriffViewError(c, fmt.Errorf("unsupported view %q", view))
	}

	var request notificationSubscriptionRequest
	if err := c.BodyParser(&request); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid notification subscription"})
	}
	if validationError := validateNotificationSubscriptionRequest(request); validationError != "" {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": validationError})
	}

	userID := c.Locals("account_userid").(string)
	now := time.Now()
	subscription := ctdf.UserNotificationSubscription{
		PrimaryIdentifier:    "travigo-notification-subscription-" + primitive.NewObjectID().Hex(),
		UserID:               userID,
		EventType:            request.EventType,
		DaysOfWeek:           request.DaysOfWeek,
		ServiceDate:          request.ServiceDate,
		ExpiresAt:            request.expiry(),
		Values:               request.Values,
		CreationDateTime:     now,
		ModificationDateTime: now,
	}

	collection := database.GetCollection("user_notification_subscriptions")
	limit := NotificationSubscriptionLimitForUser(userID)
	used, err := getUserNotificationSubscriptionCount(c.UserContext(), userID)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
	}
	if used >= limit {
		return c.Status(fiber.StatusConflict).JSON(fiber.Map{
			"error": "Notification subscription limit reached",
			"quota": buildNotificationSubscriptionQuota(userID, used),
		})
	}

	if _, err := collection.InsertOne(c.UserContext(), subscription); err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
	}

	notifySubscriptionChange(subscription.PrimaryIdentifier)
	if c.Query("view") == "web" {
		populateNotificationSubscription(&subscription)
		reduced, marshalErr := sheriff.Marshal(&sheriff.Options{Groups: []string{"web-notification-subscription", "web-notification"}}, subscription)
		if marshalErr != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": marshalErr.Error()})
		}
		return c.Status(fiber.StatusCreated).JSON(reduced)
	}
	if c.Query("view") != "" {
		return sheriffViewError(c, fmt.Errorf("unsupported view %q", c.Query("view")))
	}
	return c.Status(fiber.StatusCreated).JSON(subscription)
}

func updateNotificationSubscription(c *fiber.Ctx) error {
	if view := c.Query("view"); view != "" && view != "web" {
		return sheriffViewError(c, fmt.Errorf("unsupported view %q", view))
	}

	var request notificationSubscriptionRequest
	if err := c.BodyParser(&request); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid notification subscription"})
	}
	if validationError := validateNotificationSubscriptionRequest(request); validationError != "" {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": validationError})
	}

	userID := c.Locals("account_userid").(string)
	identifier := c.Params("identifier")
	now := time.Now()

	collection := database.GetCollection("user_notification_subscriptions")
	var subscription ctdf.UserNotificationSubscription
	err := collection.FindOneAndUpdate(
		c.UserContext(),
		bson.M{
			"userid":            userID,
			"primaryidentifier": identifier,
		},
		bson.M{"$set": bson.M{
			"eventtype":            request.EventType,
			"daysofweek":           request.DaysOfWeek,
			"servicedate":          request.ServiceDate,
			"expiresat":            request.expiry(),
			"values":               request.Values,
			"modificationdatetime": now,
		}},
		options.FindOneAndUpdate().SetReturnDocument(options.After),
	).Decode(&subscription)
	if err == mongo.ErrNoDocuments {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Notification subscription not found"})
	}
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
	}

	notifySubscriptionChange(subscription.PrimaryIdentifier)
	if c.Query("view") == "web" {
		populateNotificationSubscription(&subscription)
		reduced, marshalErr := sheriff.Marshal(&sheriff.Options{Groups: []string{"web-notification-subscription", "web-notification"}}, subscription)
		if marshalErr != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": marshalErr.Error()})
		}
		return c.JSON(reduced)
	}
	if c.Query("view") != "" {
		return sheriffViewError(c, fmt.Errorf("unsupported view %q", c.Query("view")))
	}
	return c.JSON(subscription)
}

func writeNotificationSubscriptions(c *fiber.Ctx, subscriptions []ctdf.UserNotificationSubscription) error {
	if c.Query("view") == "" {
		return c.JSON(subscriptions)
	}
	if c.Query("view") != "web" {
		return sheriffViewError(c, fmt.Errorf("unsupported view %q", c.Query("view")))
	}
	for index := range subscriptions {
		populateNotificationSubscription(&subscriptions[index])
	}
	reduced, err := sheriff.Marshal(&sheriff.Options{Groups: []string{"web-notification-subscription", "web-notification"}}, subscriptions)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
	}
	return c.JSON(reduced)
}

func populateNotificationSubscription(subscription *ctdf.UserNotificationSubscription) {
	if subscription == nil {
		return
	}
	if subscription.Values.StopRef != "" {
		subscription.Subject, _ = dataaggregator.Lookup[*ctdf.Stop](query.Stop{Identifier: subscription.Values.StopRef})
	} else if subscription.Values.ServiceRef != "" {
		service, _ := dataaggregator.Lookup[*ctdf.Service](query.Service{PrimaryIdentifier: subscription.Values.ServiceRef})
		subscription.Subject = service
	} else if subscription.Values.JourneyRef != "" {
		journey, _ := dataaggregator.Lookup[*ctdf.Journey](query.Journey{PrimaryIdentifier: subscription.Values.JourneyRef})
		if journey != nil {
			journey.GetReferences()
			if len(journey.Calls) > 0 {
				journey.Calls[0].GetStop()
				if journey.Calls[0].Stop != nil {
					journey.OriginDisplay = journey.Calls[0].Stop.PrimaryName
				}
			}
		}
		subscription.Subject = journey
	}
	for _, stopRef := range subscription.Values.StopRefs {
		stop, err := dataaggregator.Lookup[*ctdf.Stop](query.Stop{Identifier: stopRef})
		if err == nil && stop != nil {
			subscription.PlatformStops = append(subscription.PlatformStops, stop)
		}
	}
}

func deleteNotificationSubscription(c *fiber.Ctx) error {
	userID := c.Locals("account_userid").(string)
	identifier := c.Params("identifier")

	collection := database.GetCollection("user_notification_subscriptions")
	result, err := collection.DeleteOne(
		c.UserContext(),
		bson.M{
			"userid":            userID,
			"primaryidentifier": identifier,
		},
	)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
	}
	if result.DeletedCount == 0 {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Notification subscription not found"})
	}

	notifySubscriptionChange(identifier)
	return c.JSON(fiber.Map{"success": true})
}

func getUserNotificationSubscriptions(ctx context.Context, userID string) ([]ctdf.UserNotificationSubscription, error) {
	cursor, err := database.GetCollection("user_notification_subscriptions").Find(
		ctx,
		activeNotificationSubscriptions(userID),
		options.Find().SetSort(bson.D{{Key: "creationdatetime", Value: -1}}),
	)
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)

	subscriptions := []ctdf.UserNotificationSubscription{}
	if err := cursor.All(ctx, &subscriptions); err != nil {
		return nil, err
	}

	return subscriptions, nil
}

func getUserNotificationSubscriptionCount(ctx context.Context, userID string) (int64, error) {
	return database.GetCollection("user_notification_subscriptions").
		CountDocuments(ctx, activeNotificationSubscriptions(userID))
}

func buildNotificationSubscriptionQuota(userID string, used int64) notificationSubscriptionQuota {
	limit := NotificationSubscriptionLimitForUser(userID)
	remaining := limit - used
	if remaining < 0 {
		remaining = 0
	}

	return notificationSubscriptionQuota{
		SupportsServiceDate: true,
		Used:                used,
		Limit:               limit,
		Remaining:           remaining,
	}
}

func notifySubscriptionChange(identifier string) {
	if redis_client.Client != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		// Best effort. Workers also refresh on their regular timer.
		redis_client.Client.Publish(ctx, redis_client.NotificationSubscriptionsChanged, identifier)
	}
}

func activeNotificationSubscriptions(userID string) bson.M {
	now := time.Now().UTC()
	// Before the importer backfills expiresat, compare ISO service dates
	// against the last expired UTC day. Undated rules recur indefinitely.
	cutoff := now.Add(-database.NotificationServiceWindow).Format(ctdf.YearMonthDayFormat)
	return bson.M{"userid": userID, "$or": bson.A{
		bson.M{"expiresat": bson.M{"$gt": now}},
		bson.M{"expiresat": nil, "$or": bson.A{
			bson.M{"servicedate": bson.M{"$in": bson.A{nil, ""}}},
			bson.M{"servicedate": bson.M{"$gt": cutoff}},
		}},
	}}
}

func (request notificationSubscriptionRequest) expiry() *time.Time {
	day, err := time.Parse(ctdf.YearMonthDayFormat, request.ServiceDate)
	if err != nil {
		return nil
	}
	// Allow the service day and an overnight extension even in UTC-12.
	// Matching is by exact run date, not by this cleanup window.
	expiry := day.Add(database.NotificationServiceWindow)
	return &expiry
}

func validateNotificationSubscriptionRequest(request notificationSubscriptionRequest) string {
	if request.ServiceDate != "" {
		v := request.Values
		if v.JourneyRef == "" || v.StopRef != "" || v.ServiceRef != "" || len(v.JourneyRefs)+len(v.ServiceRefs) > 0 || len(request.DaysOfWeek) > 0 {
			return "Choose one journey and either a service date or recurring days"
		}
		if expires := request.expiry(); expires == nil || !expires.After(time.Now()) {
			return "Invalid or expired journey service date"
		}
	}
	if !request.EventType.Valid() {
		return "Invalid notification event type"
	}
	for _, day := range request.DaysOfWeek {
		if !ctdf.ValidNotificationDay(day) {
			return "Invalid notification day"
		}
	}
	if len(request.Values.ServiceAlertTypes) == 0 &&
		request.Values.StopRef == "" &&
		request.Values.ServiceRef == "" &&
		request.Values.JourneyRef == "" &&
		len(request.Values.StopRefs) == 0 {
		return "No notification values set"
	}

	return ""
}
