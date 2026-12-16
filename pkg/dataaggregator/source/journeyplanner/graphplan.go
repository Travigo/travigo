package journeyplanner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataaggregator/query"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/departuregraph"
	"github.com/travigo/travigo/pkg/realtime/realtimestore"
	"go.mongodb.org/mongo-driver/bson"
)

const (
	maximumPlannerCandidates            = 20 // Also the graph service's request limit.
	minimumPlannerRecoveryCandidates    = 8
	maximumRealtimePlanRecoveryAttempts = 3
)

func coordinateOriginStop(location *ctdf.Location) *ctdf.Stop {
	stop := &ctdf.Stop{PrimaryIdentifier: "coordinate-origin", PrimaryName: "Selected location", Active: true}
	if location == nil || len(location.Coordinates) != 2 {
		return stop
	}
	stop.PrimaryIdentifier = fmt.Sprintf("coordinate-origin:%.6f,%.6f", location.Coordinates[0], location.Coordinates[1])
	stop.Location = &ctdf.Location{Type: "Point", Coordinates: append([]float64(nil), location.Coordinates...)}
	return stop
}

func coordinateDestinationStop(location *ctdf.Location) *ctdf.Stop {
	stop := coordinateOriginStop(location)
	stop.PrimaryIdentifier = "coordinate-destination"
	stop.PrimaryName = "Selected destination"
	if location != nil && len(location.Coordinates) == 2 {
		stop.PrimaryIdentifier = fmt.Sprintf("coordinate-destination:%.6f,%.6f", location.Coordinates[0], location.Coordinates[1])
	}
	return stop
}

// JourneyPlanQuery is intentionally a thin service boundary. The journey graph
// owns topology and route calculation; web-api only hydrates the compact
// journey references required by the public CTDF response.
func (s Source) JourneyPlanQuery(q query.JourneyPlan) (*ctdf.JourneyPlanResults, error) {
	if s.JourneyGraph == nil {
		return nil, fmt.Errorf("journey graph service is not configured")
	}
	if (q.DestinationStop == nil) == (q.DestinationLocation == nil) {
		return nil, fmt.Errorf("journey plan requires exactly one destination stop or location")
	}
	if (q.OriginStop == nil) == (q.OriginLocation == nil) {
		return nil, fmt.Errorf("journey plan requires exactly one origin stop or location")
	}

	requestedCount := q.Count
	if requestedCount <= 0 {
		requestedCount = 5
	}
	requestedCount = min(requestedCount, maximumPlannerCandidates)
	ctx := q.Context
	if ctx == nil {
		ctx = context.Background()
	}
	searchTimeout := q.MaxSearchDuration + 10*time.Second
	if searchTimeout <= 10*time.Second {
		searchTimeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, searchTimeout)
	defer cancel()
	q.Context = ctx
	result, err := s.planCandidates(q, requestedCount, requestedCount, 0, nil)
	if err != nil {
		return nil, err
	}
	if q.IncludeFares {
		addFareQuotes(ctx, result.JourneyPlans, q.FareRider, q.FareMedia, q.FareAge, q.FareCards)
	}
	return result, nil
}

