package vehicletracker

import (
	"context"
	"errors"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/dataimporter/formats/gtfs/nyct"
	"github.com/travigo/travigo/pkg/departuregraph"
	"github.com/travigo/travigo/pkg/realtime/telemetry"
	"github.com/travigo/travigo/pkg/realtime/vehicletracker/identifiers"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.mongodb.org/mongo-driver/x/bsonx/bsoncore"
)

const locationCandidateDistanceMetres = 150
const locationCandidateMarginMetres = 30
const maxLocationCandidates = 100
const maxLocationCandidateScan = 5000

type locationJourneyCandidate struct {
	journeyID string
	distance  float64
	score     float64
	penalty   float64
	timed     bool
}

func (consumer *BatchConsumer) identifyJourneyFromLocation(event *VehicleUpdateEvent, sourceType string, information map[string]string) (string, error) {
	// NYC explicitly permits realtime trips without a static counterpart. A
	// nearby train must not be substituted when the trip key cannot be resolved.
	if (sourceType == "GTFS-RT" && information["LinkedDataset"] == nyct.SubwayDataset) ||
		(sourceType == "siri-lite" && information["StrictGTFSTrip"] == "true") {
		return "", nil
	}
	if event == nil || event.VehicleLocationUpdate == nil || event.VehicleLocationUpdate.Location.Type != "Point" || len(event.VehicleLocationUpdate.Location.Coordinates) < 2 {
		return "", nil
	}
	serviceIDs, err := consumer.locationCandidateServiceIDs(sourceType, information, event.RecordedAt)
	if err != nil {
		return "", err
	}
	if len(serviceIDs) == 0 {
		return "", nil
	}
	serviceDate, err := time.Parse("2006-01-02", event.VehicleLocationUpdate.Timeframe)
	if err != nil {
		return "", nil
	}

	if sourceType == "GTFS-RT" && information["TripStartDate"] == "" {
		serviceDate = time.Time{}
	}
	history := loadVehicleJourneyHistory(context.Background(), event)
	id, err := matchLocationJourney(serviceIDs, &serviceDate, event.VehicleLocationUpdate.Location, history, sourceType, information, positionTime(event))
	if id != "" {
		event.VehicleLocationUpdate.Timeframe = serviceDate.Format(ctdf.YearMonthDayFormat)
	}
	return id, err
}

func matchLocationJourney(serviceIDs []string, serviceDate *time.Time, location ctdf.Location, history *vehicleJourneyHistory, sourceType string, information map[string]string, observed time.Time) (string, error) {
	journeys, err := loadLocationCandidates(serviceIDs, *serviceDate, sourceType, information, observed)
	if err != nil {
		return "", err
	}

	if sourceType == "siri-vm" {
		if preferred := identifiers.PreferredSiriDirection(journeys, information["DirectionRef"]); len(preferred) > 0 {
			journeys = preferred
		}
	}
	if history != nil && history.RecordedAt.After(observed) {
		history = nil
	}
	// Share the projection, never the stop mapping, between repeated runs.
	shapes := make(map[string]journeyPositionMatch)
	const geometryBatchSize = 16
	candidates := make([]locationJourneyCandidate, 0, 8)
	for batch := range slices.Chunk(journeys, geometryBatchSize) {
		tracks, ok, _ := hydrateJourneyTracksWithCache(batch...)
		if !ok {
			// An incomplete database read can hide another plausible match.
			return "", errors.New("incomplete journey track lookup")
		}
		for _, journey := range batch {
			view := journeyView{journey: journey, tracks: tracks}
			match, ok := shapes[journey.TrackRef]
			if !ok || view.hasLegShape() {
				match, ok = view.matchJourneyProgress(location)
				if ok && match.UsedGlobalTrack && journey.TrackRef != "" {
					shapes[journey.TrackRef] = match
				}
			}
			if !ok || match.DistanceMetres > locationCandidateDistanceMetres {
				continue
			}
			if match.UsedGlobalTrack && !observed.IsZero() {
				complete, err := view.hydrateDestinationStops()
				if err != nil {
					return "", err
				}
				match.PathIndex = -1
				if complete {
					match.PathIndex, match.LegProgress = view.pathForGlobalProgress(match.JourneyProgress)
				}
			}
			score := scoreLocationCandidate(match.DistanceMetres, match.JourneyProgress, journey.PrimaryIdentifier, history)
			if history != nil && history.Block != "" && history.Block == journey.OtherIdentifiers["BlockNumber"] && history.JourneyID != journey.PrimaryIdentifier && history.Progress >= 0.9 && match.JourneyProgress <= 0.15 {
				score -= 15
			}
			day := *serviceDate
			if day.IsZero() {
				day = identifiers.GTFSServiceDate(journey, observed)
			}
			penalty, timed := schedulePenalty(journey, day, observed, match)
			candidates = append(candidates, locationJourneyCandidate{journeyID: journey.PrimaryIdentifier, distance: match.DistanceMetres, score: score, penalty: penalty, timed: timed})
		}
	}
	winner := selectLocationCandidate(candidates)
	if winner != "" && serviceDate.IsZero() {
		for _, j := range journeys {
			if j.PrimaryIdentifier == winner {
				*serviceDate = identifiers.GTFSServiceDate(j, observed)
				break
			}
		}
	}
	return winner, nil
}

