package identifiers

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/realtime/telemetry"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

var serviceNameNumberSuffixRegex = regexp.MustCompile("^\\D+(\\d+)$")

var (
	ErrSiriArrivalAmbiguous = errors.New("no unique SIRI departure and arrival match")
	ErrBODSDeparture        = errors.New("no verified BODS departure")
	errSiriOperator         = errors.New("Could not find referenced Operator")
	errSiriService          = errors.New("Could not find related Service")
	errSiriMissing          = errors.New("Missing journey identifiers and endpoints")
	errSiriJourney          = errors.New("Could not find related Journeys")
	errSiriNoTime           = errors.New("Could not narrow down to single Journey with departure time. Now zero")
	errSiriMany             = errors.New("Could not narrow down to single Journey by time. Still many remaining")
)

func isSiriNoMatch(err error) bool {
	switch err {
	case ErrBODSDeparture, ErrSiriArrivalAmbiguous, errSiriOperator, errSiriService, errSiriMissing, errSiriJourney, errSiriNoTime, errSiriMany:
		return true
	}
	return false
}

type SiriVM struct {
	IdentifyingInformation map[string]string
	CurrentTime            time.Time
	SourceDataset          string
}

func (i *SiriVM) IdentifyServices() ([]string, error) {
	return i.identifyServices(true, i.serviceNames())
}

// IdentifyExactLine prevents an inferred departure on e.g. N25 from
// selecting a daytime 25 by its numeric suffix.
func (i *SiriVM) IdentifyExactLine() ([]string, error) {
	return i.identifyServices(false, []string{i.IdentifyingInformation["PublishedLineName"]})
}

func (i *SiriVM) identifyServices(allowSuffix bool, serviceNames []string) ([]string, error) {
	started := time.Now()
	defer func() { telemetry.Observe(telemetry.SiriServices, time.Since(started)) }()

	info := i.IdentifyingInformation
	key := lookupKey(append([]string{Publication(info["LinkedDataset"]), info["LinkedDataset"], info["OperatorRef"], strconv.FormatBool(allowSuffix)}, serviceNames...)...)
	return siriServices.get(key, func() ([]string, error) {
		operator, err := siriOperators.get(info["OperatorRef"], func() (*ctdf.Operator, error) {
			return getSiriOperator(info["OperatorRef"])
		})
		if err != nil {
			return nil, err
		}
		return getSiriServices(operator, allowSuffix, serviceNames...)
	})
}

func (i *SiriVM) serviceNames() []string {
	return uniqueNonEmptyStrings([]string{
		i.IdentifyingInformation["PublishedLineName"],
		i.IdentifyingInformation["ServiceNameRef"],
	})
}

func getSiriOperator(operatorRef string) (*ctdf.Operator, error) {
	var operator *ctdf.Operator
	operatorsCollection := database.GetCollection("operators")
	query := bson.M{"$or": bson.A{bson.M{"primaryidentifier": operatorRef}, bson.M{"otheridentifiers": operatorRef}}}
	opts := options.FindOne().SetProjection(bson.M{"primaryidentifier": 1, "otheridentifiers": 1})
	if err := operatorsCollection.FindOne(context.Background(), query, opts).Decode(&operator); err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, errSiriOperator
		}
		return nil, err
	}
	return operator, nil
}

