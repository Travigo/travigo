package realtimestore

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/redis_client"
)

// Keep the service date and the following three days available. The last
// day is for publishing, so late writes have time to reach Mongo before expiry.
const dailyJourneyStatsRetentionDays = 4

const recordDailyJourneyStatsLua = `
local function recordDailyJourneyStats(seenKey, countsKey, expires, run, service)
	local added = redis.pcall('SADD', seenKey, run)
	if type(added) == 'table' then
		return 0
	end
	if added == 1 then
		-- If the seen set was evicted, restart the counts with it. Retaining
		-- the old Redis counts could count previously seen runs again.
		if redis.call('SCARD', seenKey) == 1 then
			redis.call('DEL', countsKey)
		end
		local count = redis.pcall('HINCRBY', countsKey, service, 1)
		if type(count) == 'table' then
			redis.call('SREM', seenKey, run)
			return 0
		end
		redis.call('EXPIREAT', seenKey, expires)
		redis.call('EXPIREAT', countsKey, expires)
	end
	return 1
end
`

var saveRealtimeJourneyWithDailyStatsScript = redis.NewScript(recordDailyJourneyStatsLua + `
redis.call('SET', KEYS[1], ARGV[1], 'EX', ARGV[2])
return recordDailyJourneyStats(KEYS[2], KEYS[3], ARGV[3], ARGV[4], ARGV[5])
`)

type dailyJourneyStatsObservation struct {
	date    string
	expires int64
	run     string
	service string
}

func journeyStatsObservation(journey *ctdf.RealtimeJourney, now time.Time) dailyJourneyStatsObservation {
	if journey.Journey == nil || journey.PrimaryIdentifier == "" {
		return dailyJourneyStatsObservation{}
	}
	service := realtimeJourneyServiceID(journey)
	if service == "" {
		return dailyJourneyStatsObservation{}
	}

	date := journey.JourneyRunDate
	if date.IsZero() {
		date = journey.CreationDateTime.UTC()
		if date.IsZero() {
			date = now.UTC()
		}
	}
	// Preserve the calendar label of the run date, even when it has a local offset.
	day := time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, time.UTC)
	closes := day.AddDate(0, 0, dailyJourneyStatsRetentionDays-1)
	if !closes.After(now) || day.After(now.UTC().Truncate(24*time.Hour).AddDate(0, 0, 1)) {
		return dailyJourneyStatsObservation{}
	}
	dateLabel := day.Format(ctdf.YearMonthDayFormat)

	run := journey.Journey.PrimaryIdentifier
	// The live rail ID stays stable when Darwin switches the underlying timetable.
	if run == "" || strings.HasPrefix(journey.PrimaryIdentifier, "gb-nationalrailrealtime-") {
		run = journey.PrimaryIdentifier
	} else if strings.HasPrefix(journey.PrimaryIdentifier, "gb-nationalrail-vstp-") {
		if uid := journey.Journey.OtherIdentifiers["TrainUID"]; uid != "" {
			run = "gb-nationalrailrealtime-" + dateLabel + ":" + uid
		}
	}
	if journey.SourceTripID != "" {
		// TfL bus arrivals use an internal iBus ID with no timetable trip ID
		// mapping. Keep those observations in a separate identifier namespace.
		run = "source-trip:" + journey.SourceTripID
	}
	// A run ID may be reused by another service. Prefix the exact service ID
	// with its length so delimiters in either identifier cannot cause collisions.
	member := dailyJourneyStatsMember(service, run)
	return dailyJourneyStatsObservation{date: dateLabel, expires: closes.AddDate(0, 0, 1).Unix(), run: member, service: service}
}

func dailyJourneyStatsMember(service, run string) string {
	return strconv.Itoa(len(service)) + ":" + service + run
}

func dailyJourneyStatsSeenKey(date string) string {
	return "stats:realtime-journey-daily:seen:" + date
}

func dailyJourneyStatsCountsKey(date string) string {
	return "stats:realtime-journey-daily:counts:" + date
}

func (observation dailyJourneyStatsObservation) keys() []string {
	return []string{dailyJourneyStatsSeenKey(observation.date), dailyJourneyStatsCountsKey(observation.date)}
}

type DailyJourneyRunReference struct {
	ServiceID string
	RunID     string
}

// MatchDailyJourneyRuns returns membership in the still-retained seen set.
// available is false when there is no set for the date, including after expiry.
func MatchDailyJourneyRuns(ctx context.Context, date string, runs []DailyJourneyRunReference) (matched []bool, available bool, err error) {
	if redis_client.Client == nil {
		return nil, false, nil
	}
	const batchSize = 1000
	key := dailyJourneyStatsSeenKey(date)
	var exists *redis.IntCmd
	batches := make([]*redis.BoolSliceCmd, 0, (len(runs)+batchSize-1)/batchSize)
	_, err = redis_client.Client.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		for start := 0; start < len(runs); start += batchSize {
			batch := runs[start:min(start+batchSize, len(runs))]
			members := make([]any, 0, len(batch))
			for _, run := range batch {
				members = append(members, dailyJourneyStatsMember(run.ServiceID, run.RunID))
			}
			batches = append(batches, pipe.SMIsMember(ctx, key, members...))
		}
		exists = pipe.Exists(ctx, key)
		return nil
	})
	if err != nil || exists.Val() == 0 {
		return nil, false, err
	}
	matched = make([]bool, 0, len(runs))
	for _, batch := range batches {
		matched = append(matched, batch.Val()...)
	}
	return matched, true, nil
}

// DailyJourneyServiceCounts reads the still-open service dates. A separate Redis
// command per date captures all service counts at one instant for that date.
func DailyJourneyServiceCounts(ctx context.Context, now time.Time) (map[string]map[string]int64, error) {
	today := now.UTC().Truncate(24 * time.Hour)
	reads := make(map[string]*redis.MapStringStringCmd, dailyJourneyStatsRetentionDays+1)
	_, err := redis_client.Client.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		for offset := 1 - dailyJourneyStatsRetentionDays; offset <= 1; offset++ {
			date := today.AddDate(0, 0, offset).Format(ctdf.YearMonthDayFormat)
			reads[date] = pipe.HGetAll(ctx, dailyJourneyStatsCountsKey(date))
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read realtime journey stats from Redis: %w", err)
	}
	counts := make(map[string]map[string]int64, len(reads))
	for date, read := range reads {
		values, err := read.Result()
		if err != nil {
			return nil, fmt.Errorf("read realtime journey stats for %s: %w", date, err)
		}
		services := make(map[string]int64, len(values))
		for service, value := range values {
			count, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("parse realtime journey count for %s on %s: %w", service, date, err)
			}
			services[service] = count
		}
		counts[date] = services
	}
	return counts, nil
}
