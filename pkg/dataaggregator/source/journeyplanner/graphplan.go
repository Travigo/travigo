package journeyplanner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataaggregator/query"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/departuregraph"
	"github.com/travigo/travigo/pkg/realtime/nationalrail/railutils"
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
	if !q.ReturnDateTime.IsZero() || !q.ReturnArrivalBy.IsZero() {
		return s.roundTrip(q)
	}
	return s.planDirection(q)
}

func (s Source) planDirection(q query.JourneyPlan) (*ctdf.JourneyPlanResults, error) {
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
	if q.MaxSearchDuration <= 0 {
		q.MaxSearchDuration = 10 * time.Second
	}
	q.MaxSearchDuration = min(q.MaxSearchDuration, 30*time.Second)
	if q.MaxExpandedLabels <= 0 {
		q.MaxExpandedLabels = 200000
	}
	q.MaxExpandedLabels = min(q.MaxExpandedLabels, 500000)
	ctx, cancel := context.WithTimeout(ctx, q.MaxSearchDuration+10*time.Second)
	defer cancel()
	q.Context = ctx
	search := planSearch{deadline: time.Now().Add(q.MaxSearchDuration), schedules: make(map[string]*ctdf.Journey)}
	result, err := s.planCandidates(q, requestedCount, requestedCount, 0, nil, &search)
	if err != nil {
		return nil, err
	}
	if q.IncludeFares {
		addFareQuotes(ctx, result.JourneyPlans, q.FareRider, q.FareMedia, q.FareAge, q.FareCards)
	}
	return result, nil
}

// Only immutable schedules are reused. Each pass gets fresh realtime and alerts.
type planSearch struct {
	deadline          time.Time
	schedules         map[string]*ctdf.Journey
	excluded          []departuregraph.DatedJourneyRef
	excludedBoardings []departuregraph.AmendedBoarding
}

