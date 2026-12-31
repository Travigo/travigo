package routes

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
)

func TestNotificationSubscriptionLimitForUser(t *testing.T) {
	if got := NotificationSubscriptionLimitForUser("user-1"); got != 25 {
		t.Fatalf("NotificationSubscriptionLimitForUser() = %d, want 25", got)
	}
}

func TestBuildNotificationSubscriptionQuota(t *testing.T) {
	quota := buildNotificationSubscriptionQuota("user-1", 4)

	if quota.Used != 4 || quota.Limit != 25 || quota.Remaining != 21 {
		t.Fatalf("buildNotificationSubscriptionQuota() = %#v, want used=4 limit=25 remaining=21", quota)
	}
}

func TestBuildNotificationSubscriptionQuotaDoesNotReturnNegativeRemaining(t *testing.T) {
	quota := buildNotificationSubscriptionQuota("user-1", 27)

	if quota.Remaining != 0 {
		t.Fatalf("buildNotificationSubscriptionQuota() remaining = %d, want 0", quota.Remaining)
	}
}

func TestValidateNotificationSubscriptionRequest(t *testing.T) {
	validRequest := notificationSubscriptionRequest{
		EventType: ctdf.EventTypeServiceAlertCreated,
		Values: ctdf.UserNotificationSubscriptionValues{
			StopRef:           "stop-1",
			ServiceAlertTypes: []string{"Delays"},
		},
	}

	if got := validateNotificationSubscriptionRequest(validRequest); got != "" {
		t.Fatalf("validateNotificationSubscriptionRequest() = %q, want no error", got)
	}

	validRequest.Values = ctdf.UserNotificationSubscriptionValues{}
	if got := validateNotificationSubscriptionRequest(validRequest); got != "No notification values set" {
		t.Fatalf("validateNotificationSubscriptionRequest() = %q, want missing values error", got)
	}
}

func TestValidateNotificationSubscriptionRequestRejectsUnknownEventType(t *testing.T) {
	request := validJourneyNotificationSubscriptionRequest()
	request.EventType = ctdf.EventType("JourneyEdited")

	if got := validateNotificationSubscriptionRequest(request); got != "Invalid notification event type" {
		t.Fatalf("validateNotificationSubscriptionRequest() = %q, want invalid event type error", got)
	}
}

func TestValidateNotificationSubscriptionRequestRejectsUnknownNotificationDay(t *testing.T) {
	request := validJourneyNotificationSubscriptionRequest()
	request.DaysOfWeek = []string{"Monday", "Funday"}

	if got := validateNotificationSubscriptionRequest(request); got != "Invalid notification day" {
		t.Fatalf("validateNotificationSubscriptionRequest() = %q, want invalid notification day error", got)
	}
}

func TestNotificationSubscriptionRequestDecodesWebUIValues(t *testing.T) {
	var request notificationSubscriptionRequest
	err := json.Unmarshal([]byte(`{
		"eventType": "RealtimeJourneyPlatformChanged",
		"daysOfWeek": ["Monday", "Friday"],
		"values": {
			"JourneyRef": "journey-1",
			"StopRefs": ["stop-1", "stop-2"]
		}
	}`), &request)
	if err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}

	if request.Values.JourneyRef != "journey-1" {
		t.Fatalf("JourneyRef = %q, want journey-1", request.Values.JourneyRef)
	}
	if len(request.DaysOfWeek) != 2 || request.DaysOfWeek[0] != "Monday" || request.DaysOfWeek[1] != "Friday" {
		t.Fatalf("DaysOfWeek = %#v, want [Monday Friday]", request.DaysOfWeek)
	}
	if len(request.Values.StopRefs) != 2 || request.Values.StopRefs[0] != "stop-1" || request.Values.StopRefs[1] != "stop-2" {
		t.Fatalf("StopRefs = %#v, want [stop-1 stop-2]", request.Values.StopRefs)
	}
}

func validJourneyNotificationSubscriptionRequest() notificationSubscriptionRequest {
	return notificationSubscriptionRequest{
		EventType: ctdf.EventTypeRealtimeJourneyCancelled,
		Values: ctdf.UserNotificationSubscriptionValues{
			JourneyRef: "journey-1",
		},
	}
}

