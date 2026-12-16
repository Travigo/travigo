package redis_client

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/adjust/rmq/v5"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

type ackWireHook struct {
	ordinary     *redis.Client
	mu           sync.Mutex
	seen         map[string]int
	ambiguous    string
	missingReply bool
	executed     bool
	batches      int
}

func (*ackWireHook) DialHook(next redis.DialHook) redis.DialHook          { return next }
func (*ackWireHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook { return next }
func (h *ackWireHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		h.mu.Lock()
		var loseReply redis.Cmder
		ackBatch := false
		for _, cmd := range cmds {
			if cmd.Name() != "lrem" {
				continue
			}
			ackBatch = true
			wire := cmd.Args()[3].(string)
			h.seen[wire]++
			if wire == h.ambiguous && !h.missingReply {
				loseReply = cmd
				h.missingReply = true
			}
		}
		if ackBatch {
			h.batches++
		}
		h.mu.Unlock()
		if loseReply == nil {
			return next(ctx, cmds)
		}
		// Fake a transport error in one pipeline reply. Confirmed commands
		// completed normally. The ambiguous command may or may not have
		// reached Redis, exactly as for a lost single-command LREM reply.
		for _, cmd := range cmds {
			if cmd != loseReply || h.executed {
				_ = h.ordinary.Process(ctx, cmd)
			}
		}
		loseReply.SetErr(io.ErrUnexpectedEOF)
		return io.ErrUnexpectedEOF
	}
}

func TestRealtimeAckUsesRawRMQDeliveriesAndRetriesOnlyUnknownReplies(t *testing.T) {
	for _, tc := range []struct {
		name     string
		executed bool
	}{{"unknown not applied", false}, {"reply lost after removal", true}} {
		t.Run(tc.name, func(t *testing.T) {
			server := miniredis.RunT(t)
			client := redis.NewClient(&redis.Options{Addr: server.Addr()})
			defer client.Close()
			ackClient := redis.NewClient(&redis.Options{Addr: server.Addr(), MaxRetries: -1})
			defer ackClient.Close()
			wire := rmq.PayloadWithHeader("same", http.Header{"Trace-Id": {"first"}})
			other := rmq.PayloadWithHeader("same", http.Header{"Trace-Id": {"second"}})
			unknown := rmq.PayloadWithHeader("same", http.Header{"Trace-Id": {"ambiguous"}})
			hook := &ackWireHook{ordinary: client, seen: map[string]int{}, ambiguous: unknown, executed: tc.executed}
			ackClient.AddHook(hook)
			adapter := &realtimeAckRedis{Cmdable: client, pipeline: ackClient.Pipeline(), gatherDelay: 10 * time.Millisecond, slots: make(chan struct{}, 128)}
			conn, err := rmq.OpenConnectionWithRedisClient("ack-test", adapter, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				select {
				case <-conn.StopAllConsuming():
				case <-time.After(4 * time.Second):
					t.Error("RMQ did not stop")
				}
			}()
			q, err := conn.OpenQueue("realtime-queue")
			if err != nil {
				t.Fatal(err)
			}
			if err := q.Publish(wire, wire, other, unknown); err != nil {
				t.Fatal(err)
			}
			if err := q.StartConsuming(4, time.Millisecond); err != nil {
				t.Fatal(err)
			}
			done := make(chan map[int]error, 1)
			if _, err := q.AddBatchConsumer("test-acks", 4, time.Second, rmq.BatchConsumerFunc(func(batch rmq.Deliveries) {
				for _, d := range batch {
					if d.Payload() != "same" {
						t.Errorf("RMQ changed clear payload: %q", d.Payload())
					}
				}
				done <- AckRealtimeDeliveries(batch)
			})); err != nil {
				t.Fatal(err)
			}
			select {
			case errs := <-done:
				if tc.executed {
					if len(errs) != 1 {
						t.Fatalf("expected RMQ's usual not-found outcome after lost reply: %v", errs)
					}
					for _, err := range errs {
						if !errors.Is(err, rmq.ErrorNotFound) {
							t.Fatalf("unexpected error %v", err)
						}
					}
				} else if len(errs) > 0 {
					t.Fatalf("RMQ failed to retry unconfirmed LREM: %v", errs)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for ack")
			}
			hook.mu.Lock()
			if hook.seen[wire] != 2 || hook.seen[other] != 1 || hook.seen[unknown] != 2 {
				t.Errorf("wrong amount of LREM replay: %+v", hook.seen)
			}
			if hook.batches != 2 {
				t.Errorf("expected initial batch and a retry, got %d pipelines", hook.batches)
			}
			hook.mu.Unlock()
			for _, key := range server.Keys() {
				if strings.HasSuffix(key, "::unacked") {
					remaining, err := client.LLen(t.Context(), key).Result()
					if err != nil || remaining != 0 {
						t.Fatalf("RMQ unacked = %d, %v", remaining, err)
					}
				}
			}
		})
	}
}

func TestRealtimeAckUnrelatedQueuesUseDirectRedis(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer client.Close()
	// No pipeline or slots are provided: these commands must bypass both.
	adapter := &realtimeAckRedis{Cmdable: client}
	for _, tc := range []struct {
		key   string
		count int64
	}{
		{"rmq::connection::example::queue::[events-queue]::unacked", 1},
		{"rmq::connection::example::queue::[realtime-queue]::unacked", 2},
		{"custom::queue::[realtime-queue]::unacked", 1},
	} {
		if err := client.LPush(t.Context(), tc.key, "payload").Err(); err != nil {
			t.Fatal(err)
		}
		n, err := adapter.LRem(t.Context(), tc.key, tc.count, "payload").Result()
		if err != nil || n != 1 {
			t.Fatalf("%s: %d %v", tc.key, n, err)
		}
	}
}