func getSiriServices(operator *ctdf.Operator, allowSuffix bool, serviceNames ...string) ([]string, error) {
	serviceNames = uniqueNonEmptyStrings(serviceNames)
	if len(serviceNames) == 0 {
		return nil, errSiriService
	}

	services, err := siriOperatorServices.get(Publication("gb-dft-bods-gtfs-schedule-*")+":"+operator.PrimaryIdentifier, func() ([]*ctdf.Service, error) {
		servicesCollection := database.GetCollection("services")
		opts := options.Find().SetProjection(bson.D{
			bson.E{Key: "primaryidentifier", Value: 1},
			bson.E{Key: "otheridentifiers", Value: 1},
			bson.E{Key: "servicename", Value: 1},
			bson.E{Key: "publisherservicename", Value: 1},
		})
		operatorRefs := append([]string{operator.PrimaryIdentifier}, operator.OtherIdentifiers...)
		operatorRefs = uniqueNonEmptyStrings(operatorRefs)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cursor, err := servicesCollection.Find(ctx, bson.M{"operatorref": bson.M{"$in": operatorRefs}}, opts)

		if err != nil {
			return nil, err
		}
		defer cursor.Close(ctx)

		services := make([]*ctdf.Service, 0, 4)
		for cursor.Next(ctx) {
			var service *ctdf.Service
			err := cursor.Decode(&service)
			if err != nil {
				return nil, err
			}

			services = append(services, service)
		}
		if err := cursor.Err(); err != nil {
			return nil, err
		}
		return services, nil
	})
	if err != nil {
		return nil, err
	}
	var exact, fuzzy []*ctdf.Service
	for _, service := range services {
		if serviceMatchesAnyName(service, serviceNames, false) {
			exact = append(exact, service)
		} else if allowSuffix && serviceMatchesAnyName(service, serviceNames, true) {
			fuzzy = append(fuzzy, service)
		}
	}
	matched := exact
	if len(matched) == 0 {
		matched = fuzzy
	}
	serviceRefs := make([]string, 0, len(matched)*2)
	for _, service := range matched {
		serviceRefs = append(serviceRefs, service.PrimaryIdentifier)
		// The service linker can merge several source services into one
		// canonical record. Journeys keep their original ServiceRef, so SIRI
		// candidate lookup must include the service aliases as well.
		serviceRefs = append(serviceRefs, service.OtherIdentifiers...)
	}
	serviceRefs = uniqueNonEmptyStrings(serviceRefs)
	if len(serviceRefs) == 0 {
		return nil, errSiriService
	}
	slices.Sort(serviceRefs)
	return serviceRefs, nil
}

func serviceMatchesAnyName(service *ctdf.Service, names []string, allowSuffix bool) bool {
	candidates := []string{service.LineName(), service.ServiceName}
	if service.PublisherServiceName != nil {
		candidates = append(candidates, *service.PublisherServiceName)
	}
	candidates = append(candidates, service.OtherIdentifiers...)
	for _, name := range names {
		for _, candidate := range candidates {
			if normalizeServiceName(candidate) == normalizeServiceName(name) {
				return true
			}
			if allowSuffix && sameServiceName(candidate, name) {
				return true
			}
		}
	}
	return false
}

var serviceNameCleaner = strings.NewReplacer(" ", "", "-", "", "/", "")

func normalizeServiceName(value string) string {
	value = strings.ToUpper(strings.TrimSpace(value))
	return serviceNameCleaner.Replace(value)
}

func uniqueNonEmptyStrings(values []string) []string {
	seen := map[string]bool{}
	result := make([]string, 0, len(values))
	for _, value := range values {
		if value != "" && !seen[value] {
			seen[value] = true
			result = append(result, value)
		}
	}
	return result
}

func sameServiceName(left, right string) bool {
	if normalizeServiceName(left) == normalizeServiceName(right) {
		return true
	}
	match := serviceNameNumberSuffixRegex.FindStringSubmatch(strings.TrimSpace(right))
	return len(match) == 2 && normalizeServiceName(left) == match[1]
}

func SiriServiceDate(frame string, observed time.Time) time.Time {
	if day, err := time.Parse(ctdf.YearMonthDayFormat, frame); err == nil && day.Year() >= 2024 {
		return day
	}
	if observed.IsZero() {
		return time.Now()
	}
	return observed
}

func (i *SiriVM) IdentifyJourney() (string, error) {
	framedVehicleJourneyDate := SiriServiceDate(i.IdentifyingInformation["FramedVehicleJourneyDate"], i.CurrentTime)
	info := i.IdentifyingInformation
	var exactDeparture time.Time
	if aimed, err := parseSiriDateTime(info["OriginAimedDepartureTime"]); err == nil {
		exactDeparture = aimed
	}
	key := i.journeyCacheKey(framedVehicleJourneyDate)
	return siriJourneys.get(key, func() (string, error) {
		return i.findJourney(framedVehicleJourneyDate, exactDeparture)
	})
}

