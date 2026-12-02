package developerapi

import (
	"encoding/csv"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
)

type usageBucket struct {
	Time              time.Time `json:"time"`
	Admitted          int64     `json:"admitted"`
	Throttled         int64     `json:"throttled"`
	Units             int64     `json:"units"`
	HandlerErrors     int64     `json:"handler_errors"`
	AdmissionFailures int64     `json:"admission_failures"`
	ClientErrors      int64     `json:"client_errors"`
	ServerErrors      int64     `json:"server_errors"`
	Errors            int64     `json:"errors"`
	ErrorRatePercent  float64   `json:"error_rate_percent"`
	Provisional       bool      `json:"provisional"`
}

type usageTotals struct {
	Admitted          int64   `json:"admitted"`
	Throttled         int64   `json:"throttled"`
	Units             int64   `json:"units"`
	HandlerErrors     int64   `json:"handler_errors"`
	AdmissionFailures int64   `json:"admission_failures"`
	ClientErrors      int64   `json:"client_errors"`
	ServerErrors      int64   `json:"server_errors"`
	Errors            int64   `json:"errors"`
	ErrorRatePercent  float64 `json:"error_rate_percent"`
}

func getUsage(c *fiber.Ctx) error {
	account, err := ownerAccount(c)
	if err != nil {
		return accountError(c, err)
	}
	from, to, resolution, err := usageRange(c)
	if err != nil {
		return problem(c, fiber.StatusBadRequest, "invalid_range", err.Error())
	}
	filter := bson.M{"account_id": account.ID, "hour": bson.M{"$gte": from, "$lt": to}}
	if appID := c.Query("app_id"); appID != "" {
		id, err := primitive.ObjectIDFromHex(appID)
		if err != nil {
			return notFound(c)
		}
		if _, err := appForOwner(c, account.ID, id); err != nil {
			if errors.Is(err, mongo.ErrNoDocuments) {
				return notFound(c)
			}
			return httpError(c, err, "App lookup")
		}
		filter["app_id"] = id
	}
	if keyID := c.Query("key_id"); keyID != "" {
		var key keyRecord
		if err := database.GetCollection(keysCollection).FindOne(c.UserContext(), bson.M{"public_id": keyID, "account_id": account.ID}).Decode(&key); err != nil {
			if errors.Is(err, mongo.ErrNoDocuments) {
				return notFound(c)
			}
			return httpError(c, err, "Key lookup")
		}
		if appID, ok := filter["app_id"]; ok && appID != key.AppID {
			return notFound(c)
		}
		filter["key_id"] = keyID
	}
	if operationID := c.Query("operation_id"); operationID != "" {
		found := false
		for _, operation := range operations {
			if operation.ID == operationID {
				found = true
				break
			}
		}
		if !found {
			return problem(c, fiber.StatusBadRequest, "invalid_operation", "operation_id is not supported")
		}
		filter["operation_id"] = operationID
	}
	pipeline := mongo.Pipeline{
		{{Key: "$match", Value: filter}},
		{{Key: "$group", Value: bson.M{
			"_id":      bson.M{"hour": "$hour", "outcome": "$outcome", "status_class": "$status_class"},
			"requests": bson.M{"$sum": "$requests"}, "units": bson.M{"$sum": "$units"},
			"handler_errors": bson.M{"$sum": "$handler_errors"}, "recorded_at": bson.M{"$max": "$recorded_at"},
		}}},
		{{Key: "$project", Value: bson.M{
			"_id": 0, "hour": "$_id.hour", "outcome": "$_id.outcome", "status_class": "$_id.status_class", "requests": 1,
			"units": 1, "handler_errors": 1, "recorded_at": 1,
		}}},
	}
	cursor, err := database.GetCollection(usageCollection).Aggregate(c.UserContext(), pipeline)
	if err != nil {
		return httpError(c, err, "Usage query")
	}
	defer cursor.Close(c.UserContext())
	var records []usageRecord
	if err := cursor.All(c.UserContext(), &records); err != nil {
		return httpError(c, err, "Usage query")
	}
	buckets, totals, lastRecorded := aggregateUsage(records, from, to, resolution)
	if c.Query("format") == "csv" {
		c.Set(fiber.HeaderContentType, "text/csv; charset=utf-8")
		c.Set("Content-Disposition", "attachment; filename=travigo-usage.csv")
		c.Set(fiber.HeaderCacheControl, "no-store")
		writer := csv.NewWriter(c)
		_ = writer.Write([]string{"time", "admitted", "throttled", "units", "client_errors", "server_errors", "error_rate_percent", "handler_errors", "admission_failures", "provisional"})
		for _, bucket := range buckets {
			_ = writer.Write([]string{bucket.Time.Format(time.RFC3339), strconv.FormatInt(bucket.Admitted, 10), strconv.FormatInt(bucket.Throttled, 10), strconv.FormatInt(bucket.Units, 10), strconv.FormatInt(bucket.ClientErrors, 10), strconv.FormatInt(bucket.ServerErrors, 10), strconv.FormatFloat(bucket.ErrorRatePercent, 'f', 2, 64), strconv.FormatInt(bucket.HandlerErrors, 10), strconv.FormatInt(bucket.AdmissionFailures, 10), strconv.FormatBool(bucket.Provisional)})
		}
		writer.Flush()
		return writer.Error()
	}
	c.Set(fiber.HeaderCacheControl, "no-store")
	current := time.Now().UTC().Truncate(map[bool]time.Duration{true: time.Hour, false: 24 * time.Hour}[resolution == "hour"])
	return c.JSON(fiber.Map{
		"buckets": buckets, "totals": totals, "last_recorded_at": lastRecorded,
		"freshness": fiber.Map{"expected_delay_seconds": 60, "provisional_bucket_start": current, "provisional_bucket_end": current.Add(map[bool]time.Duration{true: time.Hour, false: 24 * time.Hour}[resolution == "hour"])},
	})
}