// Screening only. Read two timestamps without decoding hundreds of calls.
// Missing or unfamiliar fields fall through to the existing full checks.
func outsideLocationWindow(raw bson.Raw, day, observed time.Time) bool {
	if day.IsZero() || observed.IsZero() {
		return false
	}
	calls, ok := raw.Lookup("calls").ArrayOK()
	if !ok || len(calls) < 5 {
		return false
	}
	rest := calls[4:]
	var first, last bsoncore.Document
	for len(rest) > 1 {
		element, next, ok := bsoncore.ReadElement(rest)
		if !ok {
			return false
		}
		doc, ok := element.Value().DocumentOK()
		if !ok {
			return false
		}
		if first == nil {
			first = doc
		}
		last = doc
		rest = next
	}
	if first == nil {
		return false
	}
	start, ok := first.Lookup("departure").TimeOK()
	if !ok {
		return false
	}
	end, ok := last.Lookup("arrival").TimeOK()
	if !ok {
		return false
	}
	zone, _ := raw.Lookup("departuretimezone").StringValueOK()
	format, _ := raw.Lookup("datasource", "originalformat").StringValueOK()
	return !plausibleRun(&ctdf.Journey{
		DepartureTimezone: zone, DataSource: &ctdf.DataSourceReference{OriginalFormat: format},
		Calls: []ctdf.JourneyCall{{Departure: ctdf.ServiceTimeFromLegacy(start.UTC())}, {Arrival: ctdf.ServiceTimeFromLegacy(end.UTC())}},
	}, day, observed)
}

