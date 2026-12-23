package notify

import (
	"context"

	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
)

// Keep the device binding for silent repair. Match the rejected token so a concurrent refresh wins.
func invalidatePushToken(ctx context.Context, userID, token string) error {
	targets := database.GetCollection("user_push_notification_target")
	filter := bson.M{"userid": userID, "pushnotificationtoken": token, "deviceid": bson.M{"$exists": false}}
	if _, err := targets.DeleteMany(ctx, filter); err != nil {
		return err
	}
	filter["deviceid"] = bson.M{"$exists": true}
	_, err := targets.UpdateMany(ctx, filter, bson.M{"$unset": bson.M{"pushnotificationtoken": ""}})
	return err
}