// Healthy searches keep the requested count. Only widen the graph search if
// validation removes candidates. Retain candidate identities across passes,
// but revalidate all of them on each pass so an invalid live leg can't survive
// just because it was valid during the previous pass.
func (s Source) planCandidates(q query.JourneyPlan, requestedCount, candidateCount, attempt int, previous []departuregraph.Plan) (*ctdf.JourneyPlanResults, error) {
	ctx := q.Context
	request := departuregraph.PlanRequest{
		StartDateTime:             q.StartDateTime,
		Count:                     candidateCount,
		EarliestArrival:           q.EarliestArrival,
		MaxChanges:                q.MaxChanges,
		MaxJourneyDurationSeconds: int(q.MaxJourneyDuration / time.Second),
		MaxTransferDistanceMetres: q.MaxTransferDistanceMetres,
		OriginLocationStopCount:   q.OriginLocationStopCount,
		MaxExpandedLabels:         q.MaxExpandedLabels,
		MaxSearchDurationMillis:   int(q.MaxSearchDuration / time.Millisecond),
		ExcludedJourneyRefs:       append([]string(nil), q.ExcludedJourneyRefs...),
	}
	if q.DestinationStop != nil {
		request.DestinationRefs = q.DestinationStop.GetAllStopIDs()
	} else if q.DestinationLocation != nil && len(q.DestinationLocation.Coordinates) == 2 {
		request.DestinationLocation = &departuregraph.PlanLocation{
			Longitude: q.DestinationLocation.Coordinates[0],
			Latitude:  q.DestinationLocation.Coordinates[1],
		}
	}
	if q.OriginStop != nil {
		request.OriginRefs = q.OriginStop.GetAllStopIDs()
	} else if q.OriginLocation != nil && len(q.OriginLocation.Coordinates) == 2 {
		request.OriginLocation = &departuregraph.PlanLocation{
			Longitude: q.OriginLocation.Coordinates[0],
			Latitude:  q.OriginLocation.Coordinates[1],
		}
	}
	var graphResult departuregraph.PlanResponse
	var err error
	if !q.ArrivalByDateTime.IsZero() {
		request.StartDateTime = q.ArrivalByDateTime.Add(-q.MaxJourneyDuration)
		if q.MaxJourneyDuration <= 0 {
			request.StartDateTime = q.ArrivalByDateTime.Add(-12 * time.Hour)
		}
		arrivalPlan, arrivalErr := s.planArrivingBy(ctx, request, q.ArrivalByDateTime)
		if arrivalErr != nil {
			return nil, arrivalErr
		}
		request = arrivalPlan.Request
		graphResult = arrivalPlan.Response
	} else {
		graphResult, err = s.JourneyGraph.Plan(ctx, request)
	}
	if err != nil {
		return nil, err
	}
	graphResult.Plans = mergePlanCandidates(previous, graphResult.Plans)
	journeys, err := hydrateGraphJourneys(ctx, graphResult)
	if err != nil {
		return nil, err
	}
	identifiers := graphJourneyIdentifiers(graphResult)
	staleReferences := len(journeys) != len(identifiers)
	datedRealtime := graphDatedRealtime(ctx, graphResult, request.StartDateTime, realtimestore.FindBoardRealtimeForJourneyIDsOn)
	cancelledJourneyIDs, err := graphCancelledJourneys(ctx, graphResult, request.StartDateTime, time.Now())
	if err != nil {
		return nil, err
	}
	origin := q.OriginStop
	if origin == nil {
		origin = coordinateOriginStop(q.OriginLocation)
	}
	destination := q.DestinationStop
	if destination == nil {
		destination = coordinateDestinationStop(q.DestinationLocation)
	}
	result := &ctdf.JourneyPlanResults{
		JourneyPlans:          make([]ctdf.JourneyPlan, 0, len(graphResult.Plans)),
		OriginStop:            *origin,
		DestinationStop:       *destination,
		SearchTruncated:       graphResult.SearchTruncated,
		SearchTruncatedReason: graphResult.SearchTruncatedReason,
		ExpandedLabels:        graphResult.ExpandedLabels,
		SearchDurationMillis:  graphResult.SearchDurationMillis,
		FirstPlanMillis:       graphResult.FirstPlanMillis,
	}
	invalidCandidates := false
	for _, graphPlan := range graphResult.Plans {
		plan := ctdf.JourneyPlan{
			RouteItems:  make([]ctdf.JourneyPlanRouteItem, 0, len(graphPlan.Legs)),
			StartTime:   graphPlan.StartTime,
			ArrivalTime: graphPlan.ArrivalTime,
			Duration:    graphPlan.ArrivalTime.Sub(graphPlan.StartTime),
		}
		valid := true
		var previousArrival time.Time
		previousWasJourney := false
		for _, leg := range graphPlan.Legs {
			item := ctdf.JourneyPlanRouteItem{
				Type:                        leg.Type,
				JourneyOriginStopIndex:      leg.JourneyOriginStopIndex,
				JourneyDestinationStopIndex: leg.JourneyDestinationStopIndex,
				TransferType:                leg.TransferType,
				OriginStopRef:               leg.OriginStopRef,
				DestinationStopRef:          leg.DestinationStopRef,
				StartTime:                   leg.StartTime,
				ArrivalTime:                 leg.ArrivalTime,
				DistanceMetres:              leg.DistanceMetres,
				WalkDurationSeconds:         leg.WalkDurationSeconds,
				MinChangeDurationSeconds:    leg.MinChangeDurationSeconds,
				TotalDurationSeconds:        leg.TotalDurationSeconds,
			}
			if leg.JourneyRef != "" {
				serviceDate := graphLegServiceDate(leg, request.StartDateTime)
				item.ServiceDate = serviceDate
				item.Journey = graphJourneyWithDatedRealtime(journeys[leg.JourneyRef], serviceDate, datedRealtime[serviceDate][leg.JourneyRef])
				item.JourneyType = ctdf.DepartureBoardRecordTypeScheduled
				if item.Journey == nil {
					valid = false
					break
				}
				if item.Journey.RealtimeJourney != nil && (item.Journey.RealtimeJourney.Cancelled || item.Journey.RealtimeJourney.SuppressesBoardAt(graphServiceDate(serviceDate, item.StartTime.Location()))) {
					valid = false
					break
				}
				if _, cancelled := cancelledJourneyIDs[serviceDate][leg.JourneyRef]; cancelled {
					valid = false
					break
				}
				item.ScheduledStartTime = item.StartTime
				item.ScheduledArrivalTime = item.ArrivalTime
				if !applyRealtimeLegTimes(&item, leg.JourneyOriginStopIndex, leg.JourneyDestinationStopIndex) {
					valid = false
					break
				}
				readyAt := previousArrival
				if previousWasJourney {
					// A walking transfer already accounts for its entire duration.
					// Old graph responses omit this field during a rolling deploy.
					minimum := departuregraph.DefaultSameStopChangeSeconds
					if leg.SameStopChangeSeconds != nil {
						minimum = *leg.SameStopChangeSeconds
					}
					readyAt = readyAt.Add(time.Duration(minimum) * time.Second)
				}
				if !readyAt.IsZero() && item.StartTime.Before(readyAt) {
					valid = false
					break
				}
			} else if !previousArrival.IsZero() {
				item.StartTime = previousArrival
				item.ArrivalTime = item.StartTime.Add(time.Duration(item.TotalDurationSeconds) * time.Second)
			}
			plan.RouteItems = append(plan.RouteItems, item)
			previousArrival = item.ArrivalTime
			previousWasJourney = leg.JourneyRef != ""
		}
		if valid {
			if len(plan.RouteItems) > 0 {
				plan.StartTime = plan.RouteItems[0].StartTime
				plan.ArrivalTime = plan.RouteItems[len(plan.RouteItems)-1].ArrivalTime
				plan.Duration = plan.ArrivalTime.Sub(plan.StartTime)
			}
			if !q.ArrivalByDateTime.IsZero() && plan.ArrivalTime.After(q.ArrivalByDateTime) {
				invalidCandidates = true
				continue
			}
			result.JourneyPlans = append(result.JourneyPlans, plan)
		} else {
			invalidCandidates = true
		}
	}
	sort.Slice(result.JourneyPlans, func(i, j int) bool {
		if result.JourneyPlans[i].ArrivalTime.Equal(result.JourneyPlans[j].ArrivalTime) {
			return result.JourneyPlans[i].StartTime.Before(result.JourneyPlans[j].StartTime)
		}
		return result.JourneyPlans[i].ArrivalTime.Before(result.JourneyPlans[j].ArrivalTime)
	})
	if len(result.JourneyPlans) >= requestedCount {
		result.JourneyPlans = result.JourneyPlans[:requestedCount]
		return result, nil
	}
	if staleReferences {
		result.SearchTruncated = true
		result.SearchTruncatedReason = "stale_graph_references"
	} else if invalidCandidates {
		result.SearchTruncated = true
		result.SearchTruncatedReason = "post_hydration_filter"
	}
	nextCount := min(maximumPlannerCandidates, max(minimumPlannerRecoveryCandidates, candidateCount*2))
	if invalidCandidates && nextCount > candidateCount && attempt < maximumRealtimePlanRecoveryAttempts && ctx.Err() == nil {
		// A rejected itinerary does not prove that its journeys are unboardable.
		// In particular, don't blacklist an onward train missed by one feeder.
		recovered, recoveryErr := s.planCandidates(q, requestedCount, nextCount, attempt+1, graphResult.Plans)
		if recoveryErr == nil {
			return recovered, nil
		}
		if len(result.JourneyPlans) == 0 && ctx.Err() == nil &&
			!errors.Is(recoveryErr, context.Canceled) && !errors.Is(recoveryErr, context.DeadlineExceeded) {
			return nil, recoveryErr
		}
	}
	if len(result.JourneyPlans) == 0 && staleReferences && len(journeys) == 0 && len(graphResult.Plans) > 0 {
		return nil, fmt.Errorf("%w: every candidate plan references timetable journeys which no longer exist", departuregraph.ErrServiceUnavailable)
	}
	return result, nil
}

