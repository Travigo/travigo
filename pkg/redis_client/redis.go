package redis_client

import (
	"context"
	"errors"
	"github.com/travigo/travigo/pkg/realtime/telemetry"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/adjust/rmq/v5"
	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/util"
)

const NotificationSubscriptionsChanged = "notification-subscriptions-changed"

var Client *redis.Client

// AdmissionClient has retries disabled so an indeterminate quota script call
// cannot be transparently replayed and debit the same request twice.
var AdmissionClient *redis.Client
var QueueConnection rmq.Connection

var eventsQueueMu sync.Mutex
var eventsQueue rmq.Queue

var ErrQueueConnectionNotInitialized = errors.New("queue connection is not initialized")

const defaultConnectionAddress = "localhost:6379"
const defaultConnectionPassword = ""
const defaultDatabase = 0

func ConnectAdmission() {
	opts := *Client.Options()
	opts.MaxRetries = -1
	AdmissionClient = redis.NewClient(&opts)
	AdmissionClient.AddHook(realtimeMetricsHook{})
}

func Connect() error { return connect(false) }

// ConnectForAPI lets request deadlines bound Redis socket I/O as well as
// connection acquisition. Workers keep their existing timeout behaviour.
func ConnectForAPI() error { return connect(true) }

func connect(respectDeadlines bool) error {
	address := defaultConnectionAddress
	password := defaultConnectionPassword
	database := defaultDatabase

	env := util.GetEnvironmentVariables()

	if env["TRAVIGO_REDIS_ADDRESS"] != "" {
		address = env["TRAVIGO_REDIS_ADDRESS"]
	}

	if env["TRAVIGO_REDIS_PASSWORD"] != "" {
		password = env["TRAVIGO_REDIS_PASSWORD"]
	}

	if env["TRAVIGO_REDIS_DATABASE"] != "" {
		if n, err := strconv.Atoi(env["TRAVIGO_REDIS_DATABASE"]); err == nil {
			database = n
		} else {
			return err
		}
	}

	clientOptions := &redis.Options{Addr: address, Password: password, DB: database, ContextTimeoutEnabled: respectDeadlines}
	Client = redis.NewClient(clientOptions)
	Client.AddHook(realtimeMetricsHook{})
	statusCmd := Client.Ping(context.Background())
	err := statusCmd.Err()
	if err != nil {
		return err
	}
	queueConnection, err := rmq.OpenConnectionWithRedisClient("travigo", newRealtimeAckRedis(Client), nil)

	if err != nil {
		return err
	}

	eventsQueueMu.Lock()
	QueueConnection = queueConnection
	eventsQueue = nil
	eventsQueueMu.Unlock()

	return nil
}

// GetEventsQueue lazily opens the events queue once for the current connection.
func GetEventsQueue() (rmq.Queue, error) {
	eventsQueueMu.Lock()
	defer eventsQueueMu.Unlock()

	if QueueConnection == nil {
		return nil, ErrQueueConnectionNotInitialized
	}

	if eventsQueue != nil {
		return eventsQueue, nil
	}

	queue, err := QueueConnection.OpenQueue("events-queue")
	if err != nil {
		return nil, err
	}

	eventsQueue = queue
	return eventsQueue, nil
}

// Commands include rmq and all other traffic on the shared client; pipelines
// count their individual commands rather than pretending to be one operation.
type realtimeMetricsHook struct{}

func (realtimeMetricsHook) DialHook(next redis.DialHook) redis.DialHook {
	return func(ctx context.Context, network, addr string) (net.Conn, error) { return next(ctx, network, addr) }
}
func (realtimeMetricsHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		start := time.Now()
		err := next(ctx, cmd)
		telemetry.Add(telemetry.RedisCommands, 1)
		telemetry.Observe(telemetry.Redis, time.Since(start))
		if err != nil && !errors.Is(err, redis.Nil) {
			telemetry.Add(telemetry.RedisErrors, 1)
		}
		return err
	}
}
func (realtimeMetricsHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		start := time.Now()
		err := next(ctx, cmds)
		telemetry.Add(telemetry.RedisCommands, int64(len(cmds)))
		telemetry.Observe(telemetry.Redis, time.Since(start))
		for _, cmd := range cmds {
			if cmd.Err() != nil && !errors.Is(cmd.Err(), redis.Nil) {
				telemetry.Add(telemetry.RedisErrors, 1)
			}
		}
		return err
	}
}