func loadLocationCandidates(serviceIDs []string, serviceDate time.Time, sourceType string, information map[string]string, observed time.Time) ([]*ctdf.Journey, error) {
	started := time.Now()
	defer func() { telemetry.Observe(telemetry.LocationCandidateQuery, time.Since(started)) }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Screen broad results without decoding every call's track reference. Those
	// references are loaded in a second, narrower query after date and journey
	// structure checks leave at most maxLocationCandidates rows.
	projection := bson.M{
		"_id": 0, "primaryidentifier": 1, "availability": 1,
		"departuretime": 1, "departuretimezone": 1, "direction": 1,
		// Undated GTFS trips use elapsed service clocks across DST in both passes.
		"datasource.originalformat": 1,
		"calls.stopref":             1, "calls.start": 1, "calls.end": 1,
		"calls.arrival": 1, "calls.departure": 1,
	}
	query := bson.M{
		"serviceref": bson.M{"$in": serviceIDs},
	}
	if !observed.IsZero() {
		dates := []time.Time{serviceDate}
		if serviceDate.IsZero() {
			utc := observed.UTC().Truncate(24 * time.Hour)
			dates = []time.Time{utc.AddDate(0, 0, -2), utc.AddDate(0, 0, -1), utc, utc.AddDate(0, 0, 1), utc.AddDate(0, 0, 2)}
		}
		query["$or"] = bson.A{bson.M{"availability": nil}, departuregraph.ServiceDateMongoFilter(dates)}
	}
	if direction := information["DirectionID"]; sourceType == "GTFS-RT" && direction != "" {
		query["direction"] = bson.M{"$in": bson.A{nil, "", direction}}
	}
	if sourceType == "siri-vm" {
		if origin := locationSIRIStopRef(information["OriginRef"]); origin != "" {
			query["originstoprefs"] = origin
		}
		if destination := locationSIRIStopRef(information["DestinationRef"]); destination != "" {
			query["destinationstoprefs"] = destination
		}
	}
	cursor, err := database.GetCollection("journeys").Find(ctx, query, options.Find().SetProjection(projection).SetLimit(maxLocationCandidateScan+1))
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)

	var journeys []*ctdf.Journey
	scanned := 0
	for cursor.Next(ctx) {
		scanned++
		if scanned > maxLocationCandidateScan {
			// Do not consume an unbounded historical service set or select from
			// an arbitrary prefix when the configured safety budget is exceeded.
			return nil, nil
		}
		if outsideLocationWindow(cursor.Current, serviceDate, observed) {
			continue
		}
		var journey ctdf.Journey
		if err := cursor.Decode(&journey); err != nil {
			return nil, err
		}
		day := serviceDate
		if day.IsZero() {
			day = identifiers.GTFSServiceDate(&journey, observed)
		}
		if day.IsZero() || !locationJourneyIsCandidate(&journey, day, sourceType, information) || !plausibleRun(&journey, day, observed) {
			continue
		}
		journeys = append(journeys, &journey)
		if len(journeys) > maxLocationCandidates {
			// Do not choose from an arbitrary prefix of active runs. A busy route
			// needs another discriminator before spatial matching can be trusted.
			return nil, nil
		}
	}
	if err := cursor.Err(); err != nil {
		return nil, err
	}
	if len(journeys) == 0 {
		return journeys, nil
	}
	return loadLocationCandidatePaths(ctx, query, journeys, serviceDate, observed, sourceType, information)
}

