package notify

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"github.com/travigo/travigo/pkg/consumer"
	"github.com/travigo/travigo/pkg/redis_client"
	"strings"
	"time"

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
	targets := database.GetCollection("user_push_notification_target")
	var devices []ctdf.UserPushNotificationTarget
	err := consumer.RetryNotification(func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cursor, err := targets.Find(ctx, bson.M{"userid": notification.TargetUser})
		if err != nil {
			return err
		}
		return cursor.All(ctx, &devices)
	})
	if err != nil || len(devices) == 0 {
		return err
	}
	fcmClient, err := m.FirebaseApp.Messaging(context.Background())
	if err != nil {
		return err
	}
	var failures error
	seen := make(map[string]bool)
	for _, device := range devices {
		token := device.PushNotificationToken
		if token == "" || seen[token] {
			continue
		}
		seen[token] = true
		message := &messaging.Message{
			Notification: &messaging.Notification{
				Title: notification.Title,
				Body:  notification.Message,
			},
			Token: token,
		}
		if notification.URL != "" {
			message.Webpush = &messaging.WebpushConfig{
				FCMOptions: &messaging.WebpushFCMOptions{Link: notificationWebLink(notification.URL)},
			}
		}

		err := deliverPush(notification, token, func(ctx context.Context) error {
			_, err := fcmClient.Send(ctx, message)
			if messaging.IsUnregistered(err) {
				err = invalidatePushToken(ctx, notification.TargetUser, token)
			}
			return err
		})
		failures = errors.Join(failures, err)
	}
	return failures
}

// A replay after partial fan-out must skip devices already delivered to.
// Legacy and manually generated messages have no stable event identity.
func deliverPush(n ctdf.Notification, token string, send func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var key string
	if n.EventID != "" {
		key = fmt.Sprintf("notify:sent:%x", sha256.Sum256([]byte(strings.Join([]string{n.EventID, n.TargetUser, n.Title, n.Message, n.URL, token}, "\x00"))))
		claimed, err := redis_client.Client.SetNX(ctx, key, "pending", time.Minute).Result()
		if err != nil {
			return err
		}
		if !claimed {
			state, err := redis_client.Client.Get(ctx, key).Result()
			if err != nil {
				return err
			}
			if state == "sent" {
				return nil
			}
			return errors.New("notification delivery already in progress")
		}
	}
	var permanent error
	err := consumer.RetryNotification(func() error {
		err := send(ctx)
		if messaging.IsInvalidArgument(err) || messaging.IsSenderIDMismatch(err) || messaging.IsThirdPartyAuthError(err) || messaging.IsQuotaExceeded(err) || ctx.Err() != nil {
			permanent = err
			return nil
		}
		return err
	})
	err = errors.Join(err, permanent)
	if key != "" {
		receiptCtx, done := context.WithTimeout(context.Background(), 2*time.Second)
		defer done()
		if err != nil {
			if releaseErr := redis_client.Client.Del(receiptCtx, key).Err(); releaseErr != nil {
				log.Error().Err(releaseErr).Msg("Failed to release notification claim")
			}
		} else if err = redis_client.Client.Set(receiptCtx, key, "sent", 24*time.Hour).Err(); err != nil {
			return err
		}
	}
	return err
}
