package routes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataaggregator"
	"github.com/travigo/travigo/pkg/dataaggregator/query"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/developerapi"
	"github.com/travigo/travigo/pkg/elastic_client"
	"github.com/travigo/travigo/pkg/stopservices"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const stopServicesRouteTimeout = 20 * time.Second
const stopMapResultLimit int64 = 2000

func StopsRouter(router fiber.Router) {
	developerapi.Get(router, "/", "stops.list", listStops)

	developerapi.Get(router, "/search", "stops.search", searchStops)

	developerapi.Get(router, "/:identifier/osm", "stops.osm", getStopOSM)
	developerapi.Get(router, "/:identifier/detailed", "stops.detailed", getStopDetailed)
	developerapi.Get(router, "/:identifier", "stops.get", getStop)
	developerapi.Get(router, "/:identifier/departures", "stops.departures", getStopDepartures)
	developerapi.Get(router, "/:identifier/arrivals", "stops.arrivals", getStopArrivals)
}

func listStops(c *fiber.Ctx) error {
	boundsQuery, err := getLocationQuery(c)

	point := c.Query("point")

	if err != nil {
		c.SendStatus(fiber.StatusBadRequest)
		return c.JSON(fiber.Map{
			"error": err.Error(),
		})
	}

	// TODO get these all working with the 1 field/index
	locationField := "location.coordinates"
	if point != "" {
		locationField = "location"
	}

	var stops []*ctdf.Stop

	stopsCollection := database.GetCollection("stops")

	bsonQuery := bson.M{locationField: boundsQuery}

	transportTypeFilter := c.Query("transport_type")
	if transportTypeFilter != "" {
		transportType := strings.Split(transportTypeFilter, ",")

		bsonQuery = bson.M{
			"$and": bson.A{
				bson.M{"transporttypes": bson.M{"$in": transportType}},
				bson.M{locationField: boundsQuery},
			},
		}
	}

	opts := options.Find().SetLimit(stopMapResultLimit).SetProjection(bson.D{
		bson.E{Key: "_id", Value: 0},
		bson.E{Key: "datasource", Value: 0},
		bson.E{Key: "creationdatetime", Value: 0},
		bson.E{Key: "modificationdatetime", Value: 0},
		bson.E{Key: "associations", Value: 0},
	})

	requestContext, cancel := context.WithTimeout(c.UserContext(), stopServicesRouteTimeout)
	defer cancel()
	cursor, err := stopsCollection.Find(requestContext, bsonQuery, opts)
	if err != nil {
		c.SendStatus(fiber.StatusBadRequest)
		return c.JSON(fiber.Map{
			"error": err.Error(),
		})
	}

	for cursor.Next(requestContext) {
		var stop *ctdf.Stop
		err := cursor.Decode(&stop)
		if err != nil {
			cursor.Close(requestContext)
			return c.Status(fiber.StatusBadGateway).JSON(fiber.Map{"error": "Failed to decode stops"})
		}

		stops = append(stops, stop)
	}
	if err := cursor.Err(); err != nil {
		cursor.Close(requestContext)
		return c.Status(fiber.StatusBadGateway).JSON(fiber.Map{"error": "Failed to read stops"})
	}
	if err := cursor.Close(requestContext); err != nil {
		return c.Status(fiber.StatusBadGateway).JSON(fiber.Map{"error": "Failed to finish reading stops"})
	}
	if err := attachStopServices(requestContext, stops); err != nil {
		return stopServicesLookupError(c, err)
	}
	for _, stop := range stops {
		if stop != nil {
			stop.OtherIdentifiers = nil
		}
	}

	reducedStops, err := marshalWithSheriffView(c, stops, []string{"basic"}, sheriffViews{
		"map": {"web-stop-map"},
	})
	if err != nil {
		return sheriffViewError(c, err)
	}

	c.JSON(reducedStops)
	return nil
}

