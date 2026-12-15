package identifiers

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/departuregraph"
	"github.com/travigo/travigo/pkg/realtime/telemetry"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// Bound the work and the size of the subsequent _id filter. For larger
// endpoint sets the original cursor can stream results without an ID list.
const siriStopIDLimit = 1024

// Share projected candidates across directions and departure times on one service day.
var siriStopCandidates = lookupCache[siriCandidateRows]{limit: 128, ttl: siriPositiveCacheTTL, missTTL: siriNegativeCacheTTL}

const siriStopCandidateCacheMaxBytes = 512 << 10

// Cache metadata and raw calls so inactive candidates and exact matches
// never need their full call sequence decoded.
type siriStopCandidate struct {
	PrimaryIdentifier  string
	ServiceRef         string
	OperatorRef        string
	OtherIdentifiers   map[string]string
	Direction          string
	DepartureTime      time.Time
	DepartureTimezone  string
	DestinationDisplay string
	Availability       *ctdf.Availability
	Calls              bson.RawValue

	size       int
	pathOnce   sync.Once
	pathMutex  sync.RWMutex
	pathLoaded bool
	path       []ctdf.JourneyCall
	pathErr    error
}

type siriCandidateRows struct {
	rows              []*siriStopCandidate
	count, bytes      int
	missingCallArrays bool
}

var errSiriStopScanRequired = errors.New("SIRI stop lookup requires a direct query")

func getSiriStopJourneys(collection *mongo.Collection, date time.Time, query bson.M, exactDeparture time.Time, direction string) (siriJourneyCandidates, error) {
	origin, hasOrigin := query["originstoprefs"]
	destination, hasDestination := query["destinationstoprefs"]
	// Callers supply a scalar service or a single $in clause with sorted IDs.
	keyFields, err := bson.Marshal(bson.D{{Key: "service", Value: query["serviceref"]}, {Key: "origin", Value: origin}, {Key: "destination", Value: destination}})
	if err != nil {
		return siriJourneyCandidates{}, err
	}
	key := Publication("gb-dft-bods-gtfs-schedule-*") + "\x00" + collection.Database().Name() + "\x00" + collection.Name() + "\x00" + string(keyFields)
	if entry, ok := siriStopCandidates.lookup(key); ok {
		telemetry.Add(telemetry.SiriStopCandidateCacheHit, 1)
		return entry.value.forStopEvent(key, date, exactDeparture, direction, originString(origin), originString(destination))
	}
	dayKey := key + "\x00" + date.Format(ctdf.YearMonthDayFormat)
	if entry, ok := siriStopCandidates.lookup(dayKey); ok {
		telemetry.Add(telemetry.SiriStopCandidateCacheHit, 1)
		return entry.value.forStopEvent(dayKey, date, exactDeparture, direction, originString(origin), originString(destination))
	}
	value, err, _ := siriStopCandidates.loads.Do(dayKey, func() (any, error) {
		if entry, ok := siriStopCandidates.lookup(key); ok {
			telemetry.Add(telemetry.SiriStopCandidateCacheHit, 1)
			return entry.value, nil
		}

		if entry, ok := siriStopCandidates.lookup(dayKey); ok {
			return entry.value, nil
		}
		storeKey := key
		var rows siriCandidateRows
		err := errSiriStopScanRequired
		if hasOrigin && hasDestination {
			rows, err = loadSiriStopRows(collection, query["serviceref"], origin, destination)
		}
		if errors.Is(err, errSiriStopScanRequired) {
			// One-sided and very busy endpoints used to decode every timetable
			// path on every miss. Share the same lazy, bounded cache, but scope
			// this query to the requested service day.
			storeKey = dayKey
			filter := departuregraph.ServiceDateMongoFilter([]time.Time{date})
			for k, v := range query {
				filter[k] = v
			}
			rows, err = readSiriStopRows(collection, filter)
		}
		if err != nil {
			return nil, err
		}
		// Large endpoint sets commonly span several weekday calendars. Discard
		// inactive paths before charging the date-specific cache budget.
		if rows.bytes > siriStopCandidateCacheMaxBytes && rows.count == len(rows.rows) && !rows.missingCallArrays {
			storeKey = dayKey
			active := rows.rows[:0]
			for _, row := range rows.rows {
				if row.Availability != nil && row.Availability.MatchDate(date) {
					active = append(active, row)
				} else {
					rows.bytes -= row.size
				}
			}
			clear(rows.rows[len(active):])
			rows.rows = active
			rows.count = len(active)
		}
		if rows.count == 0 {
			siriStopCandidates.store(storeKey, rows, errSiriJourney)
		} else if !rows.missingCallArrays && rows.count == len(rows.rows) && rows.bytes <= siriStopCandidateCacheMaxBytes {
			siriStopCandidates.store(storeKey, rows, nil)
		} else if rows.bytes > siriStopCandidateCacheMaxBytes {
			telemetry.Add(telemetry.SiriStopCandidateCacheOversize, 1)
		}
		return rows, nil
	})
	if err != nil {
		return siriJourneyCandidates{}, err
	}
	result, err := value.(siriCandidateRows).forStopEvent(key, date, exactDeparture, direction, originString(origin), originString(destination))
	if err != nil {
		siriStopCandidates.remove(dayKey)
	}
	return result, err
}

