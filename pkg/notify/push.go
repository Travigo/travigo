package notify

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	firebase "firebase.google.com/go/v4"
	"firebase.google.com/go/v4/messaging"
	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/util"
	"go.mongodb.org/mongo-driver/bson"
	"google.golang.org/api/option"
)

type PushManager struct {
	FirebaseApp *firebase.App
}

const notificationWebAppURL = "https://travigo.app"

func notificationWebLink(path string) string {
	if path == "" || strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		return path
	}

	return strings.TrimRight(notificationWebAppURL, "/") + "/" + strings.TrimLeft(path, "/")
}

func (m *PushManager) Setup() error {
	fireBaseAuthKey, err := util.GetSecret("services.notifications.firebase.serviceAccount")
	if err != nil {
		return fmt.Errorf("load Firebase service account: %w", err)
	}

	decodedKey, err := base64.StdEncoding.DecodeString(fireBaseAuthKey)
	if err != nil {
		return err
	}

	opts := []option.ClientOption{option.WithCredentialsJSON(decodedKey)}

	// Initialize firebase app
	app, err := firebase.NewApp(context.Background(), nil, opts...)

	if err != nil {
		return err
	}

	m.FirebaseApp = app

	return nil
}

func (m *PushManager) SendPush(notification ctdf.Notification) error {
	userPushNotificationTargetCollection := database.GetCollection("user_push_notification_target")

	cursor, err := userPushNotificationTargetCollection.Find(context.Background(), bson.M{
		"userid": notification.TargetUser,
	})
	if err != nil {
		return err
	}

	var userPushNotificationTargets []*ctdf.UserPushNotificationTarget
	for cursor.Next(context.Background()) {
		var userPushNotificationTarget *ctdf.UserPushNotificationTarget
		err := cursor.Decode(&userPushNotificationTarget)
		if err != nil {
			log.Error().Err(err).Str("target", notification.TargetUser).Msg("Failed to decode push notification target")
			continue
		}

		userPushNotificationTargets = append(userPushNotificationTargets, userPushNotificationTarget)
	}
	if err := cursor.Err(); err != nil {
		return err
	}

	if len(userPushNotificationTargets) == 0 {
		return errors.New("failed to find user token")
	}

	fcmClient, err := m.FirebaseApp.Messaging(context.Background())

	if err != nil {
		return err
	}

	sentCount := 0
	var lastErr error
	for _, userPushNotificationTarget := range userPushNotificationTargets {
		if userPushNotificationTarget.PushNotificationToken == "" {
			continue
		}
		message := &messaging.Message{
			Notification: &messaging.Notification{
				Title: notification.Title,
				Body:  notification.Message,
			},
			Token: userPushNotificationTarget.PushNotificationToken,
		}
		if notification.URL != "" {
			message.Webpush = &messaging.WebpushConfig{
				FCMOptions: &messaging.WebpushFCMOptions{Link: notificationWebLink(notification.URL)},
			}
		}

		_, err = fcmClient.Send(context.Background(), message)

		if messaging.IsUnregistered(err) {
			err = invalidatePushToken(context.Background(), notification.TargetUser, message.Token)
			if err == nil {
				continue
			}
		}
		if err != nil {
			lastErr = err
			log.Error().Err(err).Str("target", notification.TargetUser).Msg("Failed to send push notification")
			continue
		}

		sentCount++
	}

	if sentCount == 0 {
		return lastErr
	}

	log.Info().Str("target", notification.TargetUser).Int("tokens", sentCount).Msg("Sent Push Notification")

	return nil
}