func getStop(c *fiber.Ctx) error {
	identifier := c.Params("identifier")
	isLLM := strings.ToLower(c.Query("isllm"))

	var stop *ctdf.Stop
	stop, err := dataaggregator.Lookup[*ctdf.Stop](query.Stop{
		Identifier: identifier,
	})

	if err != nil {
		c.SendStatus(fiber.StatusNotFound)
		return c.JSON(fiber.Map{
			"error": err.Error(),
		})
	} else {
		if err := attachStopServices(c.UserContext(), []*ctdf.Stop{stop}); err != nil {
			return stopServicesLookupError(c, err)
		}

		reduceGroupsName := []string{"basic", "detailed"}
		if isLLM == "true" {
			reduceGroupsName = []string{"stop-llm"}
		}

		reducedStop, marshalErr := marshalWithSheriffView(c, stop, reduceGroupsName, sheriffViews{
			"summary": {"web-stop-summary"},
			"detail":  {"web-stop-detail"},
		})
		if marshalErr != nil {
			return sheriffViewError(c, marshalErr)
		}

		return c.JSON(reducedStop)
	}
}

func getStopOSM(c *fiber.Ctx) error {
	identifier := c.Params("identifier")
	forceRefresh := strings.ToLower(c.Query("force_refresh")) == "true"
	radiusMetres := 0

	if radiusMetresQuery := c.Query("radius_metres"); radiusMetresQuery != "" {
		var err error
		radiusMetres, err = strconv.Atoi(radiusMetresQuery)
		if err != nil {
			c.SendStatus(fiber.StatusBadRequest)
			return c.JSON(fiber.Map{
				"error": "Parameter radius_metres should be an integer",
			})
		}
		if radiusMetres < 0 || radiusMetres > query.MaximumOSMStopRadiusMetres {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
				"error": fmt.Sprintf("Parameter radius_metres should be between 0 and %d", query.MaximumOSMStopRadiusMetres),
			})
		}
	}

	stop, err := dataaggregator.Lookup[*ctdf.Stop](query.Stop{
		Identifier: identifier,
	})
	if err != nil {
		c.SendStatus(fiber.StatusNotFound)
		return c.JSON(fiber.Map{
			"error": err.Error(),
		})
	}

	osmStop, err := dataaggregator.Lookup[*ctdf.OSMStop](query.OSMStop{
		Stop:         stop,
		ForceRefresh: forceRefresh,
		RadiusMetres: radiusMetres,
	})
	if err != nil {
		c.SendStatus(fiber.StatusBadGateway)
		return c.JSON(fiber.Map{
			"error": err.Error(),
		})
	}

	reducedOSMStop, err := marshalWithSheriffView(c, osmStop, []string{"basic", "detailed", "internal"}, sheriffViews{
		"map": {"web-osm-map"},
	})
	if err != nil {
		return sheriffViewError(c, err)
	}

	return c.JSON(reducedOSMStop)
}

func getStopDetailed(c *fiber.Ctx) error {
	identifier := c.Params("identifier")

	var stop *ctdf.StopDetailed
	stop, err := dataaggregator.Lookup[*ctdf.StopDetailed](query.StopDetailed{
		PrimaryIdentifier: identifier,
	})

	if err != nil {
		c.SendStatus(fiber.StatusNotFound)
		return c.JSON(fiber.Map{
			"error": err.Error(),
		})
	}

	reducedStop, marshalErr := marshalWithSheriffView(c, stop, []string{"basic", "detailed"}, sheriffViews{
		"web": {"web-stop-detailed"},
	})
	if marshalErr != nil {
		return sheriffViewError(c, marshalErr)
	}

	return c.JSON(reducedStop)
}

func getStopDepartures(c *fiber.Ctx) error {
	return getStopBoard(c, ctdf.BoardTypeDeparture)
}

func getStopArrivals(c *fiber.Ctx) error {
	return getStopBoard(c, ctdf.BoardTypeArrival)
}