func originString(value any) string {
	valueString, _ := value.(string)
	return valueString
}

func loadSiriStopRows(collection *mongo.Collection, services, origin, destination any) (siriCandidateRows, error) {
	origins, covered, err := findSiriStopIDs(collection, bson.M{
		"serviceref": services, "originstoprefs": origin,
	}, database.JourneyOriginStopServiceIDsIndex)
	if err != nil {
		return siriCandidateRows{}, err
	}
	if !covered {
		return siriCandidateRows{}, errSiriStopScanRequired
	}
	if len(origins) == 0 {
		return siriCandidateRows{}, nil
	}

	destinations, covered, err := findSiriStopIDs(collection, bson.M{
		"serviceref": services, "destinationstoprefs": destination,
	}, database.JourneyDestinationStopServiceIDsIndex)
	if err != nil {
		return siriCandidateRows{}, err
	}
	if !covered {
		return siriCandidateRows{}, errSiriStopScanRequired
	}

	// The stops can be on different legs of the same journey.
	destinationIDs := make(map[primitive.ObjectID]struct{}, len(destinations))
	for _, id := range destinations {
		destinationIDs[id] = struct{}{}
	}
	matches := origins[:0]
	for _, id := range origins {
		if _, ok := destinationIDs[id]; ok {
			matches = append(matches, id)
		}
	}
	if len(matches) == 0 {
		return siriCandidateRows{}, nil
	}

	// Recheck both stops in case a timetable import updated a journey between
	// reads. The _id hint keeps this fetch limited to the intersected documents.
	fetch := bson.M{
		"_id":                 bson.M{"$in": matches},
		"serviceref":          services,
		"originstoprefs":      origin,
		"destinationstoprefs": destination,
	}
	return readSiriStopRows(collection, fetch, options.Find().SetHint("_id_"))
}

func readSiriStopRows(collection *mongo.Collection, filter bson.M, opts ...*options.FindOptions) (siriCandidateRows, error) {
	var rows siriCandidateRows
	count, err := scanSiriCandidateDocuments(collection, filter, telemetry.SiriCandidateDocuments, func(cursor *mongo.Cursor) error {
		row := new(siriStopCandidate)
		if err := cursor.Decode(row); err != nil {
			return fmt.Errorf("decode SIRI stop candidate: %w", err)
		}
		rows.missingCallArrays = rows.missingCallArrays || row.Calls.Type != bson.TypeArray
		rows.rows = append(rows.rows, row)
		row.size = len(cursor.Current)
		rows.bytes += row.size
		return nil
	}, append(opts, siriCandidateProjection)...)
	rows.count = count
	return rows, err
}