func mergePlanCandidates(previous, latest []departuregraph.Plan) []departuregraph.Plan {
	if len(previous) == 0 {
		return latest
	}
	combined := make([]departuregraph.Plan, 0, len(previous)+len(latest))
	seen := make(map[string]struct{}, cap(combined))
	for _, batch := range [][]departuregraph.Plan{latest, previous} {
		for _, plan := range batch {
			// The static graph payload is a small value-only struct. Dates, call
			// indexes and walking legs matter, not just the list of journey IDs.
			encoded, _ := json.Marshal(plan)
			key := string(encoded)
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			combined = append(combined, plan)
		}
	}
	return combined
}

// planArrivingBy finds the latest usable departure by repeatedly asking the
// forward-only graph for its earliest arrival. Earliest arrival is monotonic
// as the permitted start time moves later, which lets this remain a small
// logarithmic number of normal graph searches without restoring the large
// reverse timetable index the graph intentionally no longer retains.
func (s Source) planArrivingBy(ctx context.Context, request departuregraph.PlanRequest, arrivalBy time.Time) (arrivalPlanResult, error) {
	if s.JourneyGraph == nil {
		return arrivalPlanResult{}, fmt.Errorf("journey graph service is not configured")
	}
	request.EarliestArrival = true
	start := request.StartDateTime
	if start.After(arrivalBy) {
		return arrivalPlanResult{Request: request}, nil
	}
	latest := start.Add(-time.Minute)
	low, high := start, arrivalBy
	for low.Before(high) {
		midpoint := low.Add(high.Sub(low) / 2).Truncate(time.Minute)
		if midpoint.Before(low) {
			midpoint = low
		}
		probe := request
		probe.StartDateTime = midpoint
		probe.Count = 1
		response, err := s.JourneyGraph.Plan(ctx, probe)
		if err != nil {
			return arrivalPlanResult{}, err
		}
		if len(response.Plans) > 0 && !response.Plans[0].ArrivalTime.After(arrivalBy) {
			latest = midpoint
			low = midpoint.Add(time.Minute)
			continue
		}
		high = midpoint.Add(-time.Minute)
	}
	if !low.After(arrivalBy) {
		probe := request
		probe.StartDateTime = low
		probe.Count = 1
		response, err := s.JourneyGraph.Plan(ctx, probe)
		if err != nil {
			return arrivalPlanResult{}, err
		}
		if len(response.Plans) > 0 && !response.Plans[0].ArrivalTime.After(arrivalBy) {
			latest = low
		}
	}
	if latest.Before(start) {
		return arrivalPlanResult{Request: request}, nil
	}
	request.StartDateTime = latest
	response, err := s.JourneyGraph.Plan(ctx, request)
	if err != nil {
		return arrivalPlanResult{}, err
	}
	response.Plans = filterPlansArrivingBy(response.Plans, arrivalBy)
	return arrivalPlanResult{Request: request, Response: response}, nil
}