// Healthy searches keep the requested count. Only widen the graph search if
// validation removes candidates. Retain candidate identities across passes,
// but revalidate all of them on each pass so an invalid live leg can't survive
// just because it was valid during the previous pass.
func (s Source) planCandidates(q query.JourneyPlan, requestedCount, candidateCount, attempt int, previous []departuregraph.Plan, search *planSearch) (*ctdf.JourneyPlanResults, error) {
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
		MaxSearchDurationMillis:   int(max(1, time.Until(search.deadline).Milliseconds())),
		ExcludedRuns:              search.excluded,
		ExcludedBoardings:         search.excludedBoardings,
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
	graphCtx, stop := context.WithDeadline(ctx, search.deadline)
	var graphResult departuregraph.PlanResponse
	var err error
	if !q.ArrivalByDateTime.IsZero() {
		request.StartDateTime = q.ArrivalByDateTime.Add(-q.MaxJourneyDuration)
		if q.MaxJourneyDuration <= 0 {
			request.StartDateTime = q.ArrivalByDateTime.Add(-12 * time.Hour)
		}
		arrivalPlan, arrivalErr := s.planArrivingBy(graphCtx, request, q.ArrivalByDateTime)
		stop()
		if arrivalErr != nil {
			return nil, arrivalErr
		}
		request = arrivalPlan.Request
		graphResult = arrivalPlan.Response
	} else {
		graphResult, err = s.JourneyGraph.Plan(graphCtx, request)
		if err != nil && errors.Is(graphCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			err = nil
			graphResult.SearchTruncated = true
			graphResult.SearchTruncatedReason = "time_budget"
		}
		stop()
	}
	if err != nil {
		return nil, err
	}
	graphResult.Plans = mergePlanCandidates(previous, graphResult.Plans)
	identifiers := graphJourneyIdentifiers(graphResult)
	journeys, err := hydrateGraphJourneys(ctx, identifiers, search.schedules)
	if err != nil {
		return nil, err
	}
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
	previousExclusions := len(search.excluded) + len(search.excludedBoardings)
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
				AmendedPath:                 leg.AmendmentRef != "",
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
				item.ServiceDate, _ = ctdf.ParseServiceDate(serviceDate)
				item.Journey = graphLegJourney(journeys, leg, serviceDate, datedRealtime[serviceDate][leg.JourneyRef])
				item.JourneyType = ctdf.DepartureBoardRecordTypeScheduled
				if item.Journey == nil {
					valid = false
					break
				}
				_, cancelled := cancelledJourneyIDs[serviceDate][leg.JourneyRef]
				if live := item.Journey.RealtimeJourney; live != nil {
					cancelled = cancelled || live.Cancelled || live.SuppressesBoardAt(graphServiceDate(serviceDate, item.StartTime.Location()))
				}
				if cancelled {
					// A cancelled run may otherwise dominate every later feeder at
					// the interchange. Keep other service dates and missed connections.
					run := departuregraph.DatedJourneyRef{JourneyRef: leg.JourneyRef, ServiceDate: serviceDate}
					if !slices.Contains(search.excluded, run) {
						search.excluded = append(search.excluded, run)
					}
					valid = false
					break
				}
				item.ScheduledStartTime = item.StartTime
				item.ScheduledArrivalTime = item.ArrivalTime
				if !applyRealtimeLegTimes(&item, leg.JourneyOriginStopIndex, leg.JourneyDestinationStopIndex) {
					if item.AmendedPath {
						search.excludeCancelledBoardings(item.Journey, leg)
					}
					valid = false
					break
				}
				readyAt := previousArrival
				if readyAt.IsZero() && q.ArrivalByDateTime.IsZero() {
					readyAt = q.StartDateTime
				}
				if previousWasJourney {
					// A walking transfer already accounts for its entire duration.
					// Old graph responses omit this field during a rolling deploy.
					minimum := departuregraph.DefaultSameStopChangeSeconds
					if leg.SameStopChangeSeconds != nil {
						minimum = *leg.SameStopChangeSeconds
					}
					item.ChangeSeconds = int(minimum)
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
		if !q.ArrivalByDateTime.IsZero() && !result.JourneyPlans[i].StartTime.Equal(result.JourneyPlans[j].StartTime) {
			return result.JourneyPlans[i].StartTime.After(result.JourneyPlans[j].StartTime)
		}
		if result.JourneyPlans[i].ArrivalTime.Equal(result.JourneyPlans[j].ArrivalTime) {
			return result.JourneyPlans[i].StartTime.Before(result.JourneyPlans[j].StartTime)
		}
		return result.JourneyPlans[i].ArrivalTime.Before(result.JourneyPlans[j].ArrivalTime)
	})
	if len(result.JourneyPlans) >= requestedCount {
		result.JourneyPlans = result.JourneyPlans[:requestedCount]
		return result, nil
	}
	if graphResult.SearchTruncated {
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
	canImprove := nextCount > candidateCount || len(search.excluded)+len(search.excludedBoardings) > previousExclusions
	if invalidCandidates && canImprove && attempt < maximumRealtimePlanRecoveryAttempts && ctx.Err() == nil {
		q.MaxExpandedLabels -= graphResult.ExpandedLabels
		if q.MaxExpandedLabels <= 0 {
			result.SearchTruncatedReason = "expanded_label_budget"
			return result, nil
		}
		if time.Until(search.deadline) < time.Millisecond {
			result.SearchTruncatedReason = "time_budget"
			return result, nil
		}
		recovered, recoveryErr := s.planCandidates(q, requestedCount, nextCount, attempt+1, graphResult.Plans, search)
		if recoveryErr == nil {
			recovered.ExpandedLabels += result.ExpandedLabels
			recovered.SearchDurationMillis += result.SearchDurationMillis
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

// A loop can visit the same platform again. Skip cancelled occurrences
// before the next graph search selects the earliest boarding for this run.
func (s *planSearch) excludeCancelledBoardings(j *ctdf.Journey, leg departuregraph.PlanLeg) {
	live := j.RealtimeJourney
	if live == nil {
		return
	}
	for index, call := range j.StopCalls() {
		if call.StopRef != leg.OriginStopRef {
			continue
		}
		occurrence := index
		if live.Journey != nil && live.Journey.LegCount() > 0 {
			occurrence = remapGraphStopOccurrence(j, live.Journey, index, call.StopRef, false)
		}
		if occurrence < 0 {
			continue
		}
		if stop := live.RealtimeStop(call.StopRef, occurrence); stop != nil && stop.IsDepartureCancelled() {
			boarding := departuregraph.AmendedBoarding{AmendmentRef: leg.AmendmentRef, Index: index}
			if !slices.Contains(s.excludedBoardings, boarding) {
				s.excludedBoardings = append(s.excludedBoardings, boarding)
			}
		}
	}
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
	// Search for the latest window containing the requested number of
	// viable departures. Keep successful probes so a sparse timetable or
	// a later truncated search cannot erase an earlier match.
	low, high := start.Truncate(time.Second), arrivalBy.Truncate(time.Second)
	var result departuregraph.PlanResponse
	want := max(1, request.Count)
	// The graph budget belongs to the whole arrival search, not each probe.
	deadline := time.Now().Add(time.Duration(request.MaxSearchDurationMillis) * time.Millisecond)
	for !low.After(high) {
		// Include the exact lower bound even for deadlines between minutes.
		midpoint := low.Add(high.Sub(low) / time.Second / 2 * time.Second)
		probe := request
		probe.StartDateTime = midpoint
		if request.MaxExpandedLabels > 0 {
			probe.MaxExpandedLabels -= result.ExpandedLabels
			if probe.MaxExpandedLabels <= 0 {
				result.SearchTruncated, result.SearchTruncatedReason = true, "expanded_label_budget"
				break
			}
		}
		if request.MaxSearchDurationMillis > 0 {
			remaining := time.Until(deadline).Milliseconds()
			if remaining <= 0 {
				result.SearchTruncated, result.SearchTruncatedReason = true, "time_budget"
				break
			}
			probe.MaxSearchDurationMillis = int(remaining)
		}
		// No useful path can extend beyond the arrival deadline.
		probe.MaxJourneyDurationSeconds = max(1, int(arrivalBy.Sub(midpoint)/time.Second))
		response, err := s.JourneyGraph.Plan(ctx, probe)
		if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			result.SearchTruncated, result.SearchTruncatedReason = true, "time_budget"
			break
		}
		if err != nil {
			return arrivalPlanResult{}, err
		}
		result.ExpandedLabels += response.ExpandedLabels
		result.SearchDurationMillis += response.SearchDurationMillis
		if response.SearchTruncated {
			result.SearchTruncated = true
			result.SearchTruncatedReason = response.SearchTruncatedReason
		}
		viable := filterPlansArrivingBy(response.Plans, arrivalBy)
		if len(viable) > 0 && len(result.Plans) == 0 {
			result.FirstPlanMillis = result.SearchDurationMillis - response.SearchDurationMillis + response.FirstPlanMillis
		}
		result.Plans = mergePlanCandidates(result.Plans, viable)
		if response.SearchTruncated {
			break
		}
		if len(viable) >= want {
			// The same candidates remain usable up to the earliest start.
			earliest := viable[0].StartTime
			for _, plan := range viable[1:] {
				if plan.StartTime.Before(earliest) {
					earliest = plan.StartTime
				}
			}
			low = midpoint.Add(time.Second)
			if !earliest.Before(low) {
				low = earliest.Truncate(time.Second).Add(time.Second)
			}
		} else {
			high = midpoint.Add(-time.Second)
		}
	}
	sort.SliceStable(result.Plans, func(i, j int) bool {
		return result.Plans[i].StartTime.After(result.Plans[j].StartTime)
	})
	if len(result.Plans) > want {
		result.Plans = result.Plans[:want]
	}
	return arrivalPlanResult{Request: request, Response: result}, nil
}

type arrivalPlanResult struct {
	Request  departuregraph.PlanRequest
	Response departuregraph.PlanResponse
}

func filterPlansArrivingBy(plans []departuregraph.Plan, arrivalBy time.Time) []departuregraph.Plan {
	filtered := make([]departuregraph.Plan, 0, len(plans))
	for _, plan := range plans {
		if !plan.ArrivalTime.After(arrivalBy) {
			// A walk-only itinerary has no departure to anchor it. End it
			// at the deadline so each probe produces the same candidate.
			first := 0
			for first < len(plan.Legs) && plan.Legs[first].JourneyRef == "" {
				first++
			}
			if first > 0 {
				end := arrivalBy
				if first == len(plan.Legs) {
					plan.ArrivalTime = end
				} else {
					end = plan.Legs[first].StartTime
				}
				for j := first - 1; j >= 0; j-- {
					walk := &plan.Legs[j]
					walk.ArrivalTime = end
					end = end.Add(-time.Duration(walk.TotalDurationSeconds) * time.Second)
					walk.StartTime = end
				}
				plan.StartTime = end
			}
			filtered = append(filtered, plan)
		}
	}
	return filtered
}

func graphLegJourney(journeys map[string]*ctdf.Journey, leg departuregraph.PlanLeg, date string, live *ctdf.RealtimeJourney) *ctdf.Journey {
	base := graphJourneyWithDatedRealtime(journeys[leg.JourneyRef], date, live)
	if base == nil || leg.AmendmentRef == "" {
		return base
	}
	amended := journeys[leg.AmendmentRef]
	if amended == nil || !amended.Expiry.After(time.Now()) {
		return nil
	}
	// The run can change again between graph refresh and schedule hydration.
	from, _ := amended.LegEndpoints(leg.JourneyOriginStopIndex)
	_, to := amended.LegEndpoints(leg.JourneyDestinationStopIndex - 1)
	if from == nil || to == nil || from.StopRef != leg.OriginStopRef || to.StopRef != leg.DestinationStopRef {
		return nil
	}
	serviceDate, err := ctdf.ParseServiceDate(date)
	location := base.ScheduleLocation(leg.StartTime.Location())
	if err != nil || !serviceDate.Resolve(from.Departure, location, base.ClockConvention()).Equal(leg.StartTime) ||
		!serviceDate.Resolve(to.Arrival, location, base.ClockConvention()).Equal(leg.ArrivalTime) {
		return nil
	}
	copy := *base
	copy.ApplyRouteAmendment(amended)
	return &copy
}

func graphJourneyIdentifiers(result departuregraph.PlanResponse) []string {
	identifiers := make([]string, 0)
	seen := map[string]bool{}
	for _, plan := range result.Plans {
		for _, leg := range plan.Legs {
			if leg.AmendmentRef != "" && !seen[leg.AmendmentRef] {
				seen[leg.AmendmentRef] = true
				identifiers = append(identifiers, leg.AmendmentRef)
			}
			if leg.JourneyRef != "" && !seen[leg.JourneyRef] {
				seen[leg.JourneyRef] = true
				identifiers = append(identifiers, leg.JourneyRef)
			}
		}
	}
	return identifiers
}

func loadSchedules(ctx context.Context, identifiers []string) (map[string]*ctdf.Journey, error) {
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
	defer cursor.Close(ctx)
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
		return nil, err
	}
	return journeys, nil
}

func hydrateGraphJourneys(ctx context.Context, identifiers []string, schedules map[string]*ctdf.Journey) (map[string]*ctdf.Journey, error) {
	journeys := make(map[string]*ctdf.Journey, len(identifiers))
	var missing []string
	for _, id := range identifiers {
		if cached := schedules[id]; cached != nil {
			journeys[id] = cached
		} else {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		loaded, err := loadSchedules(ctx, missing)
		if err != nil {
			return nil, err
		}
		for id, j := range loaded {
			journeys[id] = j
			// Darwin updates the same dated document in place.
			if j.DataSource == nil || j.DataSource.DatasetID != railutils.DarwinAmendmentDataset {
				schedules[id] = j
			}
		}
	}
	if len(identifiers) == 0 {
		return journeys, nil
	}
	currentIDs := make([]string, 0, len(identifiers))
	for _, identifier := range identifiers {
		journey := journeys[identifier]
		if journey == nil || (journey.DataSource != nil && journey.DataSource.DatasetID == railutils.DarwinAmendmentDataset) {
			continue
		}
		if !realtimestore.UsesDatedSkyssRealtime(identifier) {
			currentIDs = append(currentIDs, identifier)
		}
	}
	realtime, err := realtimestore.FindCurrentForJourneyIDs(ctx, currentIDs)
	if err == nil {
		for identifier, realtimeJourney := range realtime {
			if journeys[identifier] != nil {
				dated := *journeys[identifier]
				dated.RealtimeJourney = realtimeJourney
				journeys[identifier] = &dated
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
	date, _ := ctdf.ParseServiceDate(value)
	return date.Midnight(location)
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
	if live != nil && !live.JourneyRunDate.IsZero() && live.JourneyRunDate.String() == serviceDate {
		dated.RealtimeJourney = live
	}
	return &dated
}

func graphJourneyOnServiceDate(journey *ctdf.Journey, serviceDate string) *ctdf.Journey {
	if journey == nil || journey.RealtimeJourney == nil {
		return journey
	}
	live := journey.RealtimeJourney
	if !live.JourneyRunDate.IsZero() && live.JourneyRunDate.String() == serviceDate {
		return journey
	}
	// A timetable ID can appear on more than one service date in a single
	// search. Never mutate the shared timetable journey for another leg.
	scheduled := *journey
	scheduled.RealtimeJourney = nil
	return &scheduled
}

func applyRealtimeLegTimes(item *ctdf.JourneyPlanRouteItem, boardingIndex, destinationIndex int) bool {
	return updateRealtimeCalls(item, boardingIndex, destinationIndex) && (item == nil || !item.ArrivalTime.Before(item.StartTime))
}

// Keep withdrawn calls distinct from incomplete, inconsistent time updates.
func updateRealtimeCalls(item *ctdf.JourneyPlanRouteItem, boardingIndex, destinationIndex int) bool {
	if item == nil || item.Journey == nil || item.Journey.RealtimeJourney == nil {
		return true
	}
	journey := item.Journey
	location := journey.ScheduleLocation(item.StartTime.Location())
	boardingOrigin, _ := journey.LegEndpoints(boardingIndex)
	_, destinationCall := journey.LegEndpoints(destinationIndex - 1)
	if destinationIndex <= boardingIndex ||
		boardingOrigin == nil || destinationCall == nil || boardingOrigin.StopRef != item.OriginStopRef || destinationCall.StopRef != item.DestinationStopRef {
		boardingIndex, destinationIndex = graphLegStopIndexes(journey, item)
	}
	if boardingIndex < 0 || destinationIndex < 0 {
		return false
	}
	// Older graph responses index the imported path. Darwin indexes predictions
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
			item.StartTime = item.ServiceDate.RealtimeTime(item.StartTime.In(location), stop.DepartureTime)
		}
	}
	if stop := journey.RealtimeJourney.RealtimeStop(item.DestinationStopRef, destinationIndex); stop != nil {
		if stop.IsArrivalCancelled() {
			return false
		}
		if !stop.ArrivalTime.IsZero() {
			item.ArrivalTime = item.ServiceDate.RealtimeTime(item.ArrivalTime.In(location), stop.ArrivalTime)
		}
	}
	return true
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
