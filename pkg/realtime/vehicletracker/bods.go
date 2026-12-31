package vehicletracker

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/realtime/vehicletracker/identifiers"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

var nottinghamJourneyRef = regexp.MustCompile(`^[0-9]+-(NT[A-Za-z0-9]+)-(Out|In)-([A-Za-z0-9]+)-NT([A-Za-z0-9]+)-(\d{4}-\d\d-\d\d)T(\d\d):(\d\d):00-(\d{4}-\d\d-\d\d)$`)

type bodsDeparture struct {
	origin, destination, direction string
	clock                          ctdf.ServiceTime
	brighton                       bool
}

// GPS-backed matches use the existing short location cache lifetime.
func identifySiriJourney(s identifiers.SiriVM, day time.Time, location ctdf.Location) (id string, matchedByLocation bool, err error) {
	dep, ok := parseBODSDeparture(s, day)
	if !ok {
		id, err = s.IdentifyJourney()
		return id, false, err
	}
	candidate, needsGPS, err := dep.lookup(s, day)
	if err != nil {
		return "", false, err
	}
	if candidate == nil {
		return "", false, identifiers.ErrBODSDeparture
	}
	if needsGPS {
		matches, err := bodsPositionMatches(candidate, location)
		if err != nil {
			return "", false, err
		}
		if !matches {
			return "", false, identifiers.ErrBODSDeparture
		}
	}
	return candidate.PrimaryIdentifier, needsGPS, nil
}

// These operators omit OriginAimedDepartureTime. Only interpret the codes for
// their observed BODS formats, never as a general SIRI time or stop alias.
func parseBODSDeparture(s identifiers.SiriVM, day time.Time) (bodsDeparture, bool) {
	info := s.IdentifyingInformation
	var dep bodsDeparture
	if s.SourceDataset != "gb-dft-bods-sirivm-all" || info["OriginAimedDepartureTime"] != "" || info["PublishedLineName"] == "" || s.CurrentTime.IsZero() {
		return dep, false
	}
	switch info["DirectionRef"] {
	case "outbound":
		dep.direction = "0"
	case "inbound":
		dep.direction = "1"
	default:
		return dep, false
	}
	dep.origin, dep.destination = info["OriginRef"], info["DestinationRef"]
	var hhmm string
	offset := 0
	switch info["OperatorRef"] {
	case "gb-noc-NCTR": // Nottingham City Transport
		ref := info["VehicleJourneyRef"]
		parts := nottinghamJourneyRef.FindStringSubmatch(ref)
		if parts == nil || info["DatedVehicleJourneyRef"] != ref || parts[1] != info["ServiceNameRef"] || parts[1] != "NT"+info["PublishedLineName"] ||
			strings.ToLower(parts[2])+"bound" != info["DirectionRef"] || parts[3] != info["BlockRef"] || parts[8] != info["FramedVehicleJourneyDate"] ||
			parts[8] != day.Format(time.DateOnly) || dep.origin != "" || !strings.HasPrefix(dep.destination, "gb-atco-NT") || dep.destination == "gb-atco-NT" {
			return dep, false
		}
		dep.origin = "gb-atco-" + parts[4]
		dep.destination = "gb-atco-" + strings.TrimPrefix(dep.destination, "gb-atco-NT")
		if parts[5] == day.AddDate(0, 0, 1).Format(time.DateOnly) {
			offset = 1
		} else if parts[5] != day.Format(time.DateOnly) {
			return dep, false
		}
		hhmm = parts[6] + parts[7]
	case "gb-noc-BHBC": // Brighton & Hove
		_, err := strconv.ParseUint(info["DatedVehicleJourneyRef"], 10, 32)
		if err != nil || info["ServiceNameRef"] != info["PublishedLineName"] || info["VehicleJourneyRef"] != "" || dep.origin == "" || dep.destination == "" {
			return dep, false
		}
		hhmm = info["TicketMachineJourneyCode"]
		dep.brighton = true
	default:
		return dep, false
	}
	clock, err := ctdf.ParseClock("1504", hhmm)
	if err != nil || len(hhmm) != 4 {
		return dep, false
	}
	dep.clock = clock.Add(time.Duration(offset) * 24 * time.Hour)
	return dep, true
}

// Use the published GTFS origin clock, including its service-day offset.
// Never apply the usual five-minute tolerance to an inferred departure.
func (d bodsDeparture) lookup(s identifiers.SiriVM, day time.Time) (*ctdf.Journey, bool, error) {
	services, err := s.IdentifyExactLine()
	if identifiers.IsJourneyMiss(err) {
		return nil, false, identifiers.ErrBODSDeparture
	}
	if err != nil {
		return nil, false, err
	}
	query := bson.M{
		"serviceref": bson.M{"$in": services}, "operatorref": s.IdentifyingInformation["OperatorRef"],
		"direction": d.direction, "departuretime": d.clock, "datasource.originalformat": "gtfs-schedule",
	}
	if !d.brighton {
		query["originstoprefs"], query["destinationstoprefs"] = d.origin, d.destination
	}
	projection := bson.M{
		"_id": 0, "primaryidentifier": 1, "availability": 1, "departuretimezone": 1, "trackref": 1, "datasource.originalformat": 1,
		"calls.stopref": 1, "calls.start": 1, "calls.end": 1, "calls.arrival": 1, "calls.departure": 1, "calls.outgoing.trackref": 1,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	const limit = 32
	cursor, err := database.GetCollection("journeys").Find(ctx, query, options.Find().SetProjection(projection).SetLimit(limit+1))
	if err != nil {
		return nil, false, err
	}
	var rows []*ctdf.Journey
	if err := cursor.All(ctx, &rows); err != nil {
		return nil, false, err
	}
	if len(rows) > limit {
		return nil, false, nil
	}
	return d.selectTrip(rows, day, s.CurrentTime)
}

func (d bodsDeparture) selectTrip(rows []*ctdf.Journey, day, observed time.Time) (*ctdf.Journey, bool, error) {
	var exact, partial *ctdf.Journey
	active := 0
	for _, j := range rows {
		if j.Availability == nil || !j.Availability.MatchDate(day) {
			continue
		}
		active++
		if err := j.ValidatePath(); err != nil {
			return nil, false, err
		}
		if j.PrimaryIdentifier == "" || len(j.Calls) < 2 || !j.Calls[0].Departure.Equal(d.clock) || !plausibleRun(j, day, observed) {
			continue
		}
		if j.LegCount() != len(j.Calls)-1 {
			continue
		}
		origin, destination := j.Calls[0].StopRef == d.origin, j.Calls[len(j.Calls)-1].StopRef == d.destination
		if origin && destination {
			if exact != nil {
				return nil, false, nil
			}
			exact = j
		} else if origin || destination {
			partial = j
		}
	}
	// Brighton sometimes reports a different terminus. Require a unique
	// departure across the whole direction and verify its track against GPS.
	if d.brighton && active == 1 && partial != nil {
		return partial, true, nil
	}
	return exact, false, nil
}

func bodsPositionMatches(j *ctdf.Journey, location ctdf.Location) (bool, error) {
	if location.Type != "Point" || len(location.Coordinates) < 2 {
		return false, nil
	}
	tracks, ok, _ := hydrateJourneyTracksWithCache(j)
	if !ok {
		return false, errors.New("incomplete journey track lookup")
	}
	match, ok := (journeyView{journey: j, tracks: tracks}).matchJourneyProgress(location)
	return ok && match.DistanceMetres <= locationCandidateDistanceMetres, nil
}