type arrivalPlanResult struct {
	Request  departuregraph.PlanRequest
	Response departuregraph.PlanResponse
}

func filterPlansArrivingBy(plans []departuregraph.Plan, arrivalBy time.Time) []departuregraph.Plan {
	filtered := make([]departuregraph.Plan, 0, len(plans))
	for _, plan := range plans {
		if !plan.ArrivalTime.After(arrivalBy) {
			filtered = append(filtered, plan)
		}
	}
	return filtered
}

func graphJourneyIdentifiers(result departuregraph.PlanResponse) []string {
	identifiers := make([]string, 0)
	seen := map[string]bool{}
	for _, plan := range result.Plans {
		for _, leg := range plan.Legs {
			if leg.JourneyRef != "" && !seen[leg.JourneyRef] {
				seen[leg.JourneyRef] = true
				identifiers = append(identifiers, leg.JourneyRef)
			}
		}
	}
	return identifiers
}

func hydrateGraphJourneys(ctx context.Context, result departuregraph.PlanResponse) (map[string]*ctdf.Journey, error) {
	identifiers := graphJourneyIdentifiers(result)
	journeys := make(map[string]*ctdf.Journey, len(identifiers))
	if len(identifiers) == 0 {
		return journeys, nil
	}
	cursor, err := database.GetCollection(database.JourneysCollectionName).Find(ctx, bson.M{
		"primaryidentifier": bson.M{"$in": identifiers},
	})
	if err != nil {
		return nil, err
	}
	for cursor.Next(ctx) {
		var journey ctdf.Journey
		if err := cursor.Decode(&journey); err != nil {
			return nil, err
		}
		if err := journey.ValidatePath(); err != nil {
			return nil, fmt.Errorf("decode planner journey path %q: %w", journey.PrimaryIdentifier, err)
		}
		journeys[journey.PrimaryIdentifier] = &journey
	}
	if err := cursor.Err(); err != nil {
		_ = cursor.Close(ctx)
		return nil, err
	}
	_ = cursor.Close(ctx)
	currentIDs := make([]string, 0, len(identifiers))
	for _, identifier := range identifiers {
		if !realtimestore.UsesDatedSkyssRealtime(identifier) {
			currentIDs = append(currentIDs, identifier)
		}
	}
	realtime, err := realtimestore.FindCurrentForJourneyIDs(ctx, currentIDs)
	if err == nil {
		for identifier, realtimeJourney := range realtime {
			if journeys[identifier] != nil {
				journeys[identifier].RealtimeJourney = realtimeJourney
			}
		}
	}
	return journeys, nil
}

