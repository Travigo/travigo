package identifiers

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/dataimporter/formats/gtfs/nyct"
	"github.com/travigo/travigo/pkg/realtime/telemetry"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

var ErrAmbiguousTrip = errors.New("ambiguous scheduled trip")
var ErrInactiveTrip = errors.New("trip inactive on service date")
var errGTFSJourneyNotFound = errors.New("Could not find referenced trip")

const cyprusMotionSchedules = "cy-motion-*-gtfs-schedule"

type GTFSRT struct {
	ObservedAt             time.Time
	ServiceDate            time.Time
	StopDependent          bool
	StopIDs                []string
	IdentifyingInformation map[string]string
}

func (r *GTFSRT) IdentifyStop() (string, error) {
	stopsCollection := database.GetCollection("stops")

	stopID := r.IdentifyingInformation["StopID"]
	if stopID == "" {
		return "", errors.New("Missing field StopID")
	}

	linkedDataset := r.IdentifyingInformation["LinkedDataset"]
	if linkedDataset == "" {
		return "", errors.New("Missing field linkedDataset")
	}

	formatedStopID := fmt.Sprintf("%s-stop-%s", linkedDataset, stopID)
	stopIdentifierFilter := any(formatedStopID)
	if strings.Contains(linkedDataset, "*") {
		stopIdentifierFilter = bson.M{"$regex": fmt.Sprintf("^%s-stop-%s$", datasetIDPattern(linkedDataset), regexp.QuoteMeta(stopID))}
	}

	stopsQuery := bson.M{
		"$or": bson.A{
			bson.M{"primaryidentifier": stopIdentifierFilter},
			bson.M{"otheridentifiers": stopIdentifierFilter},
		},
		"datasource.datasetid": datasetIDFilter(linkedDataset),
	}

	potentialStops, err := findPrimaryIdentifiers(stopsCollection, stopsQuery, 2)
	if err != nil {
		return "", err
	}

	if len(potentialStops) == 0 {
		return "", errors.New("Could not find referenced stop")
	} else if len(potentialStops) == 1 {
		return potentialStops[0], nil
	} else {
		return "", errors.New("Could not find referenced stop")
	}
}

func (r *GTFSRT) IdentifyService() (string, error) {
	servicesCollection := database.GetCollection("services")

	routeID := r.IdentifyingInformation["RouteID"]
	if routeID == "" {
		return "", errSiriService
	}

	linkedDataset := r.IdentifyingInformation["LinkedDataset"]
	if linkedDataset == "" {
		return "", errors.New("Missing field linkedDataset")
	}

	formatedServiceID := fmt.Sprintf("%s-service-%s", linkedDataset, routeID)
	serviceIdentifierFilter := any(formatedServiceID)
	if strings.Contains(linkedDataset, "*") {
		serviceIdentifierFilter = bson.M{"$regex": fmt.Sprintf("^%s-service-%s$", datasetIDPattern(linkedDataset), regexp.QuoteMeta(routeID))}
	}

	servicesQuery := bson.M{
		"$or": bson.A{
			bson.M{"primaryidentifier": serviceIdentifierFilter},
			bson.M{"otheridentifiers": serviceIdentifierFilter},
		},
		"datasource.datasetid": datasetIDFilter(linkedDataset),
	}

	potentialServices, err := findPrimaryIdentifiers(servicesCollection, servicesQuery, 2)
	if err != nil {
		return "", err
	}

	if len(potentialServices) != 1 {
		return "", errSiriService
	}
	return potentialServices[0], nil
}

func (r *GTFSRT) IdentifyJourney() (string, error) {
	return r.identifyJourney(telemetry.GTFSJourneyQuery)
}

