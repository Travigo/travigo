package redis_client

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/adjust/rmq/v5"
	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/realtime/telemetry"
)

const (
	realtimeAckParallelism  = 16
	realtimeAckPipelineSize = 64
	realtimeAckGatherDelay  = 200 * time.Microsecond
)

// realtimeAckRedis intercepts only the tracker queue's upstream RMQ LREM.
// RMQ supplies Redis's literal delivery value (including its optional
// header), performs its own retries and retains its shutdown behaviour.
type realtimeAckRedis struct {
	redis.Cmdable
	pipeline    redis.Pipeliner // used only by the single flush worker
	mu          sync.Mutex
	pending     []realtimeAckRequest
	flushing    bool
	ready       chan struct{}
	slots       chan struct{}
	gatherDelay time.Duration
}

type realtimeAckRequest struct {
	key    string
	count  int64
	value  any
	result *redis.IntCmd
	done   chan struct{}
}

func newRealtimeAckRedis(client *redis.Client) *realtimeAckRedis {
	options := *client.Options()
	// Do not retry a whole partially completed pipeline. go-redis preserves
	// per-command RESP outcomes; only RMQ decides which deliveries to retry.
	options.MaxRetries = -1
	options.PoolSize = 2
	options.MinIdleConns = 0
	ackClient := redis.NewClient(&options)
	ackClient.AddHook(realtimeMetricsHook{})
	return &realtimeAckRedis{Cmdable: client, pipeline: ackClient.Pipeline(), gatherDelay: realtimeAckGatherDelay, slots: make(chan struct{}, 2*realtimeAckPipelineSize)}
}

func isTrackerAckKey(key string) bool {
	// RMQ v5.2.0's standalone unacked key. Fail open to the ordinary LREM
	// if RMQ changes its names; the integration test exercises real keys.
	return strings.HasPrefix(key, "rmq::connection::") && strings.HasSuffix(key, "::queue::[realtime-queue]::unacked")
}

func (r *realtimeAckRedis) LRem(ctx context.Context, key string, count int64, value any) *redis.IntCmd {
	if count != 1 || !isTrackerAckKey(key) {
		return r.Cmdable.LRem(ctx, key, count, value)
	}
	r.slots <- struct{}{}
	defer func() { <-r.slots }()
	req := realtimeAckRequest{key: key, count: count, value: value, result: redis.NewIntCmd(ctx, "lrem", key, count, value), done: make(chan struct{})}
	r.mu.Lock()
	r.pending = append(r.pending, req)
	if !r.flushing {
		r.flushing = true
		r.ready = make(chan struct{}, 1)
		go r.flush(r.ready)
	}
	if len(r.pending) >= realtimeAckPipelineSize {
		select {
		case r.ready <- struct{}{}:
		default:
		}
	}
	r.mu.Unlock()
	// Match RMQ's synchronous LRem contract: do not return an ambiguous
	// timeout while an already-admitted operation is still executing.
	<-req.done
	return req.result
}

func (r *realtimeAckRedis) flush(ready <-chan struct{}) {
	ctx := context.Background()
	var requests [realtimeAckPipelineSize]realtimeAckRequest
	var results [realtimeAckPipelineSize]*redis.IntCmd
	for {
		timer := time.NewTimer(r.gatherDelay)
		select {
		case <-timer.C:
		case <-ready:
			timer.Stop()
		}
		r.mu.Lock()
		n := copy(requests[:], r.pending)
		copy(r.pending, r.pending[n:])
		clear(r.pending[len(r.pending)-n:])
		r.pending = r.pending[:len(r.pending)-n]
		if n == 0 {
			r.flushing = false
			r.mu.Unlock()
			return
		}
		r.mu.Unlock()

		for i, req := range requests[:n] {
			results[i] = r.pipeline.LRem(ctx, req.key, req.count, req.value)
		}
		// In a mixed batch the aggregate error is the first failure.
		// Confirmed replies must not be retried along with failed commands.
		_, _ = r.pipeline.Exec(ctx)
		for i, req := range requests[:n] {
			count, err := results[i].Result()
			req.result.SetVal(count)
			req.result.SetErr(err)
			close(req.done)
		}
		telemetry.Add(telemetry.AckPipelines, 1)
		telemetry.Add(telemetry.AckPipelineCommands, int64(n))
		clear(requests[:n])
		clear(results[:n])
		r.mu.Lock()
		if len(r.pending) == 0 {
			r.flushing = false
			r.mu.Unlock()
			return
		}
		if len(r.pending) >= realtimeAckPipelineSize {
			select {
			case r.ready <- struct{}{}:
			default:
			}
		}
		r.mu.Unlock()
	}
}

// AckRealtimeDeliveries starts a bounded number of blocking RMQ Ack calls
// without changing its per-delivery retries, ErrorNotFound or shutdown
// handling. Each call still owns one LREM of the exact wire delivery.
func AckRealtimeDeliveries(deliveries rmq.Deliveries) map[int]error {
	if len(deliveries) < 2 {
		return deliveries.Ack()
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var failures map[int]error
	workers := min(len(deliveries), realtimeAckParallelism)
	for worker := range workers {
		wg.Go(func() {
			for i := worker; i < len(deliveries); i += workers {
				if err := deliveries[i].Ack(); err != nil {
					mu.Lock()
					if failures == nil {
						failures = make(map[int]error)
					}
					failures[i] = err
					mu.Unlock()
				}
			}
		})
	}
	wg.Wait()
	return failures
}
