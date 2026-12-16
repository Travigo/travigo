package identifiers

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

var datedJourneySuffix = regexp.MustCompile(`:\d{4}-\d{2}-\d{2}$`)

// SiriLite resolves the references used by SIRI Lite feeds against the linked
// GTFS dataset. Unlike legacy SIRI-SX, SIRI Lite identifiers are not GB-specific.
type SiriLite struct {
	IdentifyingInformation map[string]string
}

func (r *SiriLite) IdentifyStop() (string, error) {
	return r.identify("stops", "stop", r.IdentifyingInformation["StopPointRef"])
}

func (r *SiriLite) IdentifyService() (string, error) {
	lineRef := r.IdentifyingInformation["LineRef"]
	if lineRef == "" {
		lineRef = r.IdentifyingInformation["RouteID"]
	}
	if service, err := r.identify("services", "service", lineRef); err == nil {
		return service, nil
	}
	linkedDataset := r.IdentifyingInformation["LinkedDataset"]
	for _, name := range []string{r.IdentifyingInformation["PublishedLineName"], lineRef} {
		if name == "" || linkedDataset == "" {
			continue
		}
		query := ctdf.ServiceLineNameFilter(name)
		query["datasource.datasetid"] = linkedDataset
		services, err := findPrimaryIdentifiers(database.GetCollection("services"), query, 2)
		if err != nil {
			return "", err
		}
		if len(services) == 1 {
			return services[0], nil
		}
	}
	return "", errSiriService
}

func (r *SiriLite) identify(collectionName, kind, value string) (string, error) {
	if value == "" {
		return "", errors.New("Missing SIRI Lite reference")
	}
	linkedDataset := r.IdentifyingInformation["LinkedDataset"]
	if linkedDataset == "" {
		return "", errors.New("Missing linkedDataset")
	}

	values := []string{value}
	if !strings.HasPrefix(value, linkedDataset+"-"+kind+"-") {
		values = append(values, fmt.Sprintf("%s-%s-%s", linkedDataset, kind, value))
	}
	if kind == "service" {
		values = append(values, "gtfs-route-"+value)
	}

	filters := make(bson.A, 0, len(values)*2)
	for _, candidate := range values {
		filters = append(filters,
			bson.M{"primaryidentifier": candidate},
			bson.M{"otheridentifiers": candidate},
		)
	}
	query := bson.M{
		"$or":                  filters,
		"datasource.datasetid": linkedDataset,
	}
	identifiers, err := findPrimaryIdentifiers(database.GetCollection(collectionName), query, 2)
	if err != nil {
		return "", err
	}
	if len(identifiers) != 1 {
		return "", fmt.Errorf("Could not find uniquely referenced %s", kind)
	}
	return identifiers[0], nil
}

func (r *SiriLite) IdentifyJourney() (string, error) {
	info := r.IdentifyingInformation
	if info["StrictGTFSTrip"] == "true" {
		// Require the published trip key and operating day. Never guess a
		// substitute from a line, departure clock, or a nearby vehicle.
		if info["TripID"] == "" || info["TripStartDate"] == "" {
			return "", ErrInactiveTrip
		}
		return (&GTFSRT{IdentifyingInformation: info}).IdentifyJourney()
	}
	linkedDataset := info["LinkedDataset"]
	if linkedDataset == "" {
		return "", errors.New("Missing linkedDataset")
	}

	tripIDs := []string{info["TripID"], info["VehicleJourneyRef"], info["DatedVehicleJourneyRef"]}
	var candidates []string
	seen := make(map[string]bool)
	for _, tripID := range tripIDs {
		if tripID == "" {
			continue
		}
		for _, candidate := range []string{tripID, datedJourneySuffix.ReplaceAllString(tripID, "")} {
			if candidate != "" && !seen[candidate] {
				seen[candidate] = true
				candidates = append(candidates, candidate)
			}
		}
	}
	if len(candidates) == 0 {
		return "", errSiriMissing
	}

	journeys, err := findPrimaryIdentifiers(database.GetCollection("journeys"), bson.M{
		"otheridentifiers.GTFS-TripID": bson.M{"$in": candidates},
		"datasource.datasetid":         linkedDataset,
	}, 2)
	if err != nil {
		return "", err
	}
	if len(journeys) == 1 {
		return journeys[0], nil
	}
	if len(journeys) > 1 {
		return "", errGTFSJourneyNotFound
	}
	return r.identifyJourneyByServiceAndDeparture()
}