func graphLegServiceDate(leg departuregraph.PlanLeg, fallback time.Time) string {
	if _, err := time.Parse(ctdf.YearMonthDayFormat, leg.ServiceDate); err == nil {
		return leg.ServiceDate
	}
	// A rolling deployment may still have an older graph service without
	// dated legs. Preserve its request-date lookup until it is upgraded.
	return fallback.Format(ctdf.YearMonthDayFormat)
}

func graphServiceDate(value string, location *time.Location) time.Time {
	date, _ := time.ParseInLocation(ctdf.YearMonthDayFormat, value, location)
	return date
}

func graphCancelledJourneys(ctx context.Context, result departuregraph.PlanResponse, fallback, now time.Time) (map[string]map[string]struct{}, error) {
	requested := make(map[string]map[string]struct{})
	for _, plan := range result.Plans {
		for _, leg := range plan.Legs {
			if leg.JourneyRef == "" {
				continue
			}
			date := graphLegServiceDate(leg, fallback)
			if requested[date] == nil {
				requested[date] = make(map[string]struct{})
			}
			requested[date][leg.JourneyRef] = struct{}{}
		}
	}
	cancelled := make(map[string]map[string]struct{}, len(requested))
	for date, ids := range requested {
		journeyIDs := make([]string, 0, len(ids))
		for id := range ids {
			journeyIDs = append(journeyIDs, id)
		}
		matches, err := ctdf.ActiveJourneyCancellationAlertIDs(ctx, journeyIDs, graphServiceDate(date, time.UTC), now)
		if err != nil {
			return nil, err
		}
		cancelled[date] = matches
	}
	return cancelled, nil
}