func (i *SiriVM) journeyCacheKey(framedVehicleJourneyDate time.Time) string {
	info := i.IdentifyingInformation
	aimedKey := "missing"
	if aimed, err := parseSiriDateTime(info["OriginAimedDepartureTime"]); err == nil {
		aimedKey = "minute:" + strconv.FormatInt(aimed.Unix()/60, 10)
	} else if raw := strings.TrimSpace(info["OriginAimedDepartureTime"]); raw != "" {
		aimedKey = "invalid:" + raw
	}
	keyParts := []string{
		Publication(info["LinkedDataset"]), i.SourceDataset, info["LinkedDataset"], framedVehicleJourneyDate.Format(ctdf.YearMonthDayFormat), info["OperatorRef"],
	}
	keyParts = append(keyParts, i.serviceNames()...)
	keyParts = append(keyParts,
		info["VehicleJourneyRef"], info["DatedVehicleJourneyRef"], info["TicketMachineJourneyCode"],
		info["BlockRef"], info["OriginRef"], info["DestinationRef"], info["DirectionRef"], aimedKey, info["DestinationAimedArrivalTime"],
	)
	return lookupKey(keyParts...)
}

func (i *SiriVM) findJourney(framedVehicleJourneyDate, exactDeparture time.Time) (string, error) {
	services, err := i.IdentifyServices()
	if err != nil {
		return "", err
	}
	vehicleJourneyRef := i.IdentifyingInformation["VehicleJourneyRef"]
	datedVehicleJourneyRef := i.IdentifyingInformation["DatedVehicleJourneyRef"]
	ticketMachineJourneyCode := i.IdentifyingInformation["TicketMachineJourneyCode"]
	blockRef := i.IdentifyingInformation["BlockRef"]
	journeysCollection := database.GetCollection("journeys")

	// Providers use VehicleJourneyRef inconsistently: in BODS it may be a
	// GTFS trip ID, while legacy SIRI feeds commonly expose a ticket-machine ID.
	if vehicleJourneyRef != "" || datedVehicleJourneyRef != "" || ticketMachineJourneyCode != "" {
		identifiedJourney, err := i.findReferencedJourneyByIdentifiers(journeysCollection, framedVehicleJourneyDate, services, []siriIdentifierValue{
			{field: "otheridentifiers.GTFS-TripID", value: vehicleJourneyRef},
			// Before the SIRI parser preserved both refs, dated refs were passed
			// here as VehicleJourneyRef. Retain that proven legacy GTFS-ID join.
			{field: "otheridentifiers.GTFS-TripID", value: datedVehicleJourneyRef},
			{field: "otheridentifiers.VehicleJourneyCode", value: vehicleJourneyRef},
			{field: "otheridentifiers.JourneyCode", value: vehicleJourneyRef},
			{field: "otheridentifiers.TicketMachineJourneyCode", value: vehicleJourneyRef},
			{field: "realtimeidentifiers.TicketMachineJourneyCodeNormalized", value: ctdf.NormalizeTicketMachineJourneyCode(vehicleJourneyRef)},
			{field: "otheridentifiers.TicketMachineJourneyCode", value: datedVehicleJourneyRef},
			{field: "realtimeidentifiers.TicketMachineJourneyCodeNormalized", value: ctdf.NormalizeTicketMachineJourneyCode(datedVehicleJourneyRef)},
			{field: "otheridentifiers.TicketMachineJourneyCode", value: ticketMachineJourneyCode},
			{field: "realtimeidentifiers.TicketMachineJourneyCodeNormalized", value: ctdf.NormalizeTicketMachineJourneyCode(ticketMachineJourneyCode)},
		})
		if err == nil {
			return identifiedJourney.PrimaryIdentifier, nil
		}
		if err == ErrSiriArrivalAmbiguous || !isSiriNoMatch(err) {
			return "", err
		}
	}

	// Fallback to Block Ref (incorrect usage of block ref but it kinda works).
	// DfT hashes BODS block IDs during GTFS import, so raw SIRI BlockRef values
	// cannot identify those rows and only add a guaranteed miss.
	if blockRef != "" && !isBODSDataset(i.SourceDataset) {
		started := time.Now()
		candidates, lookupErr := getAvailableJourneys(journeysCollection, framedVehicleJourneyDate, bson.M{
			"serviceref":                   bson.M{"$in": services},
			"otheridentifiers.BlockNumber": blockRef,
		}, time.Time{})
		identifiedJourney, err := i.selectJourney(telemetry.SiriBlockRef, time.Since(started), candidates, lookupErr, time.Time{})
		if err == nil {
			return identifiedJourney.PrimaryIdentifier, nil
		}
		if err == ErrSiriArrivalAmbiguous || !isSiriNoMatch(err) {
			return "", err
		}
	}

	// If we fail with the ID codes then use both endpoints whenever supplied.
	query := bson.M{}
	if originRef := normalizeSIRIStopRef(i.IdentifyingInformation["OriginRef"]); originRef != "" {
		query["originstoprefs"] = originRef
	}
	if destinationRef := normalizeSIRIStopRef(i.IdentifyingInformation["DestinationRef"]); destinationRef != "" {
		query["destinationstoprefs"] = destinationRef
	}
	if len(query) == 0 {
		return "", errSiriMissing
	}
	query["serviceref"] = bson.M{"$in": services}
	started := time.Now()
	candidates, lookupErr := getSiriStopJourneys(journeysCollection, framedVehicleJourneyDate, query, exactDeparture, i.IdentifyingInformation["DirectionRef"])
	identifiedJourney, err := i.selectJourney(telemetry.SiriStops, time.Since(started), candidates, lookupErr, exactDeparture)

	if err != nil {
		return "", err
	}
	return identifiedJourney.PrimaryIdentifier, nil
}