func getStopBoard(c *fiber.Ctx, boardType ctdf.BoardType) error {
	requestStart := time.Now()
	stopIdentifier := c.Params("identifier")
	countValue := "25"
	if c.Context().QueryArgs().Has("count") {
		countValue = c.Query("count")
	}
	count, err := strconv.Atoi(countValue)
	startDateTimeString := c.Query("datetime")
	isLLM := strings.ToLower(c.Query("isllm"))

	if err != nil || count < 1 || count > 100 {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Parameter count should be an integer between 1 and 100"})
	}
	if c.Context().QueryArgs().Has("pagination") || c.Context().QueryArgs().Has("cursor") {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Board pagination is not supported"})
	}
	var startDateTime time.Time
	if c.Context().QueryArgs().Has("datetime") {
		startDateTime, err = time.Parse(time.RFC3339, startDateTimeString)
		if err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Parameter datetime should be an RFC3339 datetime"})
		}
	}

	stopLookupStart := time.Now()
	var stop *ctdf.Stop
	stop, err = dataaggregator.Lookup[*ctdf.Stop](query.Stop{
		Identifier: stopIdentifier,
	})
	stopLookupDuration := time.Since(stopLookupStart)

	if err != nil {
		status := fiber.StatusBadGateway
		if errors.Is(err, mongo.ErrNoDocuments) {
			status = fiber.StatusNotFound
		}
		return c.Status(status).JSON(fiber.Map{"error": err.Error()})
	}

	if stop == nil {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Stop not found"})
	}
	stopTimezone, err := time.LoadLocation(stop.Timezone)
	if err != nil || stop.Timezone == "" {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Stop has an invalid timezone"})
	}
	if startDateTimeString == "" {
		startDateTime = time.Now()
	}
	startDateTime = startDateTime.In(stopTimezone)

	departureLookupStart := time.Now()
	var departureBoard []*ctdf.DepartureBoard
	departureBoard, err = dataaggregator.Lookup[[]*ctdf.DepartureBoard](query.DepartureBoard{
		Stop:          stop,
		Count:         count,
		StartDateTime: startDateTime,
		Type:          boardType,
	})
	departureLookupDuration := time.Since(departureLookupStart)
	if err != nil {
		log.Error().
			Err(err).
			Str("stop", stopIdentifier).
			Str("board_type", string(boardType)).
			Int("count", count).
			Time("start_datetime", startDateTime).
			Dur("board_lookup_duration", departureLookupDuration).
			Msg("Stop board lookup failed")
		return c.Status(fiber.StatusBadGateway).JSON(fiber.Map{"error": err.Error()})
	}
	if departureBoard == nil {
		departureBoard = []*ctdf.DepartureBoard{}
	}
	beforeSortCount := len(departureBoard)

	// Sort departures by DepartureBoard time
	sortStart := time.Now()
	sort.Slice(departureBoard, func(i, j int) bool {
		return departureBoard[i].Time.Before(departureBoard[j].Time)
	})
	sortDuration := time.Since(sortStart)

	// Once sorted cut off any records higher than our max count
	if len(departureBoard) > count {
		departureBoard = departureBoard[:count]
	}
	afterTruncateCount := len(departureBoard)

	destinationDisplayStart := time.Now()
	destinationFallbacks, destinationServiceOverridesApplied := resolveDepartureBoardDestinationDisplays(departureBoard)
	destinationDisplayDuration := time.Since(destinationDisplayStart)

	operatorHydrationStart := time.Now()
	hydrateDepartureBoardOperators(departureBoard)
	operatorHydrationDuration := time.Since(operatorHydrationStart)

	reduceGroupsName := []string{"basic"}
	if isLLM == "true" {
		reduceGroupsName = []string{"departures-llm"}
	}

	marshalStart := time.Now()
	departureBoardReduced, err := marshalWithSheriffView(c, departureBoard, reduceGroupsName, sheriffViews{
		"compact": {"web-board"},
	})
	marshalDuration := time.Since(marshalStart)

	if err != nil {
		return sheriffViewError(c, err)
	}

	log.Debug().
		Str("stop", stopIdentifier).
		Int("requested_count", count).
		Time("start_datetime", startDateTime).
		Bool("llm", isLLM == "true").
		Str("board_type", string(boardType)).
		Int("entries_before_sort", beforeSortCount).
		Int("entries_after_truncate", afterTruncateCount).
		Int("destination_fallbacks", destinationFallbacks).
		Int("destination_service_overrides_applied", destinationServiceOverridesApplied).
		Dur("stop_lookup_duration", stopLookupDuration).
		Dur("board_lookup_duration", departureLookupDuration).
		Dur("sort_duration", sortDuration).
		Dur("destination_display_duration", destinationDisplayDuration).
		Dur("operator_hydration_duration", operatorHydrationDuration).
		Dur("marshal_duration", marshalDuration).
		Dur("total_duration", time.Since(requestStart)).
		Msg("Stop board response stats")

	return c.JSON(departureBoardReduced)
}