// Scope the extra dated lookup to candidates from Skyss so unrelated planner
// searches keep their normal current-realtime lookup and Redis request budget.
func graphDatedRealtime(ctx context.Context, result departuregraph.PlanResponse, fallback time.Time,
	lookup func(context.Context, []string, time.Time) (map[string]*ctdf.RealtimeJourney, error),
) map[string]map[string]*ctdf.RealtimeJourney {
	var requested map[string]map[string]struct{}
	for _, plan := range result.Plans {
		for _, leg := range plan.Legs {
			if !realtimestore.UsesDatedSkyssRealtime(leg.JourneyRef) {
				continue
			}
			date := graphLegServiceDate(leg, fallback)
			if requested == nil {
				requested = make(map[string]map[string]struct{})
			}
			if requested[date] == nil {
				requested[date] = make(map[string]struct{})
			}
			requested[date][leg.JourneyRef] = struct{}{}
		}
	}
	if len(requested) == 0 {
		return nil
	}
	resultByDate := make(map[string]map[string]*ctdf.RealtimeJourney, len(requested))
	for date, refs := range requested {
		ids := make([]string, 0, len(refs))
		for id := range refs {
			ids = append(ids, id)
		}
		live, err := lookup(ctx, ids, graphServiceDate(date, time.UTC))
		if err == nil {
			resultByDate[date] = live
		}
	}
	return resultByDate
}

func graphJourneyWithDatedRealtime(journey *ctdf.Journey, serviceDate string, live *ctdf.RealtimeJourney) *ctdf.Journey {
	if journey == nil || !realtimestore.UsesDatedSkyssRealtime(journey.PrimaryIdentifier) {
		return graphJourneyOnServiceDate(journey, serviceDate)
	}
	// A retained cancellation must apply to the specific operating date;
	// a reused timetable ID and the latest mapped realtime are not sufficient.
	dated := *journey
	dated.RealtimeJourney = nil
	if live != nil && !live.JourneyRunDate.IsZero() && live.JourneyRunDate.Format(ctdf.YearMonthDayFormat) == serviceDate {
		dated.RealtimeJourney = live
	}
	return &dated
}

func graphJourneyOnServiceDate(journey *ctdf.Journey, serviceDate string) *ctdf.Journey {
	if journey == nil || journey.RealtimeJourney == nil {
		return journey
	}
	live := journey.RealtimeJourney
	if !live.JourneyRunDate.IsZero() && live.JourneyRunDate.Format(ctdf.YearMonthDayFormat) == serviceDate {
		return journey
	}
	// A timetable ID can appear on more than one service date in a single
	// search. Never mutate the shared timetable journey for another leg.
	scheduled := *journey
	scheduled.RealtimeJourney = nil
	return &scheduled
}

func applyRealtimeLegTimes(item *ctdf.JourneyPlanRouteItem, boardingIndex, destinationIndex int) bool {
	if item == nil || item.Journey == nil || item.Journey.RealtimeJourney == nil {
		return true
	}
	journey := item.Journey
	location := item.StartTime.Location()
	if journey.DepartureTimezone != "" {
		if operatingLocation, err := time.LoadLocation(journey.DepartureTimezone); err == nil {
			location = operatingLocation
		}
	}
	serviceDate := graphServiceDate(item.ServiceDate, location)
	boardingOrigin, _ := journey.LegEndpoints(boardingIndex)
	_, destinationCall := journey.LegEndpoints(destinationIndex - 1)
	if destinationIndex <= boardingIndex ||
		boardingOrigin == nil || destinationCall == nil || boardingOrigin.StopRef != item.OriginStopRef || destinationCall.StopRef != item.DestinationStopRef {
		boardingIndex, destinationIndex = graphLegStopIndexes(journey, item)
	}
	if boardingIndex < 0 || destinationIndex < 0 {
		return false
	}
	// The graph indexes the imported path. Darwin indexes predictions
	// against its amended path, where an inserted call shifts later stops.
	if live := journey.RealtimeJourney.Journey; live != nil && live.LegCount() > 0 {
		boardingIndex = remapGraphStopOccurrence(journey, live, boardingIndex, item.OriginStopRef, false)
		destinationIndex = remapGraphStopOccurrence(journey, live, destinationIndex, item.DestinationStopRef, true)
		if boardingIndex < 0 || destinationIndex <= boardingIndex {
			return false
		}
	}
	if stop := journey.RealtimeJourney.RealtimeStop(item.OriginStopRef, boardingIndex); stop != nil {
		if stop.IsDepartureCancelled() {
			return false
		}
		if !stop.DepartureTime.IsZero() {
			item.StartTime = realtimeTimeOnOccurrence(item.StartTime.In(location), stop.DepartureTime, serviceDate)
		}
	}
	if stop := journey.RealtimeJourney.RealtimeStop(item.DestinationStopRef, destinationIndex); stop != nil {
		if stop.IsArrivalCancelled() {
			return false
		}
		if !stop.ArrivalTime.IsZero() {
			item.ArrivalTime = realtimeTimeOnOccurrence(item.ArrivalTime.In(location), stop.ArrivalTime, serviceDate)
		}
	}
	return !item.ArrivalTime.Before(item.StartTime)
}