func isBODSDataset(datasetID string) bool {
	return strings.Contains(strings.ToLower(datasetID), "bods")
}

func normalizeSIRIStopRef(value string) string {
	value = strings.TrimSpace(value)
	if value == "gb-atco-" {
		return ""
	}
	return value
}

type siriIdentifierValue struct {
	field string
	value string
}

func (i *SiriVM) findReferencedJourney(collection *mongo.Collection, date time.Time, services []string, ref string) (*ctdf.Journey, error) {
	return i.findReferencedJourneyByIdentifiers(collection, date, services, []siriIdentifierValue{
		{field: "otheridentifiers.GTFS-TripID", value: ref},
		{field: "otheridentifiers.TicketMachineJourneyCode", value: ref},
	})
}

func (i *SiriVM) findReferencedJourneyByIdentifiers(collection *mongo.Collection, date time.Time, services []string, identifiers []siriIdentifierValue) (*ctdf.Journey, error) {
	valid := make([]siriIdentifierValue, 0, len(identifiers))
	seen := make(map[string]struct{}, len(identifiers))
	keyParts := append([]string{Publication(i.IdentifyingInformation["LinkedDataset"])}, services...)
	for _, identifier := range identifiers {
		if identifier.field == "" || identifier.value == "" {
			continue
		}
		identity := identifier.field + "\x00" + identifier.value
		if _, exists := seen[identity]; exists {
			continue
		}
		seen[identity] = struct{}{}
		valid = append(valid, identifier)
		keyParts = append(keyParts, identity)
	}
	if len(valid) == 0 {
		return nil, errSiriJourney
	}
	key := lookupKey(keyParts...)
	if _, ok := siriReferenceMisses.lookup(key); ok {
		return nil, errSiriJourney
	}

	// Keep all indexed references in one OR query so a unique GTFS match alone
	// cannot hide a conflicting ticket-machine match. Repeat serviceref inside
	// each branch so MongoDB can use the corresponding compound partial index
	// instead of scanning the broad serviceref index.
	started := time.Now()
	fieldValues := make(map[string][]string)
	fieldOrder := make([]string, 0, len(valid))
	for _, identifier := range valid {
		if _, exists := fieldValues[identifier.field]; !exists {
			fieldOrder = append(fieldOrder, identifier.field)
		}
		fieldValues[identifier.field] = append(fieldValues[identifier.field], identifier.value)
	}
	clauses := make(bson.A, 0, len(fieldOrder))
	for _, field := range fieldOrder {
		clauses = append(clauses, bson.M{
			"serviceref": bson.M{"$in": services},
			field:        bson.M{"$in": uniqueNonEmptyStrings(fieldValues[field])},
		})
	}
	combined, lookupErr := getAvailableJourneys(collection, date, bson.M{
		"$or": clauses,
	}, time.Time{})
	if lookupErr == nil && combined.count == 0 {
		siriReferenceMisses.store(key, struct{}{}, nil)
	}
	return i.selectJourney(telemetry.SiriJourneyRef, time.Since(started), combined, lookupErr, time.Time{})
}