func resolveDepartureBoardDestinationDisplays(departureBoard []*ctdf.DepartureBoard) (int, int) {
	// Resolve service-specific names only for entries included in the response.
	hydrateBoardServices(departureBoard)
	refs := map[string]struct{}{}
	for _, item := range departureBoard {
		if item == nil || item.Journey == nil {
			continue
		}
		if d := item.DisplayReference; d != nil {
			if d.Stop == nil && d.StopRef != "" {
				refs[d.StopRef] = struct{}{}
			}
		}
		if item.DestinationDisplay == "" && (item.DisplayReference == nil || !item.DisplayReference.Arrival) && len(item.Journey.Calls) > 0 {
			call := &item.Journey.Calls[len(item.Journey.Calls)-1]
			if call.Stop == nil && call.StopRef != "" {
				refs[call.StopRef] = struct{}{}
			}
		}
	}
	stops := loadStopsByReferences(refs, bson.M{"_id": 0, "primaryidentifier": 1, "otheridentifiers": 1, "primaryname": 1, "platforms.primaryidentifier": 1})
	fallbacks, overrides := 0, 0
	for _, item := range departureBoard {
		if item == nil || item.Journey == nil {
			continue
		}
		names := map[string]string(nil)
		if item.Journey.Service != nil {
			names = item.Journey.Service.StopNameOverrides
		}
		if d := item.DisplayReference; d != nil {
			stop := d.Stop
			if stop == nil {
				stop = stops[d.StopRef]
			}
			if stop != nil {
				display, applied := resolveStopDisplayName(stop, names)
				if display != "" {
					item.DestinationDisplay = display
					if applied {
						overrides++
					}
					continue
				}
			}
			if d.Arrival {
				item.DestinationDisplay = d.StopRef
				continue
			}
		}
		// If a shortened terminal cannot resolve, preserve the prior fallback,
		// including the ordinary terminal lookup when the scheduled display is empty.
		if item.DestinationDisplay != "" {
			continue
		}
		fallbacks++
		var stop *ctdf.Stop
		if len(item.Journey.Calls) > 0 {
			call := &item.Journey.Calls[len(item.Journey.Calls)-1]
			stop = call.Stop
			if stop == nil {
				stop = stops[call.StopRef]
			}
		}
		display, applied := resolveStopDisplayName(stop, names)
		item.DestinationDisplay = display
		if applied {
			overrides++
		}

	}
	return fallbacks, overrides
}

func resolveStopDisplayName(stop *ctdf.Stop, stopNameOverrides map[string]string) (string, bool) {
	if stop == nil {
		return "See Vehicle", false
	}

	for _, stopID := range stop.GetAllStopIDs() {
		if stopNameOverrides[stopID] != "" {
			return stopNameOverrides[stopID], stopNameOverrides[stopID] != stop.PrimaryName
		}
	}

	return stop.PrimaryName, false
}

func hydrateDepartureBoardOperators(departureBoard []*ctdf.DepartureBoard) {
	operatorRefs := map[string]struct{}{}
	for _, item := range departureBoard {
		if item != nil && item.Journey != nil && item.Journey.Operator == nil && item.Journey.OperatorRef != "" {
			operatorRefs[item.Journey.OperatorRef] = struct{}{}
		}
	}

	operatorsByID := loadOperatorsByReferences(operatorRefs)
	for _, item := range departureBoard {
		if item != nil && item.Journey != nil && item.Journey.Operator == nil {
			item.Journey.Operator = operatorsByID[item.Journey.OperatorRef]
		}
	}
}