// Match the same visit on both call sequences when a train calls at a station
// twice. At a gap, arrival and departure sides share an occurrence index but
// refer to different calls.
func remapGraphStopOccurrence(scheduled, live *ctdf.Journey, index int, ref string, arrivalSide bool) int {
	scheduledRefs := graphStopRefs(scheduled, arrivalSide)
	liveRefs := graphStopRefs(live, arrivalSide)
	if index < 0 || index >= len(scheduledRefs) {
		return -1
	}
	occurrence := 0
	for _, stopRef := range scheduledRefs[:index] {
		if stopRef == ref {
			occurrence++
		}
	}
	for index, stopRef := range liveRefs {
		if stopRef == ref {
			if occurrence == 0 {
				return index
			}
			occurrence--
		}
	}
	return -1
}

func graphStopRefs(journey *ctdf.Journey, arrivalSide bool) []string {
	if journey == nil {
		return nil
	}
	refs := make([]string, 0, len(journey.Calls))
	if arrivalSide {
		if len(journey.Calls) == 0 {
			return refs
		}
		refs = append(refs, journey.Calls[0].StopRef)
		for _, destination := range journey.LegCalls() {
			refs = append(refs, destination.StopRef)
		}
		return refs
	}
	for _, call := range journey.StopCalls() {
		refs = append(refs, call.StopRef)
	}
	return refs
}

func graphLegStopIndexes(journey *ctdf.Journey, item *ctdf.JourneyPlanRouteItem) (int, int) {
	boardingIndex := -1
	destinationIndex := -1
	index := 0
	for origin, destination := range journey.LegCalls() {
		if boardingIndex < 0 && origin.StopRef == item.OriginStopRef {
			boardingIndex = index
		}
		if boardingIndex >= 0 && destination.StopRef == item.DestinationStopRef {
			destinationIndex = index + 1
			break
		}
		index++
	}
	return boardingIndex, destinationIndex
}

func realtimeTimeOnOccurrence(scheduled, realtime, serviceDate time.Time) time.Time {
	if realtime.IsZero() {
		return scheduled
	}
	if realtime.Year() > 1 {
		return realtime
	}
	encodedStart := time.Date(realtime.Year(), time.January, 1, 0, 0, 0, 0, realtime.Location())
	dayOffset := int(realtime.Sub(encodedStart) / (24 * time.Hour))
	onDate := func(date time.Time) time.Time {
		return time.Date(date.Year(), date.Month(), date.Day(), realtime.Hour(), realtime.Minute(), realtime.Second(), realtime.Nanosecond(), scheduled.Location())
	}
	if dayOffset != 0 && !serviceDate.IsZero() {
		// A feed clock such as 24:30 already identifies the day following
		// the service date. Adding it to the call's civil date would add
		// that day twice when the call is scheduled after midnight.
		return onDate(serviceDate.AddDate(0, 0, dayOffset))
	}
	// A bare HH:MM clock is a wall time. Use the nearest day to the
	// scheduled occurrence to cover delays crossing midnight.
	candidate := onDate(scheduled)
	for _, offset := range []int{-1, 1} {
		adjacent := onDate(scheduled.AddDate(0, 0, offset))
		if absPlanTime(adjacent.Sub(scheduled)) < absPlanTime(candidate.Sub(scheduled)) {
			candidate = adjacent
		}
	}
	return candidate
}

func absPlanTime(value time.Duration) time.Duration {
	if value < 0 {
		return -value
	}
	return value
}