func (i *SiriVM) selectJourney(fallback telemetry.SiriFallback, lookup time.Duration, candidates siriJourneyCandidates, lookupErr error, exactDeparture time.Time) (*ctdf.Journey, error) {
	started := time.Now()
	if lookupErr != nil {
		telemetry.ObserveSiriFallback(fallback, lookup, 0, candidates.count, len(candidates.available), false)
		return nil, lookupErr
	}
	journey := candidates.exactMatch
	if journey == nil {
		journey = i.exactDepartureMatch(candidates, exactDeparture)
	}
	var err error
	if journey == nil {
		journey, err = i.narrowJourneys(candidates.available, true)
	}
	telemetry.ObserveSiriFallback(fallback, lookup, time.Since(started), candidates.count, len(candidates.available), err == nil)
	return journey, err
}

const siriExactCandidateLimit = 16

func (i *SiriVM) exactDepartureMatch(candidates siriJourneyCandidates, aimed time.Time) *ctdf.Journey {
	return exactSiriDepartureMatchAtStops(candidates, aimed, i.IdentifyingInformation["DirectionRef"],
		normalizeSIRIStopRef(i.IdentifyingInformation["OriginRef"]), normalizeSIRIStopRef(i.IdentifyingInformation["DestinationRef"]))
}

func exactSiriDepartureMatch(candidates siriJourneyCandidates, aimed time.Time, direction string) *ctdf.Journey {
	return exactSiriDepartureMatchAtStops(candidates, aimed, direction, "", "")
}

func exactSiriDepartureMatchAtStops(candidates siriJourneyCandidates, aimed time.Time, direction, origin, destination string) *ctdf.Journey {
	if aimed.IsZero() {
		return nil
	}
	preferred := PreferredSiriDirection(candidates.available, direction)
	if len(preferred) == 0 {
		preferred = candidates.available
	}
	var match *ctdf.Journey
	matched := 0
	for _, journey := range preferred {
		if journey == nil || journey.PrimaryIdentifier == "" {
			continue
		}
		departures := siriDeparturesAtEndpoints(journey, origin, destination)
		exactAtStop := false
		for _, departure := range departures {
			if sameSiriScheduleMinute(departure, aimed, journey.DepartureTimezone) {
				exactAtStop = true
				break
			}
		}
		if !exactAtStop {
			continue
		}
		matched++
		if matched >= siriExactCandidateLimit {
			return nil
		}
		if match != nil {
			return nil
		}
		match = journey
	}
	return match
}

func PreferredSiriDirection(journeys []*ctdf.Journey, direction string) []*ctdf.Journey {
	if direction == "" {
		return nil
	}
	value := strings.ToLower(strings.TrimSpace(direction))
	if value == "1" || value == "2" {
		// SIRI's numeric convention is not the GTFS direction_id convention.
		// Do not interpret an unmatched numeric schedule value as a raw alias.
		return matchingSiriDirectionAliases(journeys, siriDirectionAliases(value))
	}
	for _, journey := range journeys {
		if strings.EqualFold(strings.TrimSpace(journey.Direction), strings.TrimSpace(direction)) {
			var exact []*ctdf.Journey
			for _, candidate := range journeys {
				if strings.EqualFold(strings.TrimSpace(candidate.Direction), strings.TrimSpace(direction)) {
					exact = append(exact, candidate)
				}
			}
			return exact
		}
	}
	aliases := siriDirectionAliases(direction)
	return matchingSiriDirectionAliases(journeys, aliases)
}