func loadOperatorsByReferences(refs map[string]struct{}) map[string]*ctdf.Operator {
	identifiers := departureBoardReferenceIdentifiers(refs)
	operatorsByID := make(map[string]*ctdf.Operator, len(identifiers))
	for _, id := range identifiers {
		operatorsByID[id] = nil
	}
	if len(identifiers) == 0 {
		return operatorsByID
	}

	cursor, err := database.GetCollection("operators").Find(context.Background(), bson.M{
		"$or": bson.A{
			bson.M{"primaryidentifier": bson.M{"$in": identifiers}},
			bson.M{"otheridentifiers": bson.M{"$in": identifiers}},
		},
	})
	if err != nil {
		log.Error().Err(err).Int("references", len(identifiers)).Msg("Failed to batch load departure board operators")
		return operatorsByID
	}
	defer cursor.Close(context.Background())

	for cursor.Next(context.Background()) {
		var operator ctdf.Operator
		if err := cursor.Decode(&operator); err != nil {
			log.Error().Err(err).Msg("Failed to decode departure board operator")
			continue
		}

		operatorsByID[operator.PrimaryIdentifier] = &operator
		for _, identifier := range operator.OtherIdentifiers {
			operatorsByID[identifier] = &operator
		}
	}

	return operatorsByID
}

func loadServicesByReferences(refs map[string]struct{}) map[string]*ctdf.Service {
	return loadServicesByReferencesWithProjection(refs, bson.M{"_id": 0, "primaryidentifier": 1, "otheridentifiers": 1, "servicename": 1, "operatorref": 1, "brandcolour": 1, "secondarybrandcolour": 1, "brandicon": 1, "branddisplaymode": 1, "transporttype": 1, "stopnameoverrides": 1})
}
func loadServicesByReferencesWithProjection(refs map[string]struct{}, projection bson.M) map[string]*ctdf.Service {
	identifiers := departureBoardReferenceIdentifiers(refs)
	servicesByID := make(map[string]*ctdf.Service, len(identifiers))
	for _, id := range identifiers {
		servicesByID[id] = nil
	}
	opts := options.Find()
	if projection != nil {
		opts.SetProjection(projection)
	}
	if len(identifiers) == 0 {
		return servicesByID
	}

	cursor, err := database.GetCollection("services").Find(context.Background(), bson.M{
		"$or": bson.A{
			bson.M{"primaryidentifier": bson.M{"$in": identifiers}},
			bson.M{"otheridentifiers": bson.M{"$in": identifiers}},
		},
	}, opts)
	if err != nil {
		log.Error().Err(err).Int("references", len(identifiers)).Msg("Failed to batch load departure board services")
		return servicesByID
	}
	defer cursor.Close(context.Background())

	for cursor.Next(context.Background()) {
		var service ctdf.Service
		if err := cursor.Decode(&service); err != nil {
			log.Error().Err(err).Msg("Failed to decode departure board service")
			continue
		}

		servicesByID[service.PrimaryIdentifier] = &service
		for _, identifier := range service.OtherIdentifiers {
			servicesByID[identifier] = &service
		}
	}

	return servicesByID
}

func departureBoardReferenceIdentifiers(refs map[string]struct{}) []string {
	identifiers := make([]string, 0, len(refs))
	for identifier := range refs {
		identifiers = append(identifiers, identifier)
	}
	return identifiers
}

