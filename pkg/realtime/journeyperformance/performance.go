package journeyperformance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/redis_client"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const (
	CollectionName           = database.RealtimeJourneyPerformanceCollectionName
	ObservationStream        = "realtime-journey:performance-observations"
	consumerGroup            = "journey-performance"
	consumerClaimIdle        = 20 * time.Second
	observationTimeout       = 8 * time.Second
	performanceRetentionDays = 7
	enqueueRetryCount        = 3
)

const (
	EventArrival   = "arrival"
	EventDeparture = "departure"
)

const (
	EvidenceForecast       = "forecast"
	EvidenceProviderActual = "provider_actual"
	EvidenceAtStop         = "observed_at_stop"
	EvidenceGPS            = "gps_estimate"
)

// Observation is a source-qualified stop event or estimate. ScheduledAt is frozen
// into the record so timetable imports cannot rewrite the historic delay.
type Observation struct {
	RunID               string    `json:"runId"`
	JourneyID           string    `json:"journeyId"`
	ServiceID           string    `json:"serviceId,omitempty"`
	OperatorID          string    `json:"operatorId,omitempty"`
	DatasetID           string    `json:"datasetId,omitempty"`
	ServiceDate         string    `json:"serviceDate"`
	TransportType       string    `json:"transportType,omitempty"`
	DepartureTimezone   string    `json:"departureTimezone,omitempty"`
	StopRef             string    `json:"stopRef"`
	CallIndex           int       `json:"callIndex"`
	TerminalCallIndex   int       `json:"terminalCallIndex"`
	TerminalStopRef     string    `json:"terminalStopRef"`
	EventType           string    `json:"eventType"`
	ScheduledAt         time.Time `json:"scheduledAt"`
	ActualAt            time.Time `json:"actualAt"`
	RecordedAt          time.Time `json:"recordedAt"`
	RevisionAt          time.Time `json:"revisionAt,omitempty"`
	ScheduleFingerprint string    `json:"scheduleFingerprint"`
	TerminalEligible    bool      `json:"terminalEligible"`
	Source              string    `json:"source"`
	Confidence          string    `json:"confidence"`
	EvidenceClass       string    `json:"evidenceClass"`
	SourceRevision      string    `json:"sourceRevision,omitempty"`
}

// StopTime records the selected time against its schedule. EvidenceClass distinguishes estimates from actuals.
type StopTime struct {
	ScheduledAt         time.Time `bson:"scheduledat" json:"scheduledAt"`
	ActualAt            time.Time `bson:"actualat" json:"actualAt"`
	DelaySeconds        float64   `bson:"delayseconds" json:"delaySeconds"`
	RecordedAt          time.Time `bson:"recordedat" json:"recordedAt"`
	RevisionAt          time.Time `bson:"revisionat,omitempty" json:"revisionAt,omitempty"`
	ScheduleFingerprint string    `bson:"-" json:"scheduleFingerprint"`
	Source              string    `bson:"source" json:"source"`
	DatasetID           string    `bson:"datasetid" json:"datasetId,omitempty"`
	Confidence          string    `bson:"confidence" json:"confidence"`
	EvidenceClass       string    `bson:"evidenceclass" json:"evidenceClass"`
	SourceRevision      string    `bson:"sourcerevision,omitempty" json:"sourceRevision,omitempty"`
}

// ObservedStop keeps selected event times keyed by the stop occurrence index.
// Stop references alone are ambiguous on loop routes.
type ObservedStop struct {
	StopRef             string    `bson:"stopref" json:"stopRef"`
	CallIndex           int       `bson:"callindex" json:"callIndex"`
	ScheduleFingerprint string    `bson:"schedulefingerprint" json:"-"`
	Arrival             *StopTime `bson:"arrival,omitempty" json:"arrival,omitempty"`
	Departure           *StopTime `bson:"departure,omitempty" json:"departure,omitempty"`
}

// TerminalArrivalPointer keeps only the aggregate delay and a reference to the
// selected full stop observation.
type TerminalArrivalPointer struct {
	ScheduledAt         time.Time `bson:"scheduledat,omitempty"`
	ActualAt            time.Time `bson:"actualat,omitempty"`
	RevisionAt          time.Time `bson:"revisionat,omitempty"`
	DelaySeconds        float64   `bson:"delayseconds"`
	RecordedAt          time.Time `bson:"recordedat,omitempty"`
	ScheduleFingerprint string    `bson:"schedulefingerprint,omitempty"`
	Source              string    `bson:"source,omitempty"`
	DatasetID           string    `bson:"datasetid,omitempty"`
	Confidence          string    `bson:"confidence,omitempty"`
	EvidenceClass       string    `bson:"evidenceclass,omitempty"`
	SourceRevision      string    `bson:"sourcerevision,omitempty"`
	StopKey             string    `bson:"stopkey,omitempty"`
}