func matchingSiriDirectionAliases(journeys []*ctdf.Journey, aliases map[string]bool) []*ctdf.Journey {
	if len(aliases) == 0 {
		return nil
	}
	var mapped []*ctdf.Journey
	for _, journey := range journeys {
		if aliases[strings.ToLower(strings.TrimSpace(journey.Direction))] {
			mapped = append(mapped, journey)
		}
	}
	return mapped
}

func siriDirectionAliases(direction string) map[string]bool {
	value := strings.ToLower(strings.TrimSpace(direction))
	var aliases []string
	switch value {
	case "1", "outbound", "clockwise":
		aliases = []string{"false", "0", "outbound", "clockwise"}
	case "2", "inbound", "anticlockwise", "counterclockwise":
		aliases = []string{"true", "1", "inbound", "anticlockwise", "counterclockwise"}
	case "0", "false":
		aliases = []string{"false", "0", "outbound", "clockwise"}
	case "true":
		aliases = []string{"true", "1", "inbound", "anticlockwise", "counterclockwise"}
	default:
		return nil
	}
	result := make(map[string]bool, len(aliases))
	for _, alias := range aliases {
		result[alias] = true
	}
	return result
}

func parseSiriDateTime(value string) (time.Time, error) {
	if parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(value)); err == nil {
		return parsed, nil
	}
	return time.Parse(ctdf.XSDDateTimeFormat, strings.TrimSpace(value))
}

func sameSiriScheduleMinute(scheduleTime, aimed time.Time, timezone string) bool {
	if scheduleTime.IsZero() || aimed.IsZero() {
		return false
	}
	if timezone != "" {
		if location, err := ScheduleLocation(timezone); err == nil {
			aimed = aimed.In(location)
		}
	}
	return scheduleTime.Hour() == aimed.Hour() && scheduleTime.Minute() == aimed.Minute()
}

func anySiriScheduleMinute(scheduleTimes []time.Time, aimed time.Time, timezone string) bool {
	for _, scheduleTime := range scheduleTimes {
		if sameSiriScheduleMinute(scheduleTime, aimed, timezone) {
			return true
		}
	}
	return false
}

func anySiriScheduleWithinMinutes(scheduleTimes []time.Time, aimed time.Time, timezone string, allowance int) bool {
	if aimed.IsZero() {
		return false
	}
	if timezone != "" {
		if location, err := ScheduleLocation(timezone); err == nil {
			aimed = aimed.In(location)
		}
	}
	aimedMinutes := aimed.Hour()*60 + aimed.Minute()
	for _, scheduleTime := range scheduleTimes {
		if scheduleTime.IsZero() {
			continue
		}
		scheduleMinutes := scheduleTime.Hour()*60 + scheduleTime.Minute()
		difference := aimedMinutes - scheduleMinutes
		if difference > 720 {
			difference -= 1440
		} else if difference < -720 {
			difference += 1440
		}
		if difference <= allowance && difference >= -allowance {
			return true
		}
	}
	return false
}

func siriDeparturesAtEndpoints(journey *ctdf.Journey, origin, destination string) []time.Time {
	if journey == nil {
		return nil
	}
	if origin == "" {
		if destination != "" {
			found := false
			for _, call := range journey.Calls {
				if call.StopRef == destination {
					found = true
					break
				}
			}
			if !found {
				return nil
			}
		}
		if !journey.DepartureTime.IsZero() {
			return []time.Time{journey.DepartureTime}
		}
		return nil
	}
	var departures []time.Time
	for index, call := range journey.Calls {
		if call.StopRef != origin {
			continue
		}
		if destination != "" {
			if !journeyCallsConnect(journey, index, destination) {
				continue
			}
		}
		if !call.Departure.IsZero() {
			departures = append(departures, call.Departure)
		} else if !call.Arrival.IsZero() {
			departures = append(departures, call.Arrival)
		}
	}
	return departures
}

func siriJourneyMatchesEndpoints(journey *ctdf.Journey, origin, destination string) bool {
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
		if destination == "" || journeyCallsConnect(journey, index, destination) {
			return true
		}
	}
	return false
}