func searchStops(c *fiber.Ctx) error {
	searchTerm := c.Query("name")
	transportTypes := stopSearchTransportTypes(c)
	isLLM := strings.ToLower(c.Query("isllm"))

	if searchTerm == "" {
		c.SendStatus(fiber.StatusBadRequest)
		return c.JSON(fiber.Map{
			"error": "Missing `name` query parameter",
		})
	}

	if elastic_client.Client == nil {
		c.SendStatus(fiber.StatusServiceUnavailable)
		return c.JSON(fiber.Map{
			"error": "Search is currently unavailable",
		})
	}

	queryFilters := []interface{}{
		map[string]interface{}{
			"bool": map[string]interface{}{
				"should": []interface{}{
					map[string]interface{}{
						"match_phrase_prefix": map[string]interface{}{
							"PrimaryName.search_as_you_type": searchTerm,
						},
					},
					map[string]interface{}{
						"match_phrase_prefix": map[string]interface{}{
							"OtherIdentifiers.search_as_you_type": searchTerm,
						},
					},
				},
			},
		},
	}

	if len(transportTypes) > 0 {
		queryFilters = append(queryFilters, map[string]interface{}{
			"terms": map[string]interface{}{
				"TransportTypes.keyword": transportTypes,
			},
		})
	}

	var queryBytes bytes.Buffer
	searchQuery := map[string]interface{}{
		"query": map[string]interface{}{
			"bool": map[string]interface{}{
				"filter": queryFilters,
			},
		},
		"collapse": map[string]interface{}{
			"field": "PrimaryIdentifier.keyword",
		},
	}

	json.NewEncoder(&queryBytes).Encode(searchQuery)
	res, err := elastic_client.Client.Search(
		elastic_client.Client.Search.WithContext(context.Background()),
		elastic_client.Client.Search.WithIndex("travigo-stops,travigo-stops-*"),
		elastic_client.Client.Search.WithBody(&queryBytes),
		elastic_client.Client.Search.WithPretty(),
		elastic_client.Client.Search.WithSize(10),
	)

	if err != nil {
		log.Error().Err(err).Msg("Failed to query index")
		return nil
	}

	// Performance Review [Set D] [PR008] [P2] (indexing): Close the response body and check HTTP,
	// read and decode errors before treating this as search results. hits.total.value
	// is numeric, but the struct below declares string and ignores the decode error;
	// ES failures and partial decodes can consequently look like successful empties.
	// Use a request deadline and omit pretty formatting on this hot JSON path.
	responseBytes, _ := io.ReadAll(res.Body)

	var responseStruct struct {
		Took     int  `json:"took"`
		TimedOut bool `json:"timed_out"`
		Hits     struct {
			MaxScore float64 `json:"max_score"`
			Total    struct {
				Value    string `json:"value"`
				Relation string `json:"relation"`
			} `json:"total"`
			Hits []struct {
				Index  string    `json:"_index"`
				Source ctdf.Stop `json:"_source"`
			} `json:"hits"`
		} `json:"hits"`
	}
	json.Unmarshal(responseBytes, &responseStruct)

	stops := []*ctdf.Stop{}
	for _, hit := range responseStruct.Hits.Hits {
		stops = append(stops, &hit.Source)
	}
	if err := attachSearchStopServices(c.UserContext(), stops); err != nil {
		return stopServicesLookupError(c, err)
	}

	reduceGroupName := "search"
	if isLLM == "true" {
		reduceGroupName = "search-llm"
	}

	stopsReduced, err := marshalWithSheriffView(c, stops, []string{reduceGroupName}, sheriffViews{
		"web": {"web-stop-search"},
	})
	if err != nil {
		return sheriffViewError(c, err)
	}

	return c.JSON(fiber.Map{
		"stops": stopsReduced,
	})
}

func stopSearchTransportTypes(c *fiber.Ctx) []string {
	values := make([][]byte, 0)
	values = append(values, c.Context().QueryArgs().PeekMulti("transporttype")...)
	values = append(values, c.Context().QueryArgs().PeekMulti("transport_type")...)

	transportTypes := make([]string, 0, len(values))
	seen := map[string]struct{}{}
	for _, value := range values {
		for _, transportType := range strings.Split(string(value), ",") {
			transportType = strings.TrimSpace(transportType)
			if transportType == "" {
				continue
			}
			if _, exists := seen[transportType]; exists {
				continue
			}

			seen[transportType] = struct{}{}
			transportTypes = append(transportTypes, transportType)
		}
	}

	return transportTypes
}