func loadLocationCandidatePaths(ctx context.Context, query bson.M, candidates []*ctdf.Journey, serviceDate, observed time.Time, sourceType string, information map[string]string) ([]*ctdf.Journey, error) {
	candidateIDs := make(map[string]struct{}, len(candidates))
	ids := make([]string, 0, len(candidates))
	for _, journey := range candidates {
		if journey != nil && journey.PrimaryIdentifier != "" {
			if _, found := candidateIDs[journey.PrimaryIdentifier]; found {
				continue
			}
			candidateIDs[journey.PrimaryIdentifier] = struct{}{}
			ids = append(ids, journey.PrimaryIdentifier)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	// Only fetch track references after the lightweight scan has reduced the
	// candidate set. Re-read the screening fields too, then reapply the Go
	// checks so a concurrent import cannot pair old calls with new track refs.
	projection := bson.M{
		"_id": 0, "primaryidentifier": 1, "availability": 1, "trackref": 1,
		"departuretime": 1, "departuretimezone": 1, "datasource.originalformat": 1, "direction": 1, "otheridentifiers.BlockNumber": 1,
		"calls.stopref": 1, "calls.start": 1, "calls.end": 1, "calls.outgoing.trackref": 1,
		"calls.arrival": 1, "calls.departure": 1,
	}
	cursor, err := database.GetCollection("journeys").Find(ctx,
		bson.M{"$and": bson.A{query, bson.M{"primaryidentifier": bson.M{"$in": ids}}}},
		options.Find().SetProjection(projection).SetLimit(int64(len(ids))),
	)
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)

	journeys := make([]*ctdf.Journey, 0, len(ids))
	for cursor.Next(ctx) {
		var journey ctdf.Journey
		if err := cursor.Decode(&journey); err != nil {
			return nil, err
		}
		day := serviceDate
		if day.IsZero() {
			day = identifiers.GTFSServiceDate(&journey, observed)
		}
		if _, found := candidateIDs[journey.PrimaryIdentifier]; !found || day.IsZero() || !locationJourneyIsCandidate(&journey, day, sourceType, information) || !plausibleRun(&journey, day, observed) {
			continue
		}
		journeys = append(journeys, &journey)
	}
	if err := cursor.Err(); err != nil {
		return nil, err
	}
	return journeys, nil
}

func locationJourneyIsCandidate(journey *ctdf.Journey, serviceDate time.Time, sourceType string, information map[string]string) bool {
	if journey == nil || journey.PrimaryIdentifier == "" || (journey.Availability != nil && !journey.Availability.MatchDate(serviceDate)) ||
		len(journey.Calls) == 0 || journey.ValidatePath() != nil {
		return false
	}
	if sourceType == "GTFS-RT" && information["DirectionID"] != "" && journey.Direction != "" && information["DirectionID"] != journey.Direction {
		return false
	}
	if sourceType == "siri-vm" && !locationJourneyMatchesSiriEndpoints(journey, locationSIRIStopRef(information["OriginRef"]), locationSIRIStopRef(information["DestinationRef"])) {
		return false
	}
	return locationJourneyMatchesDeparture(journey, sourceType, information)
}

func locationJourneyMatchesDeparture(journey *ctdf.Journey, sourceType string, information map[string]string) bool {
	if journey == nil {
		return false
	}
	if sourceType == "siri-vm" {
		raw := strings.TrimSpace(information["OriginAimedDepartureTime"])
		if raw == "" {
			return true
		}
		aimed, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return false
		}
		origin := locationSIRIStopRef(information["OriginRef"])
		destination := locationSIRIStopRef(information["DestinationRef"])
		var departures []ctdf.ServiceTime
		if origin == "" {
			departure := journey.DepartureTime
			if departure.IsZero() && len(journey.Calls) > 0 {
				departure = journey.Calls[0].Departure
			}
			departures = append(departures, departure)
		} else {
			for index, call := range journey.Calls {
				if call.StopRef != origin || (destination != "" && !locationJourneyCallsConnect(journey, index, destination)) {
					continue
				}
				departure := call.Departure
				if departure.IsZero() {
					departure = call.Arrival
				}
				departures = append(departures, departure)
			}
		}
		aimedMinutes := clockMinutes(aimed, journey.DepartureTimezone)
		for _, departure := range departures {
			if clockWithinMinutes(departure, aimedMinutes, 5) {
				return true
			}
		}
		return false
	}
	if sourceType == "GTFS-RT" {
		raw := strings.TrimSpace(information["TripStartTime"])
		if raw == "" {
			return true
		}
		aimedMinutes, ok := parseLocationClock(raw)
		if !ok {
			return false
		}
		departure := journey.DepartureTime
		if departure.IsZero() && len(journey.Calls) > 0 {
			departure = journey.Calls[0].Departure
		}
		return clockWithinMinutes(departure, aimedMinutes, 5)
	}
	return true
}

func locationJourneyCallsConnect(journey *ctdf.Journey, originIndex int, destination string) bool {
	if journey == nil || originIndex < 0 || originIndex >= len(journey.Calls) || journey.Calls[originIndex].End {
		return false
	}
	for index := originIndex; index+1 < len(journey.Calls); index++ {
		if journey.Calls[index].End || journey.Calls[index+1].Start {
			return false
		}
		if journey.Calls[index+1].StopRef == destination {
			return true
		}
	}
	return false
}

func parseLocationClock(value string) (int, bool) {
	parts := strings.Split(value, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, false
	}
	hours, err := strconv.Atoi(parts[0])
	if err != nil || hours < 0 {
		return 0, false
	}
	minutes, err := strconv.Atoi(parts[1])
	if err != nil || minutes < 0 || minutes >= 60 {
		return 0, false
	}
	if len(parts) == 3 {
		seconds, err := strconv.Atoi(parts[2])
		if err != nil || seconds < 0 || seconds >= 60 {
			return 0, false
		}
	}
	return (hours%24)*60 + minutes, true
}

func clockMinutes(value time.Time, timezone string) int {
	if timezone != "" {
		if location, err := identifiers.ScheduleLocation(timezone); err == nil {
			value = value.In(location)
		}
	}
	return value.Hour()*60 + value.Minute()
}

func clockWithinMinutes(schedule ctdf.ServiceTime, aimedMinutes, allowance int) bool {
	if schedule.IsZero() {
		return false
	}
	difference := aimedMinutes - (schedule.Hour()*60 + schedule.Minute())
	if difference > 720 {
		difference -= 1440
	} else if difference < -720 {
		difference += 1440
	}
	return difference >= -allowance && difference <= allowance
}