func (r *SiriLite) identifyJourneyByServiceAndDeparture() (string, error) {
	info := r.IdentifyingInformation
	linkedDataset := info["LinkedDataset"]
	departure, err := time.Parse(time.RFC3339Nano, info["OriginAimedDepartureTime"])
	if err != nil {
		return "", errGTFSJourneyNotFound
	}
	serviceID, err := r.IdentifyService()
	if err != nil {
		return "", err
	}
	query := bson.M{"serviceref": serviceID, "datasource.datasetid": linkedDataset}
	if origin := info["OriginRef"]; origin != "" {
		query["calls.stopref"] = fmt.Sprintf("%s-stop-%s", linkedDataset, origin)
	}
	projection := bson.M{
		"primaryidentifier": 1, "availability": 1, "departuretimezone": 1,
		"calls.stopref": 1, "calls.arrival": 1, "calls.departure": 1,
	}
	const candidateLimit = 1000
	cursor, err := database.GetCollection("journeys").Find(context.Background(), query,
		options.Find().SetProjection(projection).SetLimit(candidateLimit+1))
	if err != nil {
		return "", err
	}
	defer cursor.Close(context.Background())

	serviceDate := departure
	if framedDate, parseErr := time.Parse("2006-01-02", info["FramedVehicleJourneyDate"]); parseErr == nil {
		serviceDate = framedDate
	}
	bestID := ""
	bestDifference := time.Duration(1<<63 - 1)
	ambiguous := false
	count := 0
	for cursor.Next(context.Background()) {
		count++
		if count > candidateLimit {
			return "", errSiriMany
		}
		var journey ctdf.Journey
		if err := cursor.Decode(&journey); err != nil {
			return "", err
		}
		if journey.Availability != nil && !journey.Availability.MatchDate(serviceDate) {
			continue
		}
		location := departure.Location()
		if journey.DepartureTimezone != "" {
			if timezone, err := time.LoadLocation(journey.DepartureTimezone); err == nil {
				location = timezone
			}
		}
		for _, call := range journey.Calls {
			if origin := info["OriginRef"]; origin != "" && call.StopRef != fmt.Sprintf("%s-stop-%s", linkedDataset, origin) {
				continue
			}
			scheduledDeparture := call.Departure
			if scheduledDeparture.IsZero() {
				scheduledDeparture = call.Arrival
			}
			if scheduledDeparture.IsZero() {
				continue
			}
			difference := clockDifference(departure.In(location), scheduledDeparture.In(location))
			if difference > 2*time.Minute {
				continue
			}
			if difference < bestDifference {
				bestID = journey.PrimaryIdentifier
				bestDifference = difference
				ambiguous = false
			} else if difference == bestDifference && bestID != journey.PrimaryIdentifier {
				ambiguous = true
			}
		}
	}
	if err := cursor.Err(); err != nil {
		return "", err
	}
	if bestID == "" || ambiguous {
		return "", errGTFSJourneyNotFound
	}
	return bestID, nil
}

func clockDifference(left, right time.Time) time.Duration {
	leftSeconds := left.Hour()*3600 + left.Minute()*60 + left.Second()
	rightSeconds := right.Hour()*3600 + right.Minute()*60 + right.Second()
	difference := time.Duration(leftSeconds-rightSeconds) * time.Second
	if difference < 0 {
		difference = -difference
	}
	if difference > 12*time.Hour {
		difference = 24*time.Hour - difference
	}
	return difference
}