func journeyCallsConnect(journey *ctdf.Journey, originIndex int, destination string) bool {
	if journey == nil || originIndex < 0 || originIndex >= len(journey.Calls) || journey.Calls[originIndex].End {
		return false
	}
	for index := originIndex; index+1 < len(journey.Calls); index++ {
		from, to := journey.Calls[index], journey.Calls[index+1]
		if from.End || to.Start {
			return false
		}
		if to.StopRef == destination {
			return true
		}
	}
	return false
}

func (i *SiriVM) narrowJourneys(journeys []*ctdf.Journey, includeAvailabilityCondition bool) (*ctdf.Journey, error) {
	// Only re-hash candidates which passed the endpoint, direction and time checks
	// when retrying without availability conditions.
	validJourneys := make([]*ctdf.Journey, 0, len(journeys))
	for _, journey := range journeys {
		if journey != nil && journey.PrimaryIdentifier != "" {
			validJourneys = append(validJourneys, journey)
		}
	}
	if isBODSDataset(i.SourceDataset) {
		// SIRI and GTFS must choose the same representative for a journey
		// exported by more than one region, regardless of Mongo cursor order.
		slices.SortFunc(validJourneys, func(a, b *ctdf.Journey) int { return strings.Compare(a.PrimaryIdentifier, b.PrimaryIdentifier) })
	}
	originRef := normalizeSIRIStopRef(i.IdentifyingInformation["OriginRef"])
	destinationRef := normalizeSIRIStopRef(i.IdentifyingInformation["DestinationRef"])
	aimedArrival := i.IdentifyingInformation["DestinationAimedArrivalTime"]
	// Keep distinct trip IDs for the arrival check, even when their calls are
	// identical. The normal retry below still collapses equivalent journeys.
	journeys = validJourneys
	checkArrival := includeAvailabilityCondition && aimedArrival != "" && originRef != "" && destinationRef != ""
	if !checkArrival {
		journeys = ctdf.FilterIdenticalJourneys(journeys, includeAvailabilityCondition)
	}
	if originRef != "" || destinationRef != "" {
		filtered := make([]*ctdf.Journey, 0, len(journeys))
		for _, journey := range journeys {
			if siriJourneyMatchesEndpoints(journey, originRef, destinationRef) {
				filtered = append(filtered, journey)
			}
		}
		journeys = filtered
	}
	if directional := PreferredSiriDirection(journeys, i.IdentifyingInformation["DirectionRef"]); len(directional) > 0 {
		journeys = directional
	} else if i.IdentifyingInformation["DirectionRef"] != "" {
		checkArrival = false
	}

	if len(journeys) == 0 {
		return nil, errSiriJourney
	} else if len(journeys) == 1 {
		// Stop refs can reduce a broad service lookup to one active run, but
		// stops alone do not distinguish repeated trips on the same line. Keep
		// the time check even for a singleton candidate.
		if originRef != "" || destinationRef != "" {
			aimed := strings.TrimSpace(i.IdentifyingInformation["OriginAimedDepartureTime"])
			aimedTime, err := parseSiriDateTime(aimed)
			if aimed == "" || err != nil {
				return nil, errSiriMany
			}
			departures := siriDeparturesAtEndpoints(journeys[0], originRef, destinationRef)
			if !anySiriScheduleWithinMinutes(departures, aimedTime, journeys[0].DepartureTimezone, 5) {
				return nil, errSiriNoTime
			}
		}
		return journeys[0], nil
	} else {
		var timeFilteredJourneys []*ctdf.Journey
		aimedDeparture := strings.TrimSpace(i.IdentifyingInformation["OriginAimedDepartureTime"])
		departure, err := parseSiriDateTime(aimedDeparture)
		if aimedDeparture == "" || err != nil {
			// A missing or malformed SIRI time is not midnight. Keep an ambiguous
			// candidate set unresolved so the caller can try location matching.
			return nil, errSiriMany
		}

		// Filter based on exact time
		for _, journey := range journeys {
			if anySiriScheduleMinute(siriDeparturesAtEndpoints(journey, originRef, destinationRef), departure, journey.DepartureTimezone) {
				timeFilteredJourneys = append(timeFilteredJourneys, journey)
			}
		}

		// If fail exact time then give a few minute on each side a try if at least one of the start/end stops match
		allowedMinuteOffset := 5
		if len(timeFilteredJourneys) == 0 {
			for _, journey := range journeys {
				// Skip check if none of the start/end stops match
				if journey.LegCount() == 0 || len(journey.Calls) == 0 {
					continue
				}

				departures := siriDeparturesAtEndpoints(journey, originRef, destinationRef)
				if len(departures) == 0 {
					continue
				}

				localAimed := departure
				if journey.DepartureTimezone != "" {
					if location, err := ScheduleLocation(journey.DepartureTimezone); err == nil {
						localAimed = localAimed.In(location)
					}
				}
				if anySiriScheduleWithinMinutes(departures, localAimed, journey.DepartureTimezone, allowedMinuteOffset) {
					timeFilteredJourneys = append(timeFilteredJourneys, journey)
				}
			}
		}

		if len(timeFilteredJourneys) == 0 {
			return nil, errSiriNoTime
		} else if len(timeFilteredJourneys) == 1 {
			return timeFilteredJourneys[0], nil
		} else if !includeAvailabilityCondition {
			return nil, errSiriMany
		}
		if isBODSDataset(i.SourceDataset) && identicalRegionalTrips(timeFilteredJourneys) {
			return timeFilteredJourneys[0], nil
		}
		// Try again ignoring calendar descriptions for active trips.
		journey, err := i.narrowJourneys(timeFilteredJourneys, false)
		if err != errSiriMany || !checkArrival {
			return journey, err
		}
		arrival, err := parseSiriDateTime(aimedArrival)
		if err != nil || !arrival.After(departure) {
			return nil, errSiriMany
		}
		day := SiriServiceDate(i.IdentifyingInformation["FramedVehicleJourneyDate"], i.CurrentTime)
		match := uniqueSiriArrival(timeFilteredJourneys, originRef, destinationRef, day, departure, arrival)
		if match == nil {
			return nil, ErrSiriArrivalAmbiguous
		}
		return match, nil
	}
}