func (r *GTFSRT) identifyJourney(queryStage telemetry.Stage) (string, error) {
	tripID := r.IdentifyingInformation["TripID"]
	if tripID == "" {
		return "", errors.New("Missing field tripid")
	}

	linkedDataset := r.IdentifyingInformation["LinkedDataset"]
	if linkedDataset == "" {
		return "", errors.New("Missing field linkedDataset")
	}

	if linkedDataset == nyct.SubwayDataset {
		return nyct.IdentifyJourneyWithQueryObserver(tripID, r.IdentifyingInformation["TripStartDate"], func(d time.Duration) { telemetry.Observe(queryStage, d) })
	}

	journeysCollection := database.GetCollection("journeys")
	journeysQuery := bson.M{
		"otheridentifiers.GTFS-TripID": tripID,
		"datasource.datasetid":         datasetIDFilter(linkedDataset),
	}

	started := time.Now()
	defer func() { telemetry.Observe(queryStage, time.Since(started)) }()
	var date time.Time
	if raw := r.IdentifyingInformation["TripStartDate"]; raw != "" {
		var err error
		date, err = ParseGTFSServiceDate(raw)
		if err != nil {
			return "", ErrInactiveTrip
		}
	}
	// Read full calls only for collisions or service-day inference.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	projection := bson.M{"_id": 0, "primaryidentifier": 1, "availability": 1, "otheridentifiers.GTFS-TripStartTime": 1, "otheridentifiers.GTFS-RouteID": 1, "direction": 1, "departuretime": 1, "departuretimezone": 1, "operatorref": 1}
	// Expanded frequency trips can have hundreds of siblings. Keep the
	// indexed start-time lookup before applying the ambiguity budget.
	if start := r.IdentifyingInformation["TripStartTime"]; start != "" {
		journeysQuery["otheridentifiers.GTFS-TripStartTime"] = start
	}
	const maxTrips = 32
	inferDay := date.IsZero() && !r.ObservedAt.IsZero()
	paths := inferDay
	if inferDay {
		projection["datasource.originalformat"] = 1
	}
	for {
		if paths {
			for _, field := range []string{"stopref", "arrival", "departure", "start", "end", "activity"} {
				projection["calls."+field] = 1
			}
		}
		cursor, err := journeysCollection.Find(ctx, journeysQuery, options.Find().SetProjection(projection).SetLimit(maxTrips+1))
		if err != nil {
			return "", err
		}
		var rows []ctdf.Journey
		if err := cursor.All(ctx, &rows); err != nil {
			return "", err
		}
		if _, frequency := journeysQuery["otheridentifiers.GTFS-TripStartTime"]; frequency && len(rows) == 0 && (!paths || inferDay) {
			delete(journeysQuery, "otheridentifiers.GTFS-TripStartTime")
			continue
		}
		if len(rows) > maxTrips {
			return "", ErrAmbiguousTrip
		}
		// Motion and EMT Málaga report the civil date and clock for overnight
		// runs, e.g. Monday 00:25 for Sunday's 24:25. Require a unique trip
		// and an exact clock match before checking the prior service day.
		serviceDate := date
		civilDeparture := linkedDataset == cyprusMotionSchedules || linkedDataset == "es-emt-malaga-gtfs-schedule"
		if civilDeparture && !date.IsZero() && len(rows) == 1 {
			start := rows[0].DepartureTime
			if start.Year() == 0 && start.YearDay() == 2 && start.Format(time.TimeOnly) == r.IdentifyingInformation["TripStartTime"] {
				serviceDate = date.AddDate(0, 0, -1)
			}
		}
		candidates := r.activeTrips(rows, serviceDate)
		if len(candidates) == 0 {
			if len(rows) > 0 && !inferDay {
				return "", ErrInactiveTrip
			}
			return "", errGTFSJourneyNotFound
		}
		if len(candidates) == 1 || paths {
			id := candidates[0].PrimaryIdentifier
			if len(candidates) > 1 {
				var err error
				id, err = r.resolveTrips(candidates)
				if err != nil {
					return "", err
				}
			}
			if !serviceDate.Equal(date) {
				r.ServiceDate = serviceDate
			} else if inferDay {
				for _, j := range candidates {
					if j.PrimaryIdentifier == id {
						r.ServiceDate = GTFSServiceDate(j, r.ObservedAt)
						break
					}
				}
			}
			return id, nil
		}
		paths = true
	}
}