func attachStopServices(ctx context.Context, stops []*ctdf.Stop) error {
	if len(stops) == 0 {
		return nil
	}
	servicesByStop, err := lookupStopServicesOrEmpty(ctx, stops)
	if err != nil {
		return err
	}
	for _, stop := range stops {
		if stop == nil {
			continue
		}
		services := servicesByStop[stop.PrimaryIdentifier]
		if services == nil {
			services = []*ctdf.Service{}
		}
		stop.Services = services
	}
	return nil
}

func attachSearchStopServices(ctx context.Context, searchHits []*ctdf.Stop) error {
	if len(searchHits) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, stopServicesRouteTimeout)
	defer cancel()

	primaryIDs := make([]string, 0, len(searchHits))
	seenPrimaryIDs := make(map[string]struct{}, len(searchHits))
	for _, stop := range searchHits {
		if stop == nil || stop.PrimaryIdentifier == "" {
			continue
		}
		if _, exists := seenPrimaryIDs[stop.PrimaryIdentifier]; exists {
			continue
		}
		seenPrimaryIDs[stop.PrimaryIdentifier] = struct{}{}
		primaryIDs = append(primaryIDs, stop.PrimaryIdentifier)
	}
	if len(primaryIDs) == 0 {
		return nil
	}

	projection := bson.D{
		{Key: "_id", Value: 0},
		{Key: "primaryidentifier", Value: 1},
		{Key: "otheridentifiers", Value: 1},
		{Key: "platforms.primaryidentifier", Value: 1},
	}
	cursor, err := database.GetCollection("stops").Find(ctx, bson.M{
		"$or": bson.A{
			bson.M{"primaryidentifier": bson.M{"$in": primaryIDs}},
			bson.M{"otheridentifiers": bson.M{"$in": primaryIDs}},
			bson.M{"platforms.primaryidentifier": bson.M{"$in": primaryIDs}},
		},
	}, options.Find().SetProjection(projection))
	if err != nil {
		return fmt.Errorf("load current search stops for service hydration: %w", err)
	}
	currentStopsByReference := make(map[string]*ctdf.Stop, len(primaryIDs))
	for cursor.Next(ctx) {
		var stop ctdf.Stop
		if err := cursor.Decode(&stop); err != nil {
			cursor.Close(ctx)
			return fmt.Errorf("decode current search stop for service hydration: %w", err)
		}
		for _, stopID := range stop.GetAllStopIDs() {
			if stopID == stop.PrimaryIdentifier || currentStopsByReference[stopID] == nil {
				currentStopsByReference[stopID] = &stop
			}
		}
	}
	if err := cursor.Err(); err != nil {
		cursor.Close(ctx)
		return fmt.Errorf("iterate current search stops for service hydration: %w", err)
	}
	if err := cursor.Close(ctx); err != nil {
		return fmt.Errorf("close current search stops cursor: %w", err)
	}

	currentStopsToResolve := make([]*ctdf.Stop, 0, len(primaryIDs))
	seenCurrentStops := make(map[string]struct{}, len(primaryIDs))
	for _, primaryID := range primaryIDs {
		if stop := currentStopsByReference[primaryID]; stop != nil {
			if _, exists := seenCurrentStops[stop.PrimaryIdentifier]; exists {
				continue
			}
			seenCurrentStops[stop.PrimaryIdentifier] = struct{}{}
			currentStopsToResolve = append(currentStopsToResolve, stop)
		}
	}
	servicesByStop, err := lookupStopServicesOrEmpty(ctx, currentStopsToResolve)
	if err != nil {
		return err
	}
	for _, hit := range searchHits {
		if hit == nil {
			continue
		}
		currentStop := currentStopsByReference[hit.PrimaryIdentifier]
		if currentStop == nil {
			hit.Services = []*ctdf.Service{}
			continue
		}
		services := servicesByStop[currentStop.PrimaryIdentifier]
		if services == nil {
			services = []*ctdf.Service{}
		}
		hit.Services = services
	}
	return nil
}

func stopServicesLookupError(c *fiber.Ctx, err error) error {
	status := fiber.StatusBadGateway
	if errors.Is(err, stopservices.ErrUnbuilt) {
		status = fiber.StatusServiceUnavailable
	}
	return c.Status(status).JSON(fiber.Map{"error": err.Error()})
}