func (rows siriCandidateRows) forStopEvent(key string, date, aimed time.Time, direction, origin, destination string) (siriJourneyCandidates, error) {
	candidates := siriJourneyCandidates{count: rows.count}
	activeByID := make(map[string]*siriStopCandidate, len(rows.rows))
	for _, row := range rows.rows {
		if row.Availability == nil || !row.Availability.MatchDate(date) {
			continue
		}
		activeByID[row.PrimaryIdentifier] = row
		candidates.available = append(candidates.available, &ctdf.Journey{
			PrimaryIdentifier: row.PrimaryIdentifier, ServiceRef: row.ServiceRef, Direction: row.Direction, OperatorRef: row.OperatorRef, OtherIdentifiers: row.OtherIdentifiers,
			DepartureTime: row.DepartureTime, DepartureTimezone: row.DepartureTimezone,
			DestinationDisplay: row.DestinationDisplay, Availability: row.Availability,
		})
	}

	for _, journey := range candidates.available {
		row := activeByID[journey.PrimaryIdentifier]
		if row == nil {
			return candidates, fmt.Errorf("decode SIRI journey path %q: candidate row disappeared", journey.PrimaryIdentifier)
		}
		if !row.hasCalls() {
			siriStopCandidates.remove(key)
			return candidates, fmt.Errorf("decode SIRI journey path %q: journey has no calls array", journey.PrimaryIdentifier)
		}
	}
	if !aimed.IsZero() && rows.count == len(rows.rows) {
		exact, err := rows.exactStopDeparture(candidates, activeByID, aimed, direction, origin, destination)
		if err != nil {
			siriStopCandidates.remove(key)
			return candidates, err
		}
		if exact != nil {
			// A unique endpoint-and-time match makes other decodable paths
			// irrelevant to this result. Validate the selected path before using
			// it; if the match is ambiguous, validate every path below because a
			// malformed row could still hide the correct run.
			row := activeByID[exact.PrimaryIdentifier]
			if row == nil {
				siriStopCandidates.remove(key)
				return candidates, fmt.Errorf("decode SIRI journey path %q: candidate row disappeared", exact.PrimaryIdentifier)
			}
			if err := row.decodePath(); err != nil {
				siriStopCandidates.remove(key)
				return candidates, fmt.Errorf("decode SIRI journey path %q: %w", exact.PrimaryIdentifier, err)
			}
			exact.Calls = row.path
			candidates.exactMatch = exact
			return candidates, nil
		}
	}
	for _, journey := range candidates.available {
		row := activeByID[journey.PrimaryIdentifier]
		if row == nil {
			return candidates, fmt.Errorf("decode SIRI journey path %q: candidate row disappeared", journey.PrimaryIdentifier)
		}
		if err := row.decodePath(); err != nil {
			siriStopCandidates.remove(key)
			return candidates, fmt.Errorf("decode SIRI journey path %q: %w", journey.PrimaryIdentifier, err)
		}
		journey.Calls = row.path
	}
	return candidates, nil
}

func (row *siriStopCandidate) decodePath() error {
	row.pathOnce.Do(func() {
		row.pathMutex.Lock()
		defer row.pathMutex.Unlock()
		if row.Calls.Type != bson.TypeArray {
			row.pathErr = fmt.Errorf("journey %q has no calls array", row.PrimaryIdentifier)
			return
		}
		row.pathErr = row.Calls.Unmarshal(&row.path)
		if row.pathErr == nil {
			row.pathLoaded = true
			row.pathErr = (&ctdf.Journey{PrimaryIdentifier: row.PrimaryIdentifier, Calls: row.path}).ValidatePath()
		}
		row.Calls = bson.RawValue{}
	})
	return row.pathErr
}

func (row *siriStopCandidate) hasCalls() bool {
	row.pathMutex.RLock()
	defer row.pathMutex.RUnlock()
	return row.pathLoaded || row.Calls.Type == bson.TypeArray
}

func (rows siriCandidateRows) exactStopDeparture(candidates siriJourneyCandidates, activeByID map[string]*siriStopCandidate, aimed time.Time, direction, origin, destination string) (*ctdf.Journey, error) {
	preferred := PreferredSiriDirection(candidates.available, direction)
	if len(preferred) == 0 {
		preferred = candidates.available
	}
	var match *ctdf.Journey
	for _, journey := range preferred {
		if journey == nil || journey.PrimaryIdentifier == "" {
			continue
		}
		row := activeByID[journey.PrimaryIdentifier]
		if row == nil {
			return nil, fmt.Errorf("decode SIRI journey path %q: candidate row disappeared", journey.PrimaryIdentifier)
		}
		matches, err := row.matchesExactDeparture(aimed, journey.DepartureTimezone, origin, destination)
		if err != nil {
			return nil, fmt.Errorf("inspect SIRI journey path %q: %w", journey.PrimaryIdentifier, err)
		}
		if !matches {
			continue
		}
		if match != nil {
			return nil, nil
		}
		match = journey
	}
	return match, nil
}