// RunPerformance stores one service run and its incrementally observed calls.
type RunPerformance struct {
	RunID                       string                  `bson:"_id" json:"runId"`
	JourneyID                   string                  `bson:"journeyid" json:"journeyId"`
	ServiceID                   string                  `bson:"serviceid" json:"serviceId"`
	OperatorID                  string                  `bson:"operatorid,omitempty" json:"operatorId,omitempty"`
	ServiceDate                 string                  `bson:"servicedate" json:"serviceDate"`
	TransportType               string                  `bson:"transporttype,omitempty" json:"transportType,omitempty"`
	DepartureTimezone           string                  `bson:"departuretimezone,omitempty" json:"departureTimezone,omitempty"`
	TerminalCallIndex           int                     `bson:"terminalcallindex" json:"terminalCallIndex"`
	TerminalStopRef             string                  `bson:"terminalstopref" json:"terminalStopRef"`
	BaselineScheduleFingerprint string                  `bson:"baselineschedulefingerprint,omitempty" json:"-"`
	ObservedStops               map[string]ObservedStop `bson:"observedstops" json:"observedStops"`
	TerminalArrival             *StopTime               `bson:"-" json:"terminalArrival,omitempty"`
	TerminalArrivalRef          *TerminalArrivalPointer `bson:"terminalarrival,omitempty" json:"-"`
	UpdatedAt                   time.Time               `bson:"updatedat" json:"updatedAt"`
	ExpiresAt                   time.Time               `bson:"expiresat" json:"-"`
}

// NewActualObservation normalizes confirmed provider times against the timetable.
func NewActualObservation(
	realtimeJourney *ctdf.RealtimeJourney,
	callIndex int,
	eventType string,
	actualAt time.Time,
	source string,
	datasetID string,
	confidence string,
	sourceRevision string,
	revisionAt time.Time,
	recordedAt time.Time,
) (Observation, bool) {
	if realtimeJourney == nil || realtimeJourney.Journey == nil || realtimeJourney.Journey.PrimaryIdentifier == "" || callIndex < 0 || actualAt.IsZero() ||
		(eventType != EventArrival && eventType != EventDeparture) {
		return Observation{}, false
	}
	journey := realtimeJourney.Journey
	call := journey.StopCall(callIndex)
	if call == nil || call.StopRef == "" || realtimeJourney.JourneyRunDate.IsZero() {
		return Observation{}, false
	}

	serviceID := journey.ServiceRef
	operatorID := journey.OperatorRef
	transportType := ""
	if realtimeJourney.Service != nil {
		if serviceID == "" {
			serviceID = realtimeJourney.Service.PrimaryIdentifier
		}
		if operatorID == "" {
			operatorID = realtimeJourney.Service.OperatorRef
		}
		transportType = string(realtimeJourney.Service.TransportType)
	}
	serviceDate := ServiceDay(realtimeJourney, actualAt.Location())
	boardType := ctdf.BoardTypeArrival
	if eventType == EventDeparture {
		boardType = ctdf.BoardTypeDeparture
	}
	var scheduledAt time.Time
	legIndex := 0
	for origin, destination := range journey.LegCalls() {
		if (eventType == EventArrival && destination == call) || (eventType == EventDeparture && origin == call) {
			scheduledAt = ctdf.ScheduledTimeOnServiceDate(journey, legIndex, serviceDate, boardType)
			break
		}
		legIndex++
	}
	if scheduledAt.IsZero() {
		return Observation{}, false
	}
	delay := actualAt.Sub(scheduledAt)
	if delay < -24*time.Hour || delay > 24*time.Hour {
		return Observation{}, false
	}
	terminalCallIndex := -1
	terminalStopRef := ""
	for index, terminalCall := range journey.StopCalls() {
		terminalCallIndex = index
		if terminalCall != nil {
			terminalStopRef = terminalCall.StopRef
		}
	}
	if terminalCallIndex < callIndex {
		return Observation{}, false
	}
	if recordedAt.IsZero() {
		recordedAt = time.Now()
	}
	dateLabel := serviceDate.Format("2006-01-02")
	return Observation{
		RunID:     fmt.Sprintf("%s:%s", journey.PrimaryIdentifier, dateLabel),
		JourneyID: journey.PrimaryIdentifier, ServiceID: serviceID, OperatorID: operatorID,
		DatasetID: datasetID, ServiceDate: dateLabel, TransportType: transportType, DepartureTimezone: journey.DepartureTimezone,
		StopRef: call.StopRef, CallIndex: callIndex, TerminalCallIndex: terminalCallIndex, TerminalStopRef: terminalStopRef,
		EventType: eventType, ScheduledAt: scheduledAt.UTC(), ActualAt: actualAt.UTC(),
		RecordedAt: recordedAt.UTC(), RevisionAt: revisionAt.UTC(), ScheduleFingerprint: ScheduleFingerprint(journey),
		TerminalEligible: journey.ScheduleAmendmentRef == "",
		Source:           source, Confidence: confidence, EvidenceClass: EvidenceProviderActual,
		SourceRevision: sourceRevision,
	}, true
}