func TestValidateCommuteRequest(t *testing.T) {
	request := commuteRequest{
		Name: "Work", OriginRef: "stop-a", DestinationRef: "stop-b", DaysOfWeek: []string{"Monday", "Tuesday"},
		ArrivalAtDestinationTime: "09:00", ReturnDepartureTime: "18:00",
	}
	if got := validateCommuteRequest(request); got != "" {
		t.Fatalf("validateCommuteRequest() = %q, want no error", got)
	}
	request.ArrivalAtDestinationTime = "9:00"
	if got := validateCommuteRequest(request); got != "Commute times must be in HH:MM format" {
		t.Fatalf("validateCommuteRequest() = %q, want clock-time error", got)
	}
}

func TestOneOffJourneyNotification(t *testing.T) {
	request := validJourneyNotificationSubscriptionRequest()
	if request.expiry() != nil {
		t.Fatal("recurring rules must not expire")
	}
	request.ServiceDate = "2096-02-29"
	if reason := validateNotificationSubscriptionRequest(request); reason != "" {
		t.Fatal(reason)
	}
	if got := request.expiry().Format("2006-01-02 15:04"); got != "2096-03-02 12:00" {
		t.Fatal(got)
	}
	for _, date := range []string{"2099-02-29", "2020-01-01", "Monday"} {
		request.ServiceDate = date
		if validateNotificationSubscriptionRequest(request) == "" {
			t.Fatal(date)
		}
	}
	request.ServiceDate = "2096-02-29"
	request.DaysOfWeek = []string{"Monday"}
	if validateNotificationSubscriptionRequest(request) == "" {
		t.Fatal("accepted repeating one-off")
	}
	request.DaysOfWeek = nil
	request.Values = ctdf.UserNotificationSubscriptionValues{StopRef: "a"}
	if validateNotificationSubscriptionRequest(request) == "" {
		t.Fatal("accepted stop")
	}
}

func TestNotificationSubscriptionExpiryAndQuota(t *testing.T) {
	setupNotificationTestDatabase(t)
	ctx := context.Background()
	collection := database.GetCollection("user_notification_subscriptions")
	_, err := collection.InsertMany(ctx, []interface{}{
		bson.M{"userid": "u", "primaryidentifier": "past", "servicedate": "2000-01-01"},
		bson.M{"userid": "u", "primaryidentifier": "future", "servicedate": "2096-02-29", "expiresat": nil},
		bson.M{"userid": "u", "primaryidentifier": "weekly"},
		bson.M{"userid": "u", "primaryidentifier": "edited", "servicedate": "", "expiresat": nil},
		bson.M{"userid": "u", "primaryidentifier": "expired", "servicedate": "2096-02-29", "expiresat": time.Unix(1, 0)},
		bson.M{"userid": "other", "primaryidentifier": "other"},
	})
	if err != nil {
		t.Fatal(err)
	}

	check := func() {
		t.Helper()
		count, err := getUserNotificationSubscriptionCount(ctx, "u")
		if err != nil || count != 3 {
			t.Fatalf("quota count = %d, err = %v, want 3", count, err)
		}
		rules, err := getUserNotificationSubscriptions(ctx, "u")
		if err != nil || len(rules) != 3 {
			t.Fatalf("listed %d rules, err = %v, want 3", len(rules), err)
		}
		for _, rule := range rules {
			switch rule.PrimaryIdentifier {
			case "future", "weekly", "edited":
			default:
				t.Fatalf("unexpected active rule %q", rule.PrimaryIdentifier)
			}
		}
	}
	check()
	if err := database.EnsureNotificationSubscriptionIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	check()
	// The TTL monitor may already have removed the past rule.
	if n, err := collection.CountDocuments(ctx, bson.M{"primaryidentifier": "past", "expiresat": nil}); err != nil || n != 0 {
		t.Fatalf("expired rule left without TTL date: count=%d, err=%v", n, err)
	}
	var future ctdf.UserNotificationSubscription
	if err := collection.FindOne(ctx, bson.M{"primaryidentifier": "future"}).Decode(&future); err != nil {
		t.Fatal(err)
	}
	if future.ExpiresAt == nil || !future.ExpiresAt.Equal(time.Date(2096, 3, 2, 12, 0, 0, 0, time.UTC)) {
		t.Fatalf("backfilled expiry = %v", future.ExpiresAt)
	}
}