type siriStopTimeCall struct {
	StopRef   string    `bson:"stopref"`
	Arrival   time.Time `bson:"arrival"`
	Departure time.Time `bson:"departure"`
	Start     bool      `bson:"start"`
	End       bool      `bson:"end"`
}

func (row *siriStopCandidate) matchesExactDeparture(aimed time.Time, timezone, origin, destination string) (bool, error) {
	row.pathMutex.RLock()
	defer row.pathMutex.RUnlock()
	if row.pathLoaded {
		journey := &ctdf.Journey{
			PrimaryIdentifier: row.PrimaryIdentifier, DepartureTime: row.DepartureTime,
			DepartureTimezone: row.DepartureTimezone, Calls: row.path,
		}
		return exactSiriDepartureMatchAtStops(siriJourneyCandidates{available: []*ctdf.Journey{journey}}, aimed, "", origin, destination) == journey, nil
	}
	if row.Calls.Type != bson.TypeArray {
		return false, fmt.Errorf("journey has no calls array")
	}
	values, err := bson.Raw(row.Calls.Array()).Values()
	if err != nil {
		return false, err
	}
	calls := make([]siriStopTimeCall, 0, len(values))
	for index, value := range values {
		if value.Type != bson.TypeEmbeddedDocument {
			return false, fmt.Errorf("call %d is not a document", index)
		}
		var call siriStopTimeCall
		if err := bson.Unmarshal(value.Document(), &call); err != nil {
			return false, fmt.Errorf("decode call %d: %w", index, err)
		}
		calls = append(calls, call)
	}
	if origin == "" {
		if destination != "" {
			found := false
			for _, call := range calls {
				if call.StopRef == destination {
					found = true
					break
				}
			}
			if !found {
				return false, nil
			}
		}
		return sameSiriScheduleMinute(row.DepartureTime, aimed, timezone), nil
	}
	for index, call := range calls {
		if call.StopRef != origin || (destination != "" && !siriStopTimeCallsConnect(calls, index, destination)) {
			continue
		}
		departure := call.Departure
		if departure.IsZero() {
			departure = call.Arrival
		}
		if sameSiriScheduleMinute(departure, aimed, timezone) {
			return true, nil
		}
	}
	return false, nil
}

func siriStopTimeCallsConnect(calls []siriStopTimeCall, originIndex int, destination string) bool {
	if originIndex < 0 || originIndex >= len(calls) || calls[originIndex].End {
		return false
	}
	for index := originIndex; index+1 < len(calls); index++ {
		if calls[index].End || calls[index+1].Start {
			return false
		}
		if calls[index+1].StopRef == destination {
			return true
		}
	}
	return false
}

func findSiriStopIDs(collection *mongo.Collection, query bson.M, index string) ([]primitive.ObjectID, bool, error) {
	started := time.Now()
	defer func() { telemetry.Observe(telemetry.SiriStopIndexQuery, time.Since(started)) }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	opts := options.Find().SetHint(index).SetProjection(bson.D{{Key: "_id", Value: 1}}).SetLimit(siriStopIDLimit + 1)
	cursor, err := collection.Find(ctx, query, opts)
	if err != nil {
		var serverErr mongo.ServerError
		if errors.As(err, &serverErr) && serverErr.HasErrorCodeWithMessage(2, "hint provided does not correspond to an existing index") {
			// The tracker can roll out before the timetable importer builds the indexes.
			return nil, false, nil
		}
		return nil, false, err
	}
	defer cursor.Close(ctx)

	var ids []primitive.ObjectID
	for cursor.Next(ctx) {
		id, ok := cursor.Current.Lookup("_id").ObjectIDOK()
		if !ok || len(ids) == siriStopIDLimit {
			return nil, false, nil
		}
		ids = append(ids, id)
	}
	return ids, true, cursor.Err()
}