func locationSIRIStopRef(value string) string {
	value = strings.TrimSpace(value)
	if value == "gb-atco-" {
		return ""
	}
	return value
}

func locationJourneyMatchesSiriEndpoints(journey *ctdf.Journey, origin, destination string) bool {
	if journey == nil {
		return false
	}
	if origin == "" && destination == "" {
		return true
	}
	if origin == "" {
		for _, call := range journey.Calls {
			if call.StopRef == destination {
				return true
			}
		}
		return false
	}
	for index, call := range journey.Calls {
		if call.StopRef != origin {
			continue
		}
		if destination == "" {
			return true
		}
		if call.End {
			continue
		}
		for later := index + 1; later < len(journey.Calls); later++ {
			if journey.Calls[later-1].End || journey.Calls[later].Start {
				break
			}
			if journey.Calls[later].StopRef == destination {
				return true
			}
		}
	}
	return false
}

func (consumer *BatchConsumer) locationCandidateServiceIDs(sourceType string, information map[string]string, observedAt time.Time) ([]string, error) {
	if sourceType == "siri-vm" {
		identifier := identifiers.SiriVM{IdentifyingInformation: information, CurrentTime: observedAt}
		services, err := identifier.IdentifyServices()
		if identifiers.IsJourneyMiss(err) {
			return nil, nil
		}
		return services, err
	}
	serviceID, err := identifyService(sourceType, information)
	if identifiers.IsJourneyMiss(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return []string{serviceID}, nil
}

func selectLocationCandidate(candidates []locationJourneyCandidate) string {
	if len(candidates) == 0 {
		return ""
	}
	// Missing clock or leg data is not evidence of being on time.
	if !slices.ContainsFunc(candidates, func(c locationJourneyCandidate) bool { return !c.timed }) {
		for i := range candidates {
			candidates[i].score += candidates[i].penalty
		}
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].score < candidates[j].score })
	if len(candidates) > 1 && candidates[1].score-candidates[0].score < locationCandidateMarginMetres {
		return ""
	}
	return candidates[0].journeyID
}

func (v journeyView) hasLegShape() bool {
	j := v.journey
	for origin := range j.LegCalls() {
		if origin.Outgoing != nil && v.track(origin.Outgoing.TrackRef, origin.Outgoing.Track).len() > 1 {
			return true
		}
	}
	return false
}

func scheduledClock(j *ctdf.Journey, date time.Time, clock ctdf.ServiceTime) time.Time {
	loc, err := identifiers.ScheduleLocation(j.DepartureTimezone)
	if err != nil {
		return time.Time{}
	}
	return ctdf.DateOf(date).Resolve(clock, loc, j.ClockConvention())
}

func plausibleRun(j *ctdf.Journey, date, observed time.Time) bool {
	if observed.IsZero() || len(j.Calls) == 0 {
		return true
	}
	start := scheduledClock(j, date, j.Calls[0].Departure)
	end := scheduledClock(j, date, j.Calls[len(j.Calls)-1].Arrival)
	if start.IsZero() || end.IsZero() || end.Before(start) {
		return true
	}
	return !observed.Before(start.Add(-10*time.Minute)) && !observed.After(end.Add(time.Hour))
}

// Timetable proximity can separate repeated trips on the same geometry.
// Keep a neutral window for normal delays and require the usual score margin.
func schedulePenalty(j *ctdf.Journey, date, observed time.Time, match journeyPositionMatch) (float64, bool) {
	if observed.IsZero() || match.PathIndex < 0 {
		return 0, false
	}
	from, to := j.LegEndpoints(match.PathIndex)
	if from == nil || to == nil {
		return 0, false
	}
	start, end := scheduledClock(j, date, from.Departure), scheduledClock(j, date, to.Arrival)
	if start.IsZero() || end.IsZero() || end.Before(start) {
		return 0, false
	}
	expected := start.Add(time.Duration(float64(end.Sub(start)) * match.LegProgress))
	minutes := observed.Sub(expected).Minutes()
	return math.Min(100, math.Max(0, math.Max(-minutes-3, minutes-10))*3), true
}