// Resolve both clocks on the service date. A 00:10 and a 24:10 departure
// have the same wall clock and may even have the same journey duration.
func uniqueSiriArrival(journeys []*ctdf.Journey, origin, destination string, day, departure, arrival time.Time) *ctdf.Journey {
	departure = departure.Truncate(time.Minute)
	arrival = arrival.Truncate(time.Minute)
	var match *ctdf.Journey
	for _, journey := range journeys {
		loc, err := ScheduleLocation(journey.DepartureTimezone)
		if err != nil {
			return nil
		}
		serviceDate := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, loc)
		fromOrigin, matched, missingTime := false, false, false
		ctdf.VisitScheduledLegs(journey, serviceDate, func(from, to *ctdf.JourneyCall, dep, arr time.Time) bool {
			if from.Start {
				fromOrigin = false
			}
			if from.StopRef == origin {
				if dep.IsZero() {
					missingTime = true
					return false
				}
				if dep.Truncate(time.Minute).Equal(departure) {
					fromOrigin = true
				}
			}
			if fromOrigin && to.StopRef == destination {
				if arr.IsZero() {
					missingTime = true
					return false
				}
				if arr.Truncate(time.Minute).Equal(arrival) {
					matched = true
				}
			}
			return true
		})
		if missingTime || (matched && match != nil) {
			return nil
		}
		if matched {
			match = journey
		}
	}
	return match
}

func identicalRegionalTrips(journeys []*ctdf.Journey) bool {
	first := journeys[0]
	trip := first.OtherIdentifiers["GTFS-TripID"]
	if trip == "" || first.OperatorRef == "" || first.OtherIdentifiers["GTFS-RouteID"] == "" {
		return false
	}
	for _, j := range journeys[1:] {
		if j.OtherIdentifiers["GTFS-TripID"] != trip || !sameScheduledRun(first, j) {
			return false
		}
	}
	return true
}