func (r *GTFSRT) activeTrips(rows []ctdf.Journey, date time.Time) []*ctdf.Journey {
	info := r.IdentifyingInformation
	var active []*ctdf.Journey
	for n := range rows {
		j := &rows[n]
		if date.IsZero() && !r.ObservedAt.IsZero() && GTFSServiceDate(j, r.ObservedAt).IsZero() {
			continue
		}
		if j.PrimaryIdentifier == "" || (info["StrictGTFSTrip"] == "true" && j.Availability == nil) ||
			(!date.IsZero() && j.Availability != nil && !j.Availability.MatchDate(date)) {
			continue
		}
		if start := j.OtherIdentifiers["GTFS-TripStartTime"]; start != "" && info["TripStartTime"] != "" && start != info["TripStartTime"] {
			continue
		}
		active = append(active, j)
	}
	if len(active) > 1 && info["TripStartTime"] != "" {
		// Prefer explicit frequency instances. Some ordinary trips only have
		// a scheduled departure clock, including hours beyond midnight.
		var exact, clock []*ctdf.Journey
		for _, j := range active {
			if j.OtherIdentifiers["GTFS-TripStartTime"] == info["TripStartTime"] {
				exact = append(exact, j)
			}
			start := j.DepartureTime
			if !start.IsZero() && start.Year() == 0 && fmt.Sprintf("%02d:%02d:%02d", 24*(start.YearDay()-1)+start.Hour(), start.Minute(), start.Second()) == info["TripStartTime"] {
				clock = append(clock, j)
			}
		}
		if len(exact) > 0 {
			active = exact
		} else if len(clock) > 0 {
			active = clock
		}
	}
	if len(active) > 1 {
		active = slices.DeleteFunc(active, func(j *ctdf.Journey) bool {
			route := j.OtherIdentifiers["GTFS-RouteID"]
			return (route != "" && info["RouteID"] != "" && route != info["RouteID"]) || (j.Direction != "" && info["DirectionID"] != "" && j.Direction != info["DirectionID"])
		})
	}
	return active
}

// Regional feeds reference the schedule pattern until the trip is matched.
// Bind only to the candidate's own dataset, never a suffix-only stop match.
func GTFSStopForJourney(stop, journeyID string) string {
	pattern, raw, ok := strings.Cut(stop, "-stop-")
	if !ok || raw == "" || !strings.Contains(pattern, "*") {
		return stop
	}
	dataset, _, found := strings.Cut(journeyID, "-journey-")
	if !found || !matchesRegionalDataset(pattern, dataset) {
		return stop
	}
	return dataset + "-stop-" + raw
}

func (r *GTFSRT) resolveTrips(rows []*ctdf.Journey) (string, error) {
	var selected *ctdf.Journey
	for _, j := range rows {
		if len(j.Calls) < 2 || j.ValidatePath() != nil {
			return "", errGTFSJourneyNotFound
		}
		next := 0
		for _, call := range j.Calls {
			if next < len(r.StopIDs) && call.StopRef == GTFSStopForJourney(r.StopIDs[next], j.PrimaryIdentifier) {
				next++
			}
		}
		if next < len(r.StopIDs) {
			r.StopDependent = true
			continue
		}
		if selected != nil && !sameScheduledRun(selected, j) {
			return "", ErrAmbiguousTrip
		}
		if selected == nil || j.PrimaryIdentifier < selected.PrimaryIdentifier {
			selected = j
		}
	}
	if selected == nil {
		return "", errGTFSJourneyNotFound
	}
	return selected.PrimaryIdentifier, nil
}

// Dataset-local IDs can differ for the same regional export. Never collapse
// trips merely because their endpoints or departure minutes agree.
func sameScheduledRun(a, b *ctdf.Journey) bool {
	if a.OperatorRef != b.OperatorRef || a.Direction != b.Direction || a.DepartureTimezone != b.DepartureTimezone || a.OtherIdentifiers["GTFS-RouteID"] != b.OtherIdentifiers["GTFS-RouteID"] || len(a.Calls) < 2 {
		return false
	}
	return slices.EqualFunc(a.Calls, b.Calls, func(x, y ctdf.JourneyCall) bool {
		return x.StopRef == y.StopRef && x.Start == y.Start && x.End == y.End && x.Arrival.Equal(y.Arrival) && x.Departure.Equal(y.Departure) && slices.Equal(x.Activity, y.Activity)
	})
}