// NewArrivalEstimate uses the same schedule and run identity as confirmed
// events. Only a terminal forecast is needed for forecast punctuality.
func NewArrivalEstimate(run *ctdf.RealtimeJourney, index int, at, recorded time.Time, source, dataset, evidence string) (Observation, bool) {
	if recorded.IsZero() || (evidence != EvidenceForecast && evidence != EvidenceGPS && evidence != EvidenceAtStop) {
		return Observation{}, false
	}
	obs, ok := NewActualObservation(run, index, EventArrival, at, source, dataset, evidence, "", time.Time{}, recorded)
	if !ok || (evidence == EvidenceForecast && (at.Before(recorded) || index != obs.TerminalCallIndex)) {
		return Observation{}, false
	}
	obs.EvidenceClass = evidence
	return obs, true
}

// ServiceDay treats the operating date as a label in the timetable zone.
func ServiceDay(run *ctdf.RealtimeJourney, fallback *time.Location) time.Time {
	day := run.JourneyRunDate
	location := performanceLocation(run.Journey.DepartureTimezone, fallback)
	return time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, location)
}

// ScheduleFingerprint identifies a specific sequence of calls and times.
func ScheduleFingerprint(journey *ctdf.Journey) string {
	hash := sha256.New()
	_, _ = fmt.Fprintf(hash, "%s\n%s\n", journey.PrimaryIdentifier, journey.DepartureTimezone)
	for index, call := range journey.Calls {
		_, _ = fmt.Fprintf(hash, "%d|%s|%s|%s|%t|%t\n", index, call.StopRef,
			call.Arrival.Format(time.RFC3339Nano), call.Departure.Format(time.RFC3339Nano), call.Start, call.End)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// TerminalArrivalSummary contains the distribution of observed terminal
// arrivals for one service and service-date range.
type TerminalArrivalSummary struct {
	EvidenceClass        string  `bson:"_id" json:"evidenceClass"`
	SampleCount          int64   `bson:"samplecount" json:"sampleCount"`
	Within2MinutesCount  int64   `bson:"within2minutescount" json:"within2MinutesCount"`
	Within5MinutesCount  int64   `bson:"within5minutescount" json:"within5MinutesCount"`
	Within10MinutesCount int64   `bson:"within10minutescount" json:"within10MinutesCount"`
	AverageDelaySeconds  float64 `bson:"averagedelayseconds" json:"averageDelaySeconds"`
}

var acknowledgeObservationScript = redis.NewScript(`
local pending = redis.call('XPENDING', KEYS[1], ARGV[1], ARGV[2], ARGV[2], 1)
if #pending > 0 and pending[1][2] == ARGV[3] then
	if KEYS[2] then
        local previous = redis.call('ZSCORE', KEYS[2], ARGV[4])
        if not previous or tonumber(previous) < tonumber(ARGV[5]) then
            redis.call('ZADD', KEYS[2], ARGV[5], ARGV[4])
            redis.call('ZREMRANGEBYSCORE', KEYS[2], '-inf', ARGV[6])
            redis.call('EXPIRE', KEYS[2], 691200)
        end
    end
    redis.call('XACK', KEYS[1], ARGV[1], ARGV[2])
	return redis.call('XDEL', KEYS[1], ARGV[2])
end
return 0
`)

// Enqueue persists a normalized source observation in Redis. The consumer
// group retries Mongo writes without holding up live tracking.
func Enqueue(ctx context.Context, observation Observation) error {
	if err := validateObservation(observation); err != nil {
		return err
	}
	if redis_client.Client == nil {
		return errors.New("redis client is not initialized")
	}
	if observation.RecordedAt.IsZero() {
		observation.RecordedAt = time.Now().UTC()
	}
	encoded, err := json.Marshal(observation)
	if err != nil {
		return err
	}
	args := &redis.XAddArgs{
		Stream: ObservationStream,
		Values: map[string]interface{}{"observation": encoded},
	}
	for attempt := 0; attempt < enqueueRetryCount; attempt++ {
		if err = redis_client.Client.XAdd(ctx, args).Err(); err == nil {
			return nil
		}
		if attempt+1 == enqueueRetryCount {
			break
		}
		select {
		case <-time.After(time.Duration(attempt+1) * 100 * time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return err
}

func validateObservation(observation Observation) error {
	if observation.EvidenceClass != EvidenceProviderActual && observation.EvidenceClass != EvidenceAtStop && observation.EvidenceClass != EvidenceGPS && observation.EvidenceClass != EvidenceForecast {
		return errors.New("unknown performance evidence")
	}
	if observation.EvidenceClass == EvidenceForecast && (observation.RecordedAt.IsZero() || observation.ActualAt.Before(observation.RecordedAt) || observation.EventType != EventArrival || observation.CallIndex != observation.TerminalCallIndex) {
		return errors.New("invalid terminal forecast")
	}
	if observation.RunID == "" || observation.JourneyID == "" ||
		observation.StopRef == "" || observation.CallIndex < 0 || observation.TerminalCallIndex < observation.CallIndex ||
		observation.ServiceDate == "" || observation.TerminalStopRef == "" || observation.ScheduledAt.IsZero() || observation.ActualAt.IsZero() ||
		len(observation.ScheduleFingerprint) != sha256.Size*2 || (observation.EventType != EventArrival && observation.EventType != EventDeparture) ||
		observation.Source == "" || observation.Confidence == "" || observation.EvidenceClass == "" {
		return errors.New("incomplete journey performance observation")
	}
	if _, err := hex.DecodeString(observation.ScheduleFingerprint); err != nil {
		return errors.New("invalid journey performance schedule fingerprint")
	}
	if _, err := time.Parse("2006-01-02", observation.ServiceDate); err != nil {
		return errors.New("invalid journey performance service date")
	}
	return nil
}

// Run consumes queued observations until ctx is cancelled. Start it from any
// realtime process that accepts performance observations.
func Run(ctx context.Context) {
	client := redis_client.Client
	if client == nil {
		return
	}
	host, _ := os.Hostname()
	consumer := fmt.Sprintf("%s-%d", host, os.Getpid())
	indexesReady := false
	for ctx.Err() == nil {
		if !indexesReady {
			indexCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			err := database.EnsureRealtimeJourneyPerformanceIndexes(indexCtx)
			cancel()
			if err != nil {
				log.Warn().Err(err).Msg("Journey performance indexes unavailable")
				select {
				case <-time.After(time.Second):
				case <-ctx.Done():
				}
				continue
			}
			indexesReady = true
		}
		err := client.XGroupCreateMkStream(ctx, ObservationStream, consumerGroup, "0").Err()
		if err == nil || strings.HasPrefix(err.Error(), "BUSYGROUP ") {
			err = consume(ctx, consumer)
		}
		if ctx.Err() != nil {
			return
		}
		log.Warn().Err(err).Msg("Journey performance observation queue unavailable")
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
		}
	}
}

func consume(ctx context.Context, consumer string) error {
	client := redis_client.Client
	cursor := "0-0"
	var nextClaim time.Time
	for ctx.Err() == nil {
		if !time.Now().Before(nextClaim) {
			messages, next, err := client.XAutoClaim(ctx, &redis.XAutoClaimArgs{
				Stream: ObservationStream, Group: consumerGroup, Consumer: consumer,
				MinIdle: consumerClaimIdle, Start: cursor, Count: 16,
			}).Result()
			if err != nil {
				return err
			}
			cursor = next
			if cursor == "0-0" {
				nextClaim = time.Now().Add(time.Second)
			}
			if len(messages) != 0 {
				if err := processMessages(ctx, consumer, messages); err != nil {
					return err
				}
				continue
			}
		}

		streams, err := client.XReadGroup(ctx, &redis.XReadGroupArgs{
			Group: consumerGroup, Consumer: consumer,
			Streams: []string{ObservationStream, ">"}, Count: 32, Block: time.Second,
		}).Result()
		if errors.Is(err, redis.Nil) {
			continue
		}
		if err != nil {
			return err
		}
		for _, stream := range streams {
			if err := processMessages(ctx, consumer, stream.Messages); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

type observationAck struct {
	id            string
	end           int // exclusive end of this observation's ordered Mongo writes
	service, stop string
	expiry        int64
	rejected      bool
}

func processMessages(ctx context.Context, consumer string, messages []redis.XMessage) error {
	workCtx, cancel := context.WithTimeout(ctx, observationTimeout)
	defer cancel()
	writes := make([]mongo.WriteModel, 0, 3*len(messages))
	acks := make([]observationAck, 0, len(messages))
	for _, message := range messages {
		var data []byte
		switch encoded := message.Values["observation"].(type) {
		case string:
			data = []byte(encoded)
		case []byte:
			data = encoded
		}
		var observation Observation
		ack := observationAck{id: message.ID}
		if json.Unmarshal(data, &observation) != nil || validateObservation(observation) != nil {
			log.Warn().Str("stream_id", message.ID).Msg("Dropping invalid journey performance observation")
		} else {
			writes = appendObservationWrites(writes, observation)
			if observation.ServiceID != "" && observation.TerminalEligible {
				ack.service, ack.stop = observation.ServiceID, observation.StopRef
				ack.expiry = observationExpiry(observation.ServiceDate, observation.DepartureTimezone).Unix()
			}
		}
		ack.end = len(writes)
		acks = append(acks, ack)
	}
	processed, storeErr := storeObservations(workCtx, writes, acks)
	if storeErr != nil {
		storeErr = fmt.Errorf("persist journey performance observations: %w", storeErr)
	}
	// Use the consumer context even if Mongo's deadline expired. A later
	// uncertain write must not prevent progress on confirmed observations.
	pipe := redis_client.Client.Pipeline()
	for _, ack := range acks[:processed] {
		if ack.rejected {
			continue
		}
		keys := []string{ObservationStream}
		args := []any{consumerGroup, ack.id, consumer}
		if ack.service != "" {
			keys = append(keys, ObservedServicesKey(ack.stop))
			args = append(args, ack.service, ack.expiry, time.Now().Unix())
		}
		// EVAL also works on a fresh Redis. The script checks ownership again
		// before updating service history and deleting the stream entry.
		acknowledgeObservationScript.Eval(ctx, pipe, keys, args...)
	}
	_, ackErr := pipe.Exec(ctx)
	return errors.Join(storeErr, ackErr)
}

func ObservedServicesKey(stop string) string { return "journey-performance:services:" + stop }

// Return the processed prefix. Indexed rejections within it stay pending.
// On uncertain outcomes, exclude the entire in-flight command and its suffix.
func storeObservations(ctx context.Context, writes []mongo.WriteModel, acks []observationAck) (int, error) {
	// Keep the happy path to one command. After a conflict, send at most
	// the retry and its neighbour so stale runs cannot repeatedly resend
	// the entire suffix. Keep event, baseline and projection writes ordered.
	window := len(acks)
	start := 0
	for i := 0; i < len(acks); {
		next := min(i+window, len(acks))
		end := acks[next-1].end
		if start == end {
			i = next
			continue
		}
		_, err := database.GetCollection(CollectionName).BulkWrite(ctx, writes[start:end], options.BulkWrite().SetOrdered(true))
		if err == nil {
			start, i = end, next
			continue
		}
		var bulk mongo.BulkWriteException
		if !errors.As(err, &bulk) || bulk.WriteConcernError != nil || len(bulk.WriteErrors) != 1 {
			return i, err
		}
		failure := bulk.WriteErrors[0]
		if failure.Index < 0 || failure.Index >= end-start {
			return i, err
		}
		index := start + failure.Index
		for acks[i].end <= index {
			i++
		}
		window = 2
		failed := writes[index].(*mongo.UpdateOneModel)
		if failure.Code == 11000 && failed.Upsert != nil && *failed.Upsert {
			// An existing run may have stronger evidence. Retry its conditional
			// update once without inserting, then repair any terminal projection.
			failed.SetUpsert(false)
			start = index
			continue
		}
		// Ordered execution stopped at a known write. Leave its entire
		// observation pending for reclaim, skipping any dependent writes.
		log.Warn().Str("stream_id", acks[i].id).Int("code", failure.Code).Msg("Journey performance observation rejected by MongoDB")
		acks[i].rejected = true
		start = acks[i].end
		i++
	}
	return len(acks), nil
}

// CallKey is the occurrence key used in the observedstops document.
func CallKey(index int, fingerprint string) string {
	return "call" + strconv.Itoa(index) + "_" + fingerprint[:min(24, len(fingerprint))]
}

func appendObservationWrites(writes []mongo.WriteModel, observation Observation) []mongo.WriteModel {
	if observation.RecordedAt.IsZero() {
		observation.RecordedAt = time.Now().UTC()
	}
	actualAt := observation.ActualAt.UTC()
	scheduledAt := observation.ScheduledAt.UTC()
	event := StopTime{
		ScheduledAt: scheduledAt, ActualAt: actualAt,
		DelaySeconds: actualAt.Sub(scheduledAt).Seconds(),
		RecordedAt:   observation.RecordedAt.UTC(),
		RevisionAt:   observation.RevisionAt.UTC(),
		Source:       observation.Source, DatasetID: observation.DatasetID,
		Confidence: observation.Confidence, EvidenceClass: observation.EvidenceClass,
		SourceRevision: observation.SourceRevision,
	}
	stopKey := CallKey(observation.CallIndex, observation.ScheduleFingerprint)
	basePath := "observedstops." + stopKey
	eventPath := basePath + "." + observation.EventType
	expiresAt := observationExpiry(observation.ServiceDate, observation.DepartureTimezone)
	filter := bson.M{"_id": observation.RunID}
	filter["$or"] = evidenceConditions(eventPath, event)
	update := bson.M{
		"$setOnInsert": bson.M{
			"journeyid":         observation.JourneyID,
			"serviceid":         observation.ServiceID,
			"operatorid":        observation.OperatorID,
			"servicedate":       observation.ServiceDate,
			"transporttype":     observation.TransportType,
			"departuretimezone": observation.DepartureTimezone,
		},
		"$set": bson.M{
			basePath + ".stopref":             observation.StopRef,
			basePath + ".callindex":           observation.CallIndex,
			basePath + ".schedulefingerprint": observation.ScheduleFingerprint,
			eventPath:                         event,
			"expiresat":                       expiresAt,
		},
		"$max": bson.M{"updatedat": event.RecordedAt},
	}
	writes = append(writes, mongo.NewUpdateOneModel().SetFilter(filter).SetUpdate(update).SetUpsert(true))
	if observation.TerminalEligible {
		// Adjusted timetable observations can populate stop history, but they
		// cannot choose the endpoint used by the punctuality denominator.
		writes = append(writes, mongo.NewUpdateOneModel().SetFilter(bson.M{
			"_id":                         observation.RunID,
			"baselineschedulefingerprint": bson.M{"$exists": false},
		}).SetUpdate(bson.M{"$set": bson.M{
			"terminalcallindex":           observation.TerminalCallIndex,
			"terminalstopref":             observation.TerminalStopRef,
			"baselineschedulefingerprint": observation.ScheduleFingerprint,
		}}))
	}
	terminalArrivalCandidate := observation.TerminalEligible && observation.EventType == EventArrival &&
		observation.CallIndex == observation.TerminalCallIndex && observation.StopRef == observation.TerminalStopRef
	if !terminalArrivalCandidate {
		return writes
	}
	// Repair the compact terminal projection even when the stop event was
	// already stored. The stream may be replayed after a crash between these
	// two idempotent writes.
	selectedEventFilter := bson.M{
		"_id":                             observation.RunID,
		basePath + ".schedulefingerprint": observation.ScheduleFingerprint,
		eventPath + ".scheduledat":        scheduledAt,
		eventPath + ".actualat":           actualAt,
		eventPath + ".recordedat":         event.RecordedAt,
		eventPath + ".source":             event.Source,
		eventPath + ".datasetid":          event.DatasetID,
		eventPath + ".evidenceclass":      event.EvidenceClass,
	}
	if event.RevisionAt.IsZero() {
		selectedEventFilter[eventPath+".revisionat"] = bson.M{"$exists": false}
	} else {
		selectedEventFilter[eventPath+".revisionat"] = event.RevisionAt
	}
	if event.SourceRevision == "" {
		selectedEventFilter[eventPath+".sourcerevision"] = bson.M{"$exists": false}
	} else {
		selectedEventFilter[eventPath+".sourcerevision"] = event.SourceRevision
	}
	// Check the selected event and baseline atomically in the update.
	selectedEventFilter["terminalcallindex"] = observation.TerminalCallIndex
	selectedEventFilter["terminalstopref"] = observation.TerminalStopRef
	selectedEventFilter["baselineschedulefingerprint"] = observation.ScheduleFingerprint
	terminal := TerminalArrivalPointer{
		DelaySeconds:  event.DelaySeconds,
		EvidenceClass: event.EvidenceClass,
		StopKey:       stopKey,
	}
	// Keep forecasts out of completed statistics until their ETA has passed.
	if event.EvidenceClass == EvidenceForecast {
		terminal.ActualAt = event.ActualAt
	}
	return append(writes, mongo.NewUpdateOneModel().SetFilter(selectedEventFilter).SetUpdate(bson.M{"$set": bson.M{"terminalarrival": terminal}}))
}

// A dwell can generate many samples. Keep the earliest sighting at the
// strongest evidence level, regardless of the order consumers process them.
func evidenceConditions(path string, event StopTime) bson.A {
	class := path + ".evidenceclass"
	if event.EvidenceClass == EvidenceProviderActual {
		// Prefer second-resolution TRUST over minute-resolution Darwin actuals.
		fresh := observationFreshnessConditions(path, event)
		if event.Source == "Darwin" {
			fresh = bson.A{bson.M{path + ".source": bson.M{"$ne": "TRUST"}, "$or": fresh}}
		} else if event.Source == "TRUST" {
			fresh = append(fresh, bson.M{path + ".source": "Darwin"})
		}
		return append(fresh, bson.M{class: bson.M{"$in": bson.A{EvidenceGPS, EvidenceAtStop, EvidenceForecast}}})
	}
	if event.EvidenceClass == EvidenceForecast {
		return bson.A{bson.M{path: bson.M{"$exists": false}}, bson.M{class: EvidenceForecast, path + ".recordedat": bson.M{"$lt": event.RecordedAt}}}
	}
	conditions := bson.A{
		bson.M{class: EvidenceForecast},
		bson.M{path: bson.M{"$exists": false}},
		bson.M{class: event.EvidenceClass, path + ".actualat": bson.M{"$gt": event.ActualAt}},
	}
	if event.EvidenceClass == EvidenceAtStop {
		conditions = append(conditions, bson.M{class: EvidenceGPS})
	}
	return conditions
}

// observationFreshnessConditions compares provider clocks without assuming
// that opaque source revisions are lexically sortable. Conflicting opaque
// revisions without a provider revision clock use first-writer-wins.
func observationFreshnessConditions(path string, event StopTime) bson.A {
	recordedAtPath := path + ".recordedat"
	sourcePath := path + ".source"
	datasetPath := path + ".datasetid"
	revisionPath := path + ".sourcerevision"
	revisionAtPath := path + ".revisionat"
	providerChanged := bson.M{"$or": bson.A{
		bson.M{sourcePath: bson.M{"$ne": event.Source}},
		bson.M{datasetPath: bson.M{"$ne": event.DatasetID}},
	}}
	conditions := bson.A{
		bson.M{recordedAtPath: bson.M{"$exists": false}},
		bson.M{"$and": bson.A{providerChanged, bson.M{recordedAtPath: bson.M{"$lt": event.RecordedAt}}}},
	}
	sameProvider := bson.A{bson.M{sourcePath: event.Source}, bson.M{datasetPath: event.DatasetID}}
	if !event.RevisionAt.IsZero() {
		conditions = append(conditions, bson.M{"$and": bson.A{
			bson.M{"$and": sameProvider},
			bson.M{"$or": bson.A{
				bson.M{revisionAtPath: bson.M{"$exists": false}},
				bson.M{revisionAtPath: bson.M{"$lt": event.RevisionAt}},
			}},
		}})
	} else if event.SourceRevision != "" {
		conditions = append(conditions, bson.M{"$and": bson.A{
			bson.M{"$and": sameProvider},
			bson.M{revisionPath: bson.M{"$exists": false}},
			bson.M{recordedAtPath: bson.M{"$lt": event.RecordedAt}},
		}})
	} else {
		conditions = append(conditions, bson.M{"$and": bson.A{
			bson.M{"$and": sameProvider},
			bson.M{revisionPath: bson.M{"$exists": false}},
			bson.M{recordedAtPath: bson.M{"$lt": event.RecordedAt}},
		}})
	}
	return conditions
}

// GetTerminalArrivalSummaries returns threshold counts for observed terminal
// arrivals. Early arrivals qualify because the threshold measures maximum lateness.
func GetTerminalArrivalSummaries(ctx context.Context, serviceID, journeyID, from, to string) (map[string]TerminalArrivalSummary, error) {
	filter := bson.M{
		"servicedate":     bson.M{"$gte": from, "$lte": to},
		"terminalarrival": bson.M{"$exists": true},
		"$or": bson.A{
			bson.M{"terminalarrival.evidenceclass": bson.M{"$in": bson.A{EvidenceProviderActual, EvidenceAtStop, EvidenceGPS}}},
			bson.M{"terminalarrival.evidenceclass": EvidenceForecast, "terminalarrival.actualat": bson.M{"$lte": time.Now()}},
		},
	}
	if serviceID != "" {
		filter["serviceid"] = serviceID
	} else {
		filter["journeyid"] = journeyID
	}
	pipeline := mongo.Pipeline{
		bson.D{{Key: "$match", Value: filter}},
		bson.D{{Key: "$group", Value: bson.M{
			"_id":                  "$terminalarrival.evidenceclass",
			"samplecount":          bson.M{"$sum": 1},
			"within2minutescount":  bson.M{"$sum": bson.M{"$cond": bson.A{bson.M{"$lte": bson.A{"$terminalarrival.delayseconds", 120}}, 1, 0}}},
			"within5minutescount":  bson.M{"$sum": bson.M{"$cond": bson.A{bson.M{"$lte": bson.A{"$terminalarrival.delayseconds", 300}}, 1, 0}}},
			"within10minutescount": bson.M{"$sum": bson.M{"$cond": bson.A{bson.M{"$lte": bson.A{"$terminalarrival.delayseconds", 600}}, 1, 0}}},
			"averagedelayseconds":  bson.M{"$avg": "$terminalarrival.delayseconds"},
		}}},
	}
	cursor, err := database.GetCollection(CollectionName).Aggregate(ctx, pipeline)
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	var summaries []TerminalArrivalSummary
	if err := cursor.All(ctx, &summaries); err != nil {
		return nil, err
	}
	byEvidence := make(map[string]TerminalArrivalSummary, len(summaries))
	for _, summary := range summaries {
		byEvidence[summary.EvidenceClass] = summary
	}
	return byEvidence, nil
}

// GetRecentRuns returns a bounded set of recorded service runs, including
// partial call observations that do not yet have a terminal arrival.
func GetRecentRuns(ctx context.Context, serviceID, journeyID, from, to string, limit int64) ([]RunPerformance, error) {
	filter := bson.M{"servicedate": bson.M{"$gte": from, "$lte": to}}
	if serviceID != "" {
		filter["serviceid"] = serviceID
	} else {
		filter["journeyid"] = journeyID
	}
	cursor, err := database.GetCollection(CollectionName).Find(ctx, filter,
		options.Find().SetSort(bson.D{{Key: "servicedate", Value: -1}, {Key: "updatedat", Value: -1}}).SetLimit(limit))
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	runs := make([]RunPerformance, 0)
	for cursor.Next(ctx) {
		var run RunPerformance
		if err := cursor.Decode(&run); err != nil {
			return nil, err
		}
		for key, stop := range run.ObservedStops {
			if stop.ScheduleFingerprint == "" {
				if separator := strings.LastIndexByte(key, '_'); separator >= 0 {
					legacyFingerprint := key[separator+1:]
					if len(legacyFingerprint) == sha256.Size*2 {
						stop.ScheduleFingerprint = legacyFingerprint
					}
				}
			}
			if stop.Arrival != nil {
				stop.Arrival.ScheduleFingerprint = stop.ScheduleFingerprint
			}
			if stop.Departure != nil {
				stop.Departure.ScheduleFingerprint = stop.ScheduleFingerprint
			}
			run.ObservedStops[key] = stop
		}
		if run.TerminalArrivalRef != nil {
			if stop, found := run.ObservedStops[run.TerminalArrivalRef.StopKey]; run.TerminalArrivalRef.StopKey != "" && found && stop.Arrival != nil {
				terminalArrival := *stop.Arrival
				run.TerminalArrival = &terminalArrival
			} else if !run.TerminalArrivalRef.ActualAt.IsZero() {
				run.TerminalArrival = &StopTime{
					ScheduledAt:         run.TerminalArrivalRef.ScheduledAt,
					ActualAt:            run.TerminalArrivalRef.ActualAt,
					RevisionAt:          run.TerminalArrivalRef.RevisionAt,
					DelaySeconds:        run.TerminalArrivalRef.DelaySeconds,
					RecordedAt:          run.TerminalArrivalRef.RecordedAt,
					ScheduleFingerprint: run.TerminalArrivalRef.ScheduleFingerprint,
					Source:              run.TerminalArrivalRef.Source,
					DatasetID:           run.TerminalArrivalRef.DatasetID,
					Confidence:          run.TerminalArrivalRef.Confidence,
					EvidenceClass:       run.TerminalArrivalRef.EvidenceClass,
					SourceRevision:      run.TerminalArrivalRef.SourceRevision,
				}
			}
		}
		runs = append(runs, run)
	}
	return runs, cursor.Err()
}

// GetServiceTimezone resolves the service-date timezone from recent captured
// runs, then from its static timetable when no performance record exists yet.
func GetServiceTimezone(ctx context.Context, serviceID, journeyID string) (string, error) {
	filter := bson.M{}
	if serviceID != "" {
		filter["serviceid"] = serviceID
	} else {
		filter["journeyid"] = journeyID
	}
	var run RunPerformance
	err := database.GetCollection(CollectionName).FindOne(ctx, filter,
		options.FindOne().SetProjection(bson.M{"_id": 0, "departuretimezone": 1}).SetSort(bson.D{{Key: "servicedate", Value: -1}}),
	).Decode(&run)
	if err == nil && run.DepartureTimezone != "" {
		return run.DepartureTimezone, nil
	}
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return "", err
	}

	staticFilter := bson.M{}
	if journeyID != "" {
		staticFilter["primaryidentifier"] = journeyID
	} else {
		staticFilter["serviceref"] = serviceID
	}
	var journey struct {
		DepartureTimezone string `bson:"departuretimezone"`
	}
	err = database.GetCollection(database.JourneysCollectionName).FindOne(ctx, staticFilter,
		options.FindOne().SetProjection(bson.M{"_id": 0, "departuretimezone": 1}),
	).Decode(&journey)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return journey.DepartureTimezone, nil
}
