package notify

import (
	"context"
	"errors"
	"testing"

	"github.com/adjust/rmq/v5"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/redis_client"
)

func TestPerDeviceDeliveryRetryAndReplay(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	old := redis_client.Client
	redis_client.Client = client
	t.Cleanup(func() { redis_client.Client = old; client.Close() })
	n := ctdf.Notification{EventID: "event", TargetUser: "user"}
	attempts := 0
	send := func(context.Context) error {
		attempts++
		if attempts == 1 {
			return errors.New("temporary")
		}
		return nil
	}
	for _, token := range []string{"a", "a", "b"} {
		if err := deliverPush(n, token, send); err != nil {
			t.Fatal(err)
		}
	}
	if attempts != 3 {
		t.Fatalf("got %d attempts, want one retry and two deliveries", attempts)
	}
	failures := 0
	if err := deliverPush(n, "c", func(context.Context) error { failures++; return errors.New("down") }); err == nil || failures != 3 {
		t.Fatal("failed delivery not bounded")
	}
	if err := deliverPush(n, "c", send); err != nil || attempts != 4 {
		t.Fatal("failed device was not eligible for replay")
	}
}
func TestInvalidNotificationRejected(t *testing.T) {
	bad := rmq.NewTestDeliveryString("{")
	NewNotifyBatchConsumer(nil).Consume(rmq.Deliveries{bad})
	if bad.State != rmq.Rejected {
		t.Fatal("invalid notification acknowledged")
	}
}