func datasetIDFilter(linkedDataset string) any {
	if !strings.Contains(linkedDataset, "*") {
		return linkedDataset
	}
	return bson.M{"$regex": "^" + datasetIDPattern(linkedDataset) + "$"}
}

func datasetIDPattern(linkedDataset string) string {
	// Treat '*' in LinkedDataset as a glob while escaping all other regex metacharacters.
	return strings.ReplaceAll(regexp.QuoteMeta(linkedDataset), `\*`, `.*`)
}

func IsUnknownTrip(err error) bool { return errors.Is(err, errGTFSJourneyNotFound) }

func IsJourneyMiss(err error) bool {
	return err == ErrAmbiguousTrip || err == ErrInactiveTrip || isSiriNoMatch(err) || errors.Is(err, errGTFSJourneyNotFound) || errors.Is(err, nyct.ErrTripNotFound) || errors.Is(err, nyct.ErrAmbiguousTrip) || errors.Is(err, nyct.ErrInvalidTrip)
}

func GTFSLocalID(dataset, linkedDataset, timeframe, tripID string) string {
	if linkedDataset == nyct.SubwayDataset {
		if key := nyct.TripID(tripID); key != "" {
			// Keep paths distinct in the identification cache. Pathless updates
			// resolve separately and are accepted only when unambiguous.
			return fmt.Sprintf("%s-realtime-%s-%s", linkedDataset, timeframe, key)
		}
	}
	return fmt.Sprintf("%s-realtime-%s-%s", dataset, timeframe, tripID)
}

func MappingKey(localID string) string {
	return fmt.Sprintf("realtime-identification:v2:%s", localID)
}

// GTFSServiceDate resolves an omitted start_date in the timetable's timezone.
// Compare adjacent local runs before checking the calendar, so an inactive
// daytime trip cannot be silently reassigned to yesterday's service.
func GTFSServiceDate(j *ctdf.Journey, observed time.Time) time.Time {
	loc, err := ScheduleLocation(j.DepartureTimezone)
	if err != nil || observed.IsZero() {
		return time.Time{}
	}
	local := observed.In(loc)
	today := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
	day := today
	best := time.Duration(1<<63 - 1)
	for _, offset := range []int{0, -1, 1} {
		candidate := today.AddDate(0, 0, offset)
		var start, end time.Time
		for departure, arrival := range ctdf.ScheduledLegTimesOnServiceDate(j, candidate) {
			if start.IsZero() {
				start = departure
			}
			end = arrival
		}
		if start.IsZero() {
			break
		}
		if end.Before(start) {
			end = start
		}
		distance := max(start.Sub(observed), observed.Sub(end), 0)
		if (offset == 1 || offset == -1) && distance > time.Hour {
			continue
		}
		if distance < best {
			best, day = distance, candidate
		}
	}
	if j.Availability != nil && !j.Availability.MatchDate(day) {
		return time.Time{}
	}
	return time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.UTC)
}

// Keep optional route and direction scoped even when only one is supplied.
func GTFSMappingID(base, route, direction string, undated bool) string {
	if undated {
		base += "|undated"
	}
	if route == "" && direction == "" {
		return base
	}
	return fmt.Sprintf("%s|%d:%s|%s", base, len(route), route, direction)
}

// ParseGTFSServiceDate accepts the standard GTFS-RT YYYYMMDD date and the
// dashed variant used by some producers. A supplied invalid date is not
// interchangeable with an absent date.
func ParseGTFSServiceDate(raw string) (time.Time, error) {
	layout := "20060102"
	if len(raw) == len("2006-01-02") {
		layout = "2006-01-02"
	}
	date, err := time.Parse(layout, raw)
	if err == nil && date.Year() < 2 {
		return time.Time{}, fmt.Errorf("invalid GTFS service date %q", raw)
	}
	return date, err
}
