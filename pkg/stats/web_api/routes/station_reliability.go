package routes

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/realtime/journeyperformance"
	"github.com/travigo/travigo/pkg/redis_client"
	"github.com/travigo/travigo/pkg/stopservices"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

type reliabilityBucket struct {
	Day      string `json:"day"`
	Hour     int    `json:"hour"`
	Event    string `json:"event"`
	Evidence string `json:"evidence"`
	Samples  int    `json:"samples"`
	OnTime   int    `json:"onTime"`
}

func StationReliability(c *fiber.Ctx) error {
	id := c.Query("stop")
	if id == "" || len(id) > 512 {
		return fiber.ErrBadRequest
	}
	ctx, cancel := context.WithTimeout(c.UserContext(), 10*time.Second)
	defer cancel()
	key := "stats:station:v1:" + id
	if redis_client.Client != nil {
		if cached, err := redis_client.Client.Get(ctx, key).Bytes(); err == nil {
			return c.Type("json").Send(cached)
		}
	}
	var stop ctdf.Stop
	err := database.GetCollection("stops").FindOne(ctx, bson.M{"primaryidentifier": id}).Decode(&stop)
	if err == mongo.ErrNoDocuments {
		return fiber.ErrNotFound
	}
	if err != nil {
		return fiber.ErrServiceUnavailable
	}
	loc, err := time.LoadLocation(stop.Timezone)
	if err != nil || stop.Timezone == "" {
		return fiber.ErrUnprocessableEntity
	}
	refs := stop.GetAllStopIDs()
	services, err := stopservices.BatchForStops(ctx, database.Instance.Database, refs)
	if err != nil {
		return fiber.ErrServiceUnavailable
	}
	if redis_client.Client != nil && len(refs) > 0 {
		history, err := observedServices(ctx, refs)
		if err != nil {
			return fiber.ErrServiceUnavailable
		}
		for stop, list := range history {
			services[stop] = append(services[stop], list...)
		}
	}
	seen := map[string]bool{}
	ids := []string{}
	for _, list := range services {
		for _, ref := range list {
			if !seen[ref] {
				seen[ref] = true
				ids = append(ids, ref)
			}
		}
	}
	today := time.Now().In(loc)
	from, to := today.AddDate(0, 0, -6).Format(time.DateOnly), today.Format(time.DateOnly)
	rows, err := stationBuckets(ctx, refs, ids, from, to, loc)
	if err != nil {
		return fiber.ErrServiceUnavailable
	}
	payload, err := json.Marshal(fiber.Map{"from": from, "until": to, "timezone": stop.Timezone, "buckets": rows})
	if err != nil {
		return err
	}
	if redis_client.Client != nil {
		redis_client.Client.Set(ctx, key, payload, 15*time.Minute)
	}
	return c.Type("json").Send(payload)
}

func observedServices(ctx context.Context, refs []string) (map[string][]string, error) {
	commands := make(map[string]*redis.StringSliceCmd, len(refs))
	bounds := &redis.ZRangeBy{Min: "(" + strconv.FormatInt(time.Now().Unix(), 10), Max: "+inf"}
	_, err := redis_client.Client.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		for _, ref := range refs {
			commands[ref] = pipe.ZRangeByScore(ctx, journeyperformance.ObservedServicesKey(ref), bounds)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	result := make(map[string][]string, len(commands))
	for ref, cmd := range commands {
		result[ref] = cmd.Val()
	}
	return result, nil
}

// Read through the existing service/date index. Only matching calls leave
// MongoDB, and each visit to a loop stop is a separate sample.
func stationBuckets(ctx context.Context, refs, ids []string, from, to string, loc *time.Location) ([]reliabilityBucket, error) {
	pipeline := mongo.Pipeline{
		{{Key: "$match", Value: bson.M{"serviceid": bson.M{"$in": ids}, "servicedate": bson.M{"$gte": from, "$lt": to}}}},
		{{Key: "$project", Value: bson.M{"calls": bson.M{"$filter": bson.M{
			"input": bson.M{"$objectToArray": "$observedstops"}, "as": "call",
			// A revised schedule can leave a second version of the same call.
			// Use the run's baseline, as for terminal performance.
			"cond": bson.M{"$and": bson.A{
				bson.M{"$in": bson.A{"$$call.v.stopref", bson.M{"$literal": refs}}},
				bson.M{"$eq": bson.A{"$$call.v.schedulefingerprint", "$baselineschedulefingerprint"}},
			}},
		}}}}},
		{{Key: "$unwind", Value: "$calls"}},
		{{Key: "$replaceWith", Value: "$calls.v"}},
	}
	cur, err := database.GetCollection(journeyperformance.CollectionName).Aggregate(ctx, pipeline)
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	type key struct {
		day, event, evidence string
		hour                 int
	}
	buckets := map[key]*reliabilityBucket{}
	for cur.Next(ctx) {
		var call journeyperformance.ObservedStop
		if err := cur.Decode(&call); err != nil {
			return nil, err
		}
		for _, pair := range []struct {
			event string
			value *journeyperformance.StopTime
		}{{"arrival", call.Arrival}, {"departure", call.Departure}} {
			v := pair.value
			if v == nil || v.ScheduledAt.IsZero() || v.ActualAt.IsZero() || v.ActualAt.After(time.Now()) {
				continue
			}
			at := v.ScheduledAt.In(loc)
			k := key{at.Weekday().String(), pair.event, v.EvidenceClass, at.Hour()}
			if buckets[k] == nil {
				buckets[k] = &reliabilityBucket{Day: k.day, Hour: k.hour, Event: k.event, Evidence: k.evidence}
			}
			row := buckets[k]
			row.Samples++
			if v.DelaySeconds <= 300 && (pair.event == "arrival" || v.DelaySeconds >= -60) {
				row.OnTime++
			}
		}
	}
	rows := make([]reliabilityBucket, 0, len(buckets))
	for _, b := range buckets {
		rows = append(rows, *b)
	}
	return rows, cur.Err()
}
