package routes

import (
	"context"
	"fmt"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/liip/sheriff"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func AccountRouter(router fiber.Router) {
	router.Get("/notificationtoken", listNotificationTokens)
	router.Post("/notificationtoken", postNotificationToken)
	router.Put("/notificationtoken", postNotificationToken)
	router.Delete("/notificationtoken", deleteNotificationToken)
	router.Delete("/notificationtoken/:token", deleteNotificationToken)
	router.Get("/fareprofile", getUserFareProfile)
	router.Put("/fareprofile", putUserFareProfile)
	router.Get("/farecards", listFareCardOptions)
}

func listNotificationTokens(c *fiber.Ctx) error {
	userID := c.Locals("account_userid").(string)

	var userPushNotificationTargets []*ctdf.UserPushNotificationTarget

	userPushNotificationTargetCollection := database.GetCollection("user_push_notification_target")
	cursor, err := userPushNotificationTargetCollection.Find(c.UserContext(), bson.M{"userid": userID}, options.Find().SetSort(bson.D{
		{Key: "modificationdatetime", Value: -1},
	}))
	if err != nil {
		c.SendStatus(fiber.StatusInternalServerError)
		return c.JSON(fiber.Map{
			"error": err.Error(),
		})
	}

	defer cursor.Close(c.UserContext())
	for cursor.Next(c.UserContext()) {
		var userPushNotificationTarget *ctdf.UserPushNotificationTarget
		err := cursor.Decode(&userPushNotificationTarget)
		if err != nil {
			c.SendStatus(fiber.StatusInternalServerError)
			return c.JSON(fiber.Map{
				"error": err.Error(),
			})
		}

		userPushNotificationTargets = append(userPushNotificationTargets, userPushNotificationTarget)
	}
	if err := cursor.Err(); err != nil {
		c.SendStatus(fiber.StatusInternalServerError)
		return c.JSON(fiber.Map{
			"error": err.Error(),
		})
	}

	if c.Query("view") == "web" {
		reduced, marshalErr := sheriff.Marshal(&sheriff.Options{Groups: []string{"web-notification-target"}}, userPushNotificationTargets)
		if marshalErr != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": marshalErr.Error()})
		}
		return c.JSON(reduced)
	}
	if c.Query("view") != "" {
		return sheriffViewError(c, fmt.Errorf("unsupported view %q", c.Query("view")))
	}
	return c.JSON(userPushNotificationTargets)
}

func postNotificationToken(c *fiber.Ctx) error {
	var body struct {
		Token        string
		DeviceID     string
		DeviceType   ctdf.UserPushNotificationTargetDeviceType
		DeviceVendor string
		DeviceModel  string
	}
	refresh := c.Method() == fiber.MethodPut
	if c.BodyParser(&body) != nil || body.Token == "" || (refresh && body.DeviceID == "") || len(body.DeviceID) > 128 {
		return c.SendStatus(fiber.StatusBadRequest)
	}
	userID := c.Locals("account_userid").(string)
	if userID == "" {
		return c.SendStatus(fiber.StatusUnauthorized)
	}
	target := ctdf.UserPushNotificationTarget{
		UserID:                userID,
		DeviceID:              body.DeviceID,
		PushNotificationToken: body.Token,
		ModificationDateTime:  time.Now(),
		DeviceType:            body.DeviceType,
		DeviceVendor:          body.DeviceVendor,
		DeviceModel:           body.DeviceModel,
	}
	registered, err := registerNotificationTarget(c.UserContext(), target, !refresh)
	if err != nil {
		return c.SendStatus(fiber.StatusInternalServerError)
	}
	return c.JSON(fiber.Map{"success": registered})
}

// Only explicit enrolment may insert. A refresh racing a removal must never recreate the device.
func registerNotificationTarget(ctx context.Context, target ctdf.UserPushNotificationTarget, enrol bool) (bool, error) {
	targets := database.GetCollection("user_push_notification_target")
	byToken := bson.M{"userid": target.UserID, "pushnotificationtoken": target.PushNotificationToken}
	update := bson.M{"$set": target}
	if target.DeviceID == "" {
		// Older clients send only a token. The omitted ID preserves an existing binding.
		_, err := targets.UpdateOne(ctx, byToken, update, options.Update().SetUpsert(enrol))
		return err == nil, err
	}
	byDevice := bson.M{"userid": target.UserID, "deviceid": target.DeviceID}
	result, err := targets.UpdateOne(ctx, byDevice, update)
	if err != nil {
		return false, err
	}
	if result.MatchedCount > 0 {
		return true, nil
	}

	// Claim a legacy registration in place. Explicit enrolment can also recover lost browser storage.
	if !enrol {
		byToken["deviceid"] = bson.M{"$exists": false}
	}
	result, err = targets.UpdateOne(ctx, byToken, update, options.Update().SetUpsert(enrol))
	if mongo.IsDuplicateKeyError(err) {
		// Another tab enrolled this device after the initial lookup.
		result, err = targets.UpdateOne(ctx, byDevice, update)
	}
	if err != nil {
		return false, err
	}
	if result.MatchedCount+result.UpsertedCount == 0 {
		return false, nil
	}
	// Remove duplicate token-only rows left by older clients.
	byToken["deviceid"] = bson.M{"$exists": false}
	_, err = targets.DeleteMany(ctx, byToken)
	return true, err
}

func deleteNotificationToken(c *fiber.Ctx) error {
	var body struct {
		Token    string
		DeviceID string
	}
	if c.Params("token") != "" {
		body.Token = c.Params("token")
	} else if c.BodyParser(&body) != nil {
		return c.SendStatus(fiber.StatusBadRequest)
	}
	filter := bson.M{"userid": c.Locals("account_userid").(string)}
	if body.DeviceID != "" {
		filter["deviceid"] = body.DeviceID
	} else if body.Token != "" {
		filter["pushnotificationtoken"] = body.Token
	} else {
		return c.SendStatus(fiber.StatusBadRequest)
	}
	result, err := database.GetCollection("user_push_notification_target").DeleteMany(c.UserContext(), filter)
	if err != nil {
		return c.SendStatus(fiber.StatusInternalServerError)
	}
	if result.DeletedCount == 0 {
		return c.SendStatus(fiber.StatusNotFound)
	}
	return c.JSON(fiber.Map{"success": true})
}