func usageRange(c *fiber.Ctx) (time.Time, time.Time, string, error) {
	now := time.Now().UTC()
	currentHour := now.Truncate(time.Hour)
	latestBoundary := currentHour.Add(time.Hour)
	to := latestBoundary
	from := latestBoundary.Add(-7 * 24 * time.Hour)
	if value := c.Query("from"); value != "" {
		parsed, err := parseUsageBoundary(value)
		if err != nil {
			return time.Time{}, time.Time{}, "", fmt.Errorf("from must be a UTC hour boundary")
		}
		from = parsed
	}
	if value := c.Query("to"); value != "" {
		parsed, err := parseUsageBoundary(value)
		if err != nil {
			return time.Time{}, time.Time{}, "", fmt.Errorf("to must be a UTC hour boundary")
		}
		to = parsed
	}
	if !hourBoundary(from) || !hourBoundary(to) || !from.Before(to) || to.Sub(from) > 90*24*time.Hour || from.Before(currentHour.Add(-90*24*time.Hour)) || to.After(latestBoundary) {
		return time.Time{}, time.Time{}, "", fmt.Errorf("from and to must be UTC hour boundaries within a 90 day range")
	}
	resolution := c.Query("resolution", "day")
	if resolution != "hour" && resolution != "day" {
		return time.Time{}, time.Time{}, "", fmt.Errorf("resolution must be hour or day")
	}
	return from, to, resolution, nil
}

func parseUsageBoundary(value string) (time.Time, error) {
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, err
	}
	_, offset := parsed.Zone()
	if offset != 0 || !hourBoundary(parsed) {
		return time.Time{}, errors.New("not a UTC hour boundary")
	}
	return parsed.UTC(), nil
}

func hourBoundary(value time.Time) bool {
	_, offset := value.Zone()
	return offset == 0 && value.Minute() == 0 && value.Second() == 0 && value.Nanosecond() == 0
}

func aggregateUsage(records []usageRecord, from, to time.Time, resolution string) ([]usageBucket, usageTotals, *time.Time) {
	step := time.Hour
	if resolution == "day" {
		step = 24 * time.Hour
	}
	currentBucket := time.Now().UTC().Truncate(step)
	byTime := make(map[int64]*usageBucket)
	var last *time.Time
	for _, record := range records {
		bucketTime := record.Hour.UTC().Truncate(step)
		key := bucketTime.Unix()
		bucket := byTime[key]
		if bucket == nil {
			bucket = &usageBucket{Time: bucketTime}
			byTime[key] = bucket
		}
		switch record.Outcome {
		case "admitted":
			bucket.Admitted += record.Requests
			bucket.Units += record.Units
			bucket.HandlerErrors += record.HandlerErrors
			switch record.StatusClass {
			case "4xx":
				bucket.ClientErrors += record.Requests
			case "5xx":
				bucket.ServerErrors += record.Requests
			default:
				if record.StatusClass == "" && record.HandlerErrors > 0 {
					bucket.ServerErrors += record.HandlerErrors
				}
			}
		case "throttled":
			bucket.Throttled += record.Requests
		case "admission_failure":
			bucket.AdmissionFailures += record.Requests
		}
		if last == nil || record.RecordedAt.After(*last) {
			recorded := record.RecordedAt
			last = &recorded
		}
	}
	bucketStart := from.UTC().Truncate(step)
	buckets := make([]usageBucket, 0, int((to.Sub(bucketStart)+step-1)/step))
	totals := usageTotals{}
	for bucketTime := bucketStart; bucketTime.Before(to); bucketTime = bucketTime.Add(step) {
		bucket := usageBucket{Time: bucketTime}
		if existing := byTime[bucketTime.Unix()]; existing != nil {
			bucket = *existing
		}
		bucket.Errors = bucket.ClientErrors + bucket.ServerErrors
		if bucket.Admitted > 0 {
			bucket.ErrorRatePercent = float64(bucket.Errors) * 100 / float64(bucket.Admitted)
		}
		bucket.Provisional = bucketTime.Equal(currentBucket)
		buckets = append(buckets, bucket)
		totals.Admitted += bucket.Admitted
		totals.Throttled += bucket.Throttled
		totals.Units += bucket.Units
		totals.HandlerErrors += bucket.HandlerErrors
		totals.AdmissionFailures += bucket.AdmissionFailures
		totals.ClientErrors += bucket.ClientErrors
		totals.ServerErrors += bucket.ServerErrors
		totals.Errors += bucket.Errors
	}
	if totals.Admitted > 0 {
		totals.ErrorRatePercent = float64(totals.Errors) * 100 / float64(totals.Admitted)
	}
	return buckets, totals, last
}
