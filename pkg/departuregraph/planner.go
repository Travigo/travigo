package departuregraph

import (
	"container/heap"
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
)

const (
	defaultPlanCount             = 5
	maxPlanCount                 = 20
	defaultPlanMaxChanges        = 3
	maxPlanMaxChanges            = 10
	defaultPlanDuration          = 12 * time.Hour
	maxPlanDuration              = 24 * time.Hour
	defaultPlanTransferDistance  = 1000
	maxPlanTransferDistance      = 5000
	defaultPlanOriginStops       = 12
	maxPlanOriginStops           = 64
	defaultPlanExpandedLabels    = 200000
	maxPlanExpandedLabels        = 500000
	defaultPlanSearchDuration    = 10 * time.Second
	maxPlanSearchDuration        = 30 * time.Second
	defaultPlanLabelsPerState    = 1
	planVehicleLegPenalty        = 12 * time.Minute
	planWalkSpeedMetresPerSecond = 1.3
	planMaximumNetworkSpeed      = 100.0
)

// DefaultSameStopChangeSeconds allows two minutes to alight and board another
// service at the same graph stop when there is no explicit connection timing.
// It is not added to walking or station transfers, which carry their own time.
const DefaultSameStopChangeSeconds = 120

var ErrGraphNotReady = errors.New("journey graph is not ready for the requested service day")

type PlanLocation struct {
	Longitude float64 `json:"longitude"`
	Latitude  float64 `json:"latitude"`
}

type DatedJourneyRef struct {
	JourneyRef  string `json:"journeyRef"`
	ServiceDate string `json:"serviceDate"`
}

// AmendmentRef includes the service date. Index identifies a single visit.
type AmendedBoarding struct {
	AmendmentRef string `json:"amendmentRef"`
	Index        int    `json:"index"`
}

type PlanRequest struct {
	ExcludedBoardings         []AmendedBoarding `json:"excludedBoardings,omitempty"`
	ExcludedRuns              []DatedJourneyRef `json:"excludedRuns,omitempty"`
	OriginRefs                []string          `json:"originRefs,omitempty"`
	OriginLocation            *PlanLocation     `json:"originLocation,omitempty"`
	DestinationRefs           []string          `json:"destinationRefs,omitempty"`
	DestinationLocation       *PlanLocation     `json:"destinationLocation,omitempty"`
	ExcludedJourneyRefs       []string          `json:"excludedJourneyRefs,omitempty"`
	StartDateTime             time.Time         `json:"startDateTime"`
	Count                     int               `json:"count,omitempty"`
	EarliestArrival           bool              `json:"earliestArrival,omitempty"`
	MaxChanges                int               `json:"maxChanges,omitempty"`
	MaxJourneyDurationSeconds int               `json:"maxJourneyDurationSeconds,omitempty"`
	MaxTransferDistanceMetres int               `json:"maxTransferDistanceMetres,omitempty"`
	OriginLocationStopCount   int               `json:"originLocationStopCount,omitempty"`
	MaxExpandedLabels         int               `json:"maxExpandedLabels,omitempty"`
	MaxSearchDurationMillis   int               `json:"maxSearchDurationMillis,omitempty"`
}

type PlanResponse struct {
	Plans                 []Plan `json:"plans"`
	SearchTruncated       bool   `json:"searchTruncated,omitempty"`
	SearchTruncatedReason string `json:"searchTruncatedReason,omitempty"`
	ExpandedLabels        int    `json:"expandedLabels,omitempty"`
	SearchDurationMillis  int64  `json:"searchDurationMillis,omitempty"`
	FirstPlanMillis       int64  `json:"firstPlanMillis,omitempty"`
}

type Plan struct {
	Legs        []PlanLeg `json:"legs"`
	StartTime   time.Time `json:"startTime"`
	ArrivalTime time.Time `json:"arrivalTime"`
}

type PlanLeg struct {
	// When adjacent vehicle legs share a graph stop, this is their required gap.
	// A non-nil zero encodes an explicit timed or stay-on-board connection.
	SameStopChangeSeconds       *int                          `json:"sameStopChangeSeconds,omitempty"`
	Type                        ctdf.JourneyPlanRouteItemType `json:"type"`
	ServiceDate                 string                        `json:"serviceDate,omitempty"`
	JourneyRef                  string                        `json:"journeyRef,omitempty"`
	AmendmentRef                string                        `json:"amendmentRef,omitempty"`
	JourneyOriginStopIndex      int                           `json:"journeyOriginStopIndex,omitempty"`
	JourneyDestinationStopIndex int                           `json:"journeyDestinationStopIndex,omitempty"`
	TransferType                ctdf.StopTransferType         `json:"transferType,omitempty"`
	OriginStopRef               string                        `json:"originStopRef"`
	DestinationStopRef          string                        `json:"destinationStopRef"`
	StartTime                   time.Time                     `json:"startTime"`
	ArrivalTime                 time.Time                     `json:"arrivalTime"`
	DistanceMetres              int                           `json:"distanceMetres,omitempty"`
	WalkDurationSeconds         int                           `json:"walkDurationSeconds,omitempty"`
	MinChangeDurationSeconds    int                           `json:"minChangeDurationSeconds,omitempty"`
	TotalDurationSeconds        int                           `json:"totalDurationSeconds,omitempty"`
}

type planConfig struct {
	count               int
	maxLabelsPerState   int
	maxVehicleLegs      int
	maxDuration         time.Duration
	maxTransferDistance int
	originStops         int
	maxExpandedLabels   int
	maxSearchDuration   time.Duration
}

const (
	routeNodeJourney uint8 = iota
	routeNodeTransfer
	routeNodeAccessWalk
)

type compactRouteNode struct {
	parent         int32
	depth          uint16
	kind           uint8
	transferType   uint8
	journey        journeyID
	serviceDay     dayKey
	originStop     uint32
	destStop       uint32
	originPathIdx  uint16
	destPathIdx    uint16
	transferIdx    uint32
	distance       uint32
	walkSeconds    uint32 // Also used for a same-stop change minimum on a journey node.
	sameStopChange bool
	startOffset    time.Duration
	arrivalOffset  time.Duration
	signature      uint64
}

type planArrival struct {
	offset    time.Duration
	signature uint64
}

type planBest struct {
	single map[planState]planArrival
	multi  map[planState][]planArrival
}

func newPlanBest() *planBest {
	return &planBest{
		single: make(map[planState]planArrival, 1024),
	}
}

type planLabel struct {
	stop              uint32
	arrivalOffset     time.Duration
	vehicleLegs       int
	walked            bool
	lastJourney       journeyID
	hasLastJourney    bool
	lastLegWasJourney bool
	requiredRoute     stringID
	requiredTrip      stringID
	routeIdx          int32
	signature         uint64
	index             int
}

type planQueue struct {
	amendments          planAmendments
	labels              []*planLabel
	data                *graphData
	baseTime            time.Time
	originRef           string
	destinations        []PlanLocation
	heuristicSeconds    []uint32
	corridor            []uint8
	destinationStops    map[uint32]bool
	destinationPatterns []uint64
	excludedJourneys    map[string]bool
	excludedRuns        map[dayKey]map[string]bool
	excludedBoardings   map[AmendedBoarding]bool
	routeNodes          []compactRouteNode
	journeyScratch      map[journeyDayKey]departureEntry
	clockLocations      map[stringID]*time.Location
	maxVehicleLegs      int
	maxLabelsPerState   int
	destinationLabels   int
	earliestArrival     bool
	hasEgress           bool
}

func (q planQueue) Len() int { return len(q.labels) }
func (q planQueue) Less(i, j int) bool {
	iPriority := q.priority(q.labels[i])
	jPriority := q.priority(q.labels[j])
	if iPriority == jPriority {
		return q.labels[i].arrivalOffset < q.labels[j].arrivalOffset
	}
	return iPriority < jPriority
}
func (q planQueue) Swap(i, j int) {
	q.labels[i], q.labels[j] = q.labels[j], q.labels[i]
	q.labels[i].index = i
	q.labels[j].index = j
}
func (q *planQueue) Push(value any) {
	label := value.(*planLabel)
	label.index = len(q.labels)
	q.labels = append(q.labels, label)
}
func (q *planQueue) Pop() any {
	old := q.labels
	label := old[len(old)-1]
	old[len(old)-1] = nil
	q.labels = old[:len(old)-1]
	return label
}

func (q *planQueue) priority(label *planLabel) time.Duration {
	priority := label.arrivalOffset
	if q.earliestArrival {
		return priority
	}
	if label.vehicleLegs > 1 {
		priority += time.Duration(label.vehicleLegs-1) * planVehicleLegPenalty
	}
	if q == nil || q.data == nil || int(label.stop) >= len(q.heuristicSeconds) || len(q.destinations) == 0 {
		return priority
	}
	encodedSeconds := q.heuristicSeconds[label.stop]
	if encodedSeconds == 0 {
		stop := q.data.Stops[label.stop]
		seconds := uint32(0)
		if stop.HasLocation {
			minimumDistance := math.MaxFloat64
			for _, destination := range q.destinations {
				distance := distanceMetres(float64(stop.Longitude), float64(stop.Latitude), destination.Longitude, destination.Latitude)
				if distance < minimumDistance {
					minimumDistance = distance
				}
			}
			seconds = uint32(minimumDistance / planMaximumNetworkSpeed)
		}
		encodedSeconds = seconds + 1
		q.heuristicSeconds[label.stop] = encodedSeconds
	}
	return priority + time.Duration(encodedSeconds-1)*time.Second
}

type planState struct {
	vehicleLegs       int
	stop              uint32
	lastJourney       journeyID
	requiredRoute     stringID
	requiredTrip      stringID
	walked            bool
	hasLastJourney    bool
	lastLegWasJourney bool // A vehicle arrival is not as ready as a timed transfer.
}

func (g *Graph) Plan(ctx context.Context, request PlanRequest) (PlanResponse, error) {
	started := time.Now()
	if g == nil {
		return PlanResponse{}, ErrGraphNotReady
	}
	data := g.current.Load()
	if _, versioned := g.loader.(versionedLoader); versioned {
		if !data.mu.TryRLock() {
			return PlanResponse{}, ErrGraphNotReady
		}
	} else {
		data.mu.RLock()
	}
	defer data.mu.RUnlock()
	if _, versioned := g.loader.(versionedLoader); versioned && !data.VersionsReady {
		return PlanResponse{}, ErrGraphNotReady
	}
	if !data.TopologyReady || !data.StaticRoutingReady || len(data.Stops) == 0 || len(data.TransferOffsets) != len(data.Stops)+1 || len(data.JourneyPatterns) != len(data.Journeys) || data.DepartureBuckets == nil {
		return PlanResponse{}, ErrGraphNotReady
	}
	config := normalizePlanConfig(request)
	if request.StartDateTime.IsZero() {
		request.StartDateTime = time.Now()
	}
	// Dates in the graph are service calendar dates, not dates in the
	// request's display offset. Near midnight the same instant can map to
	// different service dates. Also allow overflow from a completed prior day.
	hasServiceDay := false
	for offset := -2; offset <= 1; offset++ {
		hasServiceDay = hasServiceDay || data.CompleteDays[makeDayKey(request.StartDateTime.UTC().AddDate(0, 0, offset))]
	}
	if !hasServiceDay {
		return PlanResponse{}, ErrGraphNotReady
	}
	deadline := time.Now().Add(config.maxSearchDuration)
	destinationNodes := data.resolveStopSet(request.DestinationRefs)
	destinationWalks := map[uint32]nearbyStop{}
	destinationRef := "coordinate-destination"
	if request.DestinationLocation != nil {
		destinationRef = fmt.Sprintf("coordinate-destination:%.6f,%.6f", request.DestinationLocation.Longitude, request.DestinationLocation.Latitude)
		for _, nearby := range data.nearbyStops(*request.DestinationLocation, config.maxTransferDistance, config.originStops) {
			destinationNodes[nearby.stop] = true
			destinationWalks[nearby.stop] = nearby
		}
	}
	if len(destinationNodes) == 0 {
		return PlanResponse{Plans: []Plan{}}, nil
	}

	response := PlanResponse{Plans: []Plan{}}
	resultKeys := map[string]bool{}
	expanded := 0
	searchEndOffset := config.maxDuration
	sharedQueue := newPlanQueue(data, request.StartDateTime, destinationNodes, request.DestinationLocation)
	// Build the corridor once up to the request's largest vehicle-leg limit and
	// reuse it across all iterative rounds.
	amendments := data.amendments.Load()
	if amendments != nil {
		sharedQueue.amendments = *amendments
	}
	sharedQueue.corridor = data.amendedCorridor(destinationNodes, config.maxVehicleLegs, amendments)
	sharedQueue.excludedJourneys = make(map[string]bool, len(request.ExcludedJourneyRefs))
	for _, ref := range request.ExcludedJourneyRefs {
		sharedQueue.excludedJourneys[ref] = true
	}
	if len(request.ExcludedBoardings) > 0 {
		sharedQueue.excludedBoardings = make(map[AmendedBoarding]bool, len(request.ExcludedBoardings))
		for _, boarding := range request.ExcludedBoardings {
			sharedQueue.excludedBoardings[boarding] = true
		}
	}
	if len(request.ExcludedRuns) > 0 {
		sharedQueue.excludedRuns = make(map[dayKey]map[string]bool)
		for _, run := range request.ExcludedRuns {
			date, err := time.Parse(ctdf.YearMonthDayFormat, run.ServiceDate)
			if err != nil {
				return PlanResponse{}, err
			}
			day := makeDayKey(date)
			if sharedQueue.excludedRuns[day] == nil {
				sharedQueue.excludedRuns[day] = make(map[string]bool)
			}
			sharedQueue.excludedRuns[day][run.JourneyRef] = true
		}
	}
	sharedQueue.journeyScratch = make(map[journeyDayKey]departureEntry, 32)

	// Recommended prefers fewer legs. The earliest-arrival objective instead
	// considers all allowed leg counts together, with no transfer penalty.
	firstVehicleLimit := 1
	sharedQueue.earliestArrival = request.EarliestArrival
	if request.EarliestArrival {
		firstVehicleLimit = config.maxVehicleLegs
	}
	rankEgress := request.EarliestArrival && len(destinationWalks) > 0
	var latestAcceptedArrival time.Time
	for vehicleLimit := firstVehicleLimit; vehicleLimit <= config.maxVehicleLegs && len(response.Plans) < config.count; vehicleLimit++ {
		roundConfig := config
		roundConfig.maxVehicleLegs = vehicleLimit
		queue, best := data.newPlanRound(request, roundConfig, sharedQueue)
		hasPending := func() bool {
			if queue.Len() == 0 {
				return false
			}
			if len(response.Plans) < config.count {
				return true
			}
			// A coordinate plan is complete only after the final walk. Keep
			// searching while the next stop arrival could beat the worst plan.
			return rankEgress && queue.baseTime.Add(queue.labels[0].arrivalOffset).Before(latestAcceptedArrival)
		}
		for hasPending() && expanded < config.maxExpandedLabels && time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return PlanResponse{}, ctx.Err()
			default:
			}
			current := heap.Pop(queue).(*planLabel)
			if !currentPlanLabel(queue, best, current) {
				continue
			}
			expanded++
			if destinationNodes[current.stop] && (current.routeIdx >= 0 || request.DestinationLocation != nil) {
				var egressLeg *PlanLeg
				if egress, exists := destinationWalks[current.stop]; exists && (egress.distance > 0 || current.routeIdx < 0) {
					duration := int(math.Ceil(egress.distance / planWalkSpeedMetresPerSecond))
					startTime := queue.baseTime.Add(current.arrivalOffset)
					arrivalTime := startTime.Add(time.Duration(duration) * time.Second)
					egressLeg = &PlanLeg{
						Type: ctdf.JourneyPlanRouteItemTypeTransfer, TransferType: ctdf.StopTransferTypeNearbyWalk,
						OriginStopRef: data.stringValue(data.Stops[current.stop].PrimaryRef), DestinationStopRef: destinationRef,
						StartTime: startTime, ArrivalTime: arrivalTime, DistanceMetres: int(math.Ceil(egress.distance)),
						WalkDurationSeconds: duration, TotalDurationSeconds: duration,
					}
				}
				plan := materializePlan(data, queue, current, egressLeg)
				key := planKey(plan)
				withinWindow := !plan.ArrivalTime.After(queue.baseTime.Add(searchEndOffset))
				if !resultKeys[key] && withinWindow {
					resultKeys[key] = true
					response.Plans = append(response.Plans, plan)
					if len(response.Plans) == 1 {
						response.FirstPlanMillis = time.Since(started).Milliseconds()
					}
					if rankEgress {
						sort.SliceStable(response.Plans, func(i, j int) bool {
							return response.Plans[i].ArrivalTime.Before(response.Plans[j].ArrivalTime)
						})
						response.Plans = response.Plans[:min(config.count, len(response.Plans))]
						latestAcceptedArrival = response.Plans[len(response.Plans)-1].ArrivalTime
					}
				}
				if egressLeg == nil || (!rankEgress && withinWindow) {
					continue
				}
			}
			if current.arrivalOffset > searchEndOffset {
				continue
			}
			data.expandPlanTransfers(queue, best, roundConfig, current, searchEndOffset)
			if current.vehicleLegs < roundConfig.maxVehicleLegs {
				data.expandPlanJourneys(queue, best, roundConfig, current, searchEndOffset)
			}
		}
		if hasPending() {
			if expanded >= config.maxExpandedLabels {
				response.SearchTruncated = true
				response.SearchTruncatedReason = "expanded_label_budget"
				break
			}
			if !time.Now().Before(deadline) {
				response.SearchTruncated = true
				response.SearchTruncatedReason = "time_budget"
				break
			}
		}
	}
	sort.SliceStable(response.Plans, func(i, j int) bool {
		if request.EarliestArrival && !response.Plans[i].ArrivalTime.Equal(response.Plans[j].ArrivalTime) {
			return response.Plans[i].ArrivalTime.Before(response.Plans[j].ArrivalTime)
		}
		if response.Plans[i].StartTime.Equal(response.Plans[j].StartTime) {
			return response.Plans[i].ArrivalTime.Before(response.Plans[j].ArrivalTime)
		}
		return response.Plans[i].StartTime.Before(response.Plans[j].StartTime)
	})
	response.ExpandedLabels = expanded
	response.SearchDurationMillis = time.Since(started).Milliseconds()
	if len(response.Plans) == 0 && !data.CompleteDays[makeDayKey(request.StartDateTime.UTC())] &&
		!data.CompleteDays[makeDayKey(request.StartDateTime)] {
		return PlanResponse{}, ErrGraphNotReady
	}
	log.Info().
		Int("expanded_labels", expanded).
		Int("plans", len(response.Plans)).
		Bool("truncated", response.SearchTruncated).
		Str("truncated_reason", response.SearchTruncatedReason).
		Dur("duration", time.Since(started)).
		Msg("Journey graph plan complete")
	return response, nil
}

func (d *graphData) newPlanRound(request PlanRequest, config planConfig, shared *planQueue) (*planQueue, *planBest) {
	shared.routeNodes = shared.routeNodes[:0]
	shared.labels = shared.labels[:0]
	shared.maxVehicleLegs = config.maxVehicleLegs
	shared.maxLabelsPerState = config.maxLabelsPerState
	shared.destinationLabels = config.count
	heap.Init(shared)
	best := newPlanBest()

	originRef := "coordinate-origin"
	if len(request.OriginRefs) > 0 {
		originRef = request.OriginRefs[0]
		shared.originRef = originRef
		for node := range d.resolveStopSet(request.OriginRefs) {
			pushPlanLabel(shared, best, &planLabel{stop: node, routeIdx: -1})
		}
		return shared, best
	}
	shared.originRef = originRef
	if request.OriginLocation == nil {
		return shared, best
	}
	nearbyStops := d.nearbyStops(*request.OriginLocation, config.maxTransferDistance, config.originStops)
	seenNearby := make(map[uint32]bool, len(nearbyStops))
	for _, nearby := range nearbyStops {
		seenNearby[nearby.stop] = true
	}
	for destination := range shared.destinationStops {
		stop := d.Stops[destination]
		if seenNearby[destination] || !stop.HasLocation {
			continue
		}
		distance := distanceMetres(request.OriginLocation.Longitude, request.OriginLocation.Latitude, float64(stop.Longitude), float64(stop.Latitude))
		if distance <= float64(config.maxTransferDistance) {
			nearbyStops = append(nearbyStops, nearbyStop{stop: destination, distance: distance})
		}
	}
	for _, nearby := range nearbyStops {
		duration := uint32(math.Ceil(nearby.distance / planWalkSpeedMetresPerSecond))
		arrivalOffset := time.Duration(duration) * time.Second
		distMetres := uint32(math.Ceil(nearby.distance))
		node := compactRouteNode{
			parent:        -1,
			depth:         1,
			kind:          routeNodeAccessWalk,
			transferType:  packTransferType(ctdf.StopTransferTypeNearbyWalk),
			destStop:      nearby.stop,
			distance:      distMetres,
			walkSeconds:   duration,
			startOffset:   0,
			arrivalOffset: arrivalOffset,
		}
		node.signature = routeNodeSignature(d, shared, 0, node)
		tryPushPlanTransition(shared, best, nearby.stop, arrivalOffset, 0, true, 0, false, false, 0, 0, node)
	}
	return shared, best
}

func newPlanQueue(data *graphData, baseTime time.Time, destinationNodes map[uint32]bool, destinationLocation ...*PlanLocation) *planQueue {
	queue := &planQueue{
		data:                data,
		baseTime:            baseTime,
		clockLocations:      make(map[stringID]*time.Location),
		heuristicSeconds:    make([]uint32, len(data.Stops)),
		destinationStops:    destinationNodes,
		destinationPatterns: make([]uint64, (len(data.StaticPatterns)+63)/64),
	}
	for destination := range destinationNodes {
		if int(destination) >= len(data.ArrivalPatternOffsets)-1 {
			continue
		}
		for index := data.ArrivalPatternOffsets[destination]; index < data.ArrivalPatternOffsets[destination+1]; index++ {
			pattern := uint32(data.ArrivalPatterns[index] >> 32)
			word := int(pattern) >> 6
			if word < len(queue.destinationPatterns) {
				queue.destinationPatterns[word] |= 1 << uint(pattern&63)
			}
		}
	}
	if len(destinationLocation) > 0 && destinationLocation[0] != nil {
		queue.hasEgress = true
		queue.destinations = append(queue.destinations, *destinationLocation[0])
		return queue
	}
	for destination := range destinationNodes {
		if int(destination) >= len(data.Stops) {
			continue
		}
		stop := data.Stops[destination]
		if stop.HasLocation {
			queue.destinations = append(queue.destinations, PlanLocation{Longitude: float64(stop.Longitude), Latitude: float64(stop.Latitude)})
		}
	}
	return queue
}

func (q *planQueue) isDestinationPattern(pattern uint32) bool {
	word := int(pattern) >> 6
	return word < len(q.destinationPatterns) && q.destinationPatterns[word]&(1<<uint(pattern&63)) != 0
}

func normalizePlanConfig(request PlanRequest) planConfig {
	config := planConfig{
		count:               request.Count,
		maxVehicleLegs:      request.MaxChanges + 1,
		maxDuration:         time.Duration(request.MaxJourneyDurationSeconds) * time.Second,
		maxTransferDistance: request.MaxTransferDistanceMetres,
		originStops:         request.OriginLocationStopCount,
		maxExpandedLabels:   request.MaxExpandedLabels,
		maxSearchDuration:   time.Duration(request.MaxSearchDurationMillis) * time.Millisecond,
	}
	if config.count <= 0 {
		config.count = defaultPlanCount
	}
	if config.count > maxPlanCount {
		config.count = maxPlanCount
	}
	config.maxLabelsPerState = defaultPlanLabelsPerState
	if request.MaxChanges < 0 {
		config.maxVehicleLegs = defaultPlanMaxChanges + 1
	}
	if config.maxVehicleLegs <= 0 {
		config.maxVehicleLegs = defaultPlanMaxChanges + 1
	}
	if config.maxVehicleLegs > maxPlanMaxChanges+1 {
		config.maxVehicleLegs = maxPlanMaxChanges + 1
	}
	if config.maxDuration <= 0 {
		config.maxDuration = defaultPlanDuration
	}
	if config.maxDuration > maxPlanDuration {
		config.maxDuration = maxPlanDuration
	}
	if config.maxTransferDistance <= 0 {
		config.maxTransferDistance = defaultPlanTransferDistance
	}
	if config.maxTransferDistance > maxPlanTransferDistance {
		config.maxTransferDistance = maxPlanTransferDistance
	}
	if config.originStops <= 0 {
		config.originStops = defaultPlanOriginStops
	}
	if config.originStops > maxPlanOriginStops {
		config.originStops = maxPlanOriginStops
	}
	if config.maxExpandedLabels <= 0 {
		config.maxExpandedLabels = defaultPlanExpandedLabels
	}
	if config.maxExpandedLabels > maxPlanExpandedLabels {
		config.maxExpandedLabels = maxPlanExpandedLabels
	}
	if config.maxSearchDuration <= 0 {
		config.maxSearchDuration = defaultPlanSearchDuration
	}
	if config.maxSearchDuration > maxPlanSearchDuration {
		config.maxSearchDuration = maxPlanSearchDuration
	}
	return config
}

func (d *graphData) resolveStopSet(refs []string) map[uint32]bool {
	result := map[uint32]bool{}
	for _, ref := range refs {
		if stop, exists := d.stopIndex(ref); exists {
			result[stop] = true
		}
	}
	return result
}

type nearbyStop struct {
	stop     uint32
	distance float64
}

func (d *graphData) nearbyStops(location PlanLocation, maxDistance int, limit int) []nearbyStop {
	base := cellForCoordinates(location.Longitude, location.Latitude)
	latitudeRadius := int(math.Ceil(float64(maxDistance)/(111320.0*spatialCellDegrees))) + 1
	longitudeScale := math.Abs(math.Cos(location.Latitude * math.Pi / 180))
	if longitudeScale < 0.01 {
		longitudeScale = 0.01
	}
	longitudeRadius := int(math.Ceil(float64(maxDistance)/(111320.0*spatialCellDegrees*longitudeScale))) + 1
	candidates := make([]nearbyStop, 0, limit*2)
	for lon := -longitudeRadius; lon <= longitudeRadius; lon++ {
		for lat := -latitudeRadius; lat <= latitudeRadius; lat++ {
			cell := spatialCell{Longitude: base.Longitude + int16(lon), Latitude: base.Latitude + int16(lat)}
			for _, stop := range d.StopGrid[cell] {
				if int(stop) >= len(d.Stops) || !d.Stops[stop].HasLocation {
					continue
				}
				distance := distanceMetres(location.Longitude, location.Latitude, float64(d.Stops[stop].Longitude), float64(d.Stops[stop].Latitude))
				if distance <= float64(maxDistance) {
					candidates = append(candidates, nearbyStop{stop: stop, distance: distance})
				}
			}
		}
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].distance < candidates[j].distance })
	if limit > 0 && len(candidates) > limit {
		candidates = candidates[:limit]
	}
	return candidates
}

func distanceMetres(lon1, lat1, lon2, lat2 float64) float64 {
	const radius = 6378100.0
	lat1 *= math.Pi / 180
	lat2 *= math.Pi / 180
	dlat := lat2 - lat1
	dlon := (lon2 - lon1) * math.Pi / 180
	a := math.Sin(dlat/2)*math.Sin(dlat/2) + math.Cos(lat1)*math.Cos(lat2)*math.Sin(dlon/2)*math.Sin(dlon/2)
	return 2 * radius * math.Asin(math.Sqrt(a))
}

func (d *graphData) expandPlanTransfers(queue *planQueue, best *planBest, config planConfig, current *planLabel, searchEndOffset time.Duration) {
	start, end := d.TransferOffsets[current.stop], d.TransferOffsets[current.stop+1]
	var scratchRestrictions [4]transferRestriction
	for index := start; index < end; index++ {
		transfer := d.Transfers[index]
		if transfer.ToStop == current.stop {
			continue // Same-node rules are checked when the next vehicle is chosen.
		}
		if transfer.DistanceMetres > uint32(config.maxTransferDistance) {
			continue
		}
		transferType := unpackTransferType(transfer.Type)
		equivalence := isEquivalenceTransfer(transferType)
		if current.walked && !equivalence {
			continue
		}
		arrivalOffset := current.arrivalOffset + time.Duration(transfer.TotalDurationSeconds)*time.Second
		if arrivalOffset > searchEndOffset {
			continue
		}
		restrictions := d.applicableTransferRestrictions(uint32(index), current, scratchRestrictions[:0])
		if restrictions == nil {
			continue
		}
		if len(restrictions) == 0 {
			scratchRestrictions[0] = transferRestriction{}
			restrictions = scratchRestrictions[:1]
		}
		parentDepth := uint16(0)
		parentSig := uint64(0)
		if current.routeIdx >= 0 {
			parentNode := queue.routeNodes[current.routeIdx]
			parentDepth = parentNode.depth
			parentSig = parentNode.signature
		}
		for _, restriction := range restrictions {
			node := compactRouteNode{
				parent:        current.routeIdx,
				depth:         parentDepth + 1,
				kind:          routeNodeTransfer,
				transferType:  transfer.Type,
				originStop:    current.stop,
				destStop:      transfer.ToStop,
				transferIdx:   uint32(index),
				startOffset:   current.arrivalOffset,
				arrivalOffset: arrivalOffset,
			}
			node.signature = routeNodeSignature(d, queue, parentSig, node)
			tryPushPlanTransition(
				queue, best, transfer.ToStop, arrivalOffset, current.vehicleLegs,
				current.walked || !equivalence, current.lastJourney, current.hasLastJourney, false,
				restriction.ToRouteRef, restriction.ToTripRef, node,
			)
		}
	}
}

func isEquivalenceTransfer(value ctdf.StopTransferType) bool {
	switch value {
	case ctdf.StopTransferTypeSameStopGroup, ctdf.StopTransferTypePlatformAlias, ctdf.StopTransferTypeInSeat:
		return true
	default:
		return false
	}
}

func (d *graphData) applicableTransferRestrictions(transfer uint32, current *planLabel, buf []transferRestriction) []transferRestriction {
	index := sort.Search(len(d.TransferRestrictions), func(index int) bool {
		return d.TransferRestrictions[index].Transfer >= transfer
	})
	if index >= len(d.TransferRestrictions) || d.TransferRestrictions[index].Transfer != transfer {
		return buf[:0]
	}
	result := buf[:0]
	for index < len(d.TransferRestrictions) && d.TransferRestrictions[index].Transfer == transfer {
		restriction := d.TransferRestrictions[index]
		index++
		if !current.hasLastJourney || int(current.lastJourney) >= len(d.Journeys) {
			continue
		}
		journey := d.Journeys[current.lastJourney]
		if restriction.FromRouteRef != 0 && restriction.FromRouteRef != journey.ServiceRef {
			continue
		}
		if restriction.FromTripRef != 0 && restriction.FromTripRef != journey.PrimaryID {
			continue
		}
		result = append(result, restriction)
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

type sameStopRule struct {
	restriction transferRestriction
	seconds     uint32
	guaranteed  bool
}

func (d *graphData) sameStopRules(current *planLabel, rules []sameStopRule) []sameStopRule {
	if !current.lastLegWasJourney {
		return rules
	}
	var scratch [4]transferRestriction
	for index := d.TransferOffsets[current.stop]; index < d.TransferOffsets[current.stop+1]; index++ {
		transfer := d.Transfers[index]
		if transfer.ToStop != current.stop {
			continue
		}
		kind := unpackTransferType(transfer.Type)
		restrictions := d.applicableTransferRestrictions(index, current, scratch[:0])
		if restrictions == nil {
			continue
		}
		rule := sameStopRule{seconds: transfer.TotalDurationSeconds, guaranteed: kind == ctdf.StopTransferTypeTimed || kind == ctdf.StopTransferTypeInSeat}
		if len(restrictions) == 0 {
			rules = append(rules, rule)
		}
		for _, restriction := range restrictions {
			rule.restriction = restriction
			rules = append(rules, rule)
		}
	}
	return rules
}

func sameStopChangeSeconds(rules []sameStopRule, journey journeyRecord) uint32 {
	var minimum, guaranteedMinimum uint32
	var explicit, guaranteed bool
	for _, rule := range rules {
		if rule.restriction.ToRouteRef != 0 && rule.restriction.ToRouteRef != journey.ServiceRef ||
			rule.restriction.ToTripRef != 0 && rule.restriction.ToTripRef != journey.PrimaryID {
			continue
		}
		if rule.guaranteed {
			guaranteed = true
			guaranteedMinimum = max(guaranteedMinimum, rule.seconds)
		} else {
			explicit = true
			minimum = max(minimum, rule.seconds)
		}
	}
	if guaranteed {
		return guaranteedMinimum
	}
	if explicit {
		return minimum
	}
	return DefaultSameStopChangeSeconds
}

// clockLocation caches each IANA zone for the search instead of loading it
// per boarding. Legacy records without a usable zone keep the old fallback.
func (q *planQueue) clockLocation(id stringID) *time.Location {
	if loc := q.clockLocations[id]; loc != nil {
		return loc
	}
	loc, err := time.LoadLocation(q.data.stringView(id))
	if id == 0 || err != nil {
		loc = q.baseTime.Location()
	}
	q.clockLocations[id] = loc
	return loc
}

func planServiceTime(date time.Time, seconds int32, gtfsClock bool) time.Time {
	convention := ctdf.LocalClock
	if gtfsClock {
		convention = ctdf.GTFSClock
	}
	return ctdf.DateOf(date).Resolve(serviceTime(seconds), date.Location(), convention)
}

func planClockBounds(day dayKey, serviceDate, from, to time.Time, gtfsClock bool) (int32, int32, bool) {
	if gtfsClock {
		start := planServiceTime(serviceDate, 0, true)
		return int32(from.Sub(start).Seconds()), int32(to.Sub(start).Seconds()), false
	}
	// Compare clock offsets in civil (not elapsed) seconds. The only
	// nonmonotonic part is a forward timezone transition, where Go's wall
	// clock conversion can place a nonexistent time on either side of
	// the change. Widen the index range there and check absolute times.
	lower := civilServiceSeconds(day, from.In(serviceDate.Location()))
	upper := civilServiceSeconds(day, to.In(serviceDate.Location()))
	_, firstZoneEnd := from.Add(-24 * time.Hour).ZoneBounds()
	if !firstZoneEnd.IsZero() && !firstZoneEnd.After(to.Add(24*time.Hour)) {
		_, oldOffset := firstZoneEnd.Add(-time.Second).Zone()
		_, newOffset := firstZoneEnd.Zone()
		margin := int32(max(oldOffset-newOffset, newOffset-oldOffset))
		return min(lower, upper) - margin, max(lower, upper) + margin, true
	}
	return lower, upper, false
}

func (d *graphData) expandPlanJourneys(queue *planQueue, best *planBest, config planConfig, current *planLabel, searchEndOffset time.Duration) {
	journeys := queue.journeyScratch
	if journeys == nil {
		journeys = make(map[journeyDayKey]departureEntry, 32)
		queue.journeyScratch = journeys
	} else {
		clear(journeys)
	}
	currentArrival := queue.baseTime.Add(current.arrivalOffset)
	var scratchRules [4]sameStopRule
	rules := d.sameStopRules(current, scratchRules[:0])
	searchEnd := queue.baseTime.Add(searchEndOffset)
	// IANA zones span UTC-12 through UTC+14, so the local civil day
	// can differ from UTC by one in either direction. Include the previous
	// local service date and all local dates intersecting the search window.
	lastDay := makeDayKey(searchEnd.UTC().AddDate(0, 0, 1))
	for date := currentArrival.UTC().AddDate(0, 0, -2); makeDayKey(date) <= lastDay; date = date.AddDate(0, 0, 1) {
		day := makeDayKey(date)
		if !d.CompleteDays[day] {
			continue
		}
		excludedRuns := queue.excludedRuns[day]
		superseded := queue.amendments.superseded[day]
		aliasStart, aliasEnd := d.StopAliasOffsets[current.stop], d.StopAliasOffsets[current.stop+1]
		for _, alias := range d.StopAliases[aliasStart:aliasEnd] {
			bucketKey := bucketKey{Day: day, StopRef: alias}
			for _, entry := range queue.amendments.departures[bucketKey] {
				key := journeyDayKey{Day: day, Journey: entry.journey()}
				if len(queue.excludedBoardings) > 0 && queue.excludedBoardings[AmendedBoarding{AmendmentRef: queue.amendments.routes[key].ref, Index: int(entry.pathIndex())}] {
					continue
				}
				record := d.Journeys[entry.journey()]
				ref := d.stringView(record.PrimaryID)
				if queue.excludedJourneys[ref] || excludedRuns[ref] ||
					current.requiredRoute != 0 && current.requiredRoute != record.ServiceRef ||
					current.requiredTrip != 0 && current.requiredTrip != record.PrimaryID {
					continue
				}
				departure := planServiceTime(dayKeyDate(day, queue.clockLocation(record.DepartureTimezone)), entry.departureSeconds(), record.Flags&journeyUsesGTFSClock != 0)
				if departure.Before(currentArrival) || departure.After(searchEnd) {
					continue
				}
				if current.lastLegWasJourney && (current.hasLastJourney && current.lastJourney == entry.journey() ||
					departure.Before(currentArrival.Add(time.Duration(sameStopChangeSeconds(rules, record))*time.Second))) {
					continue
				}
				if existing, ok := journeys[key]; !ok || entry.departureSeconds() < existing.departureSeconds() {
					journeys[key] = entry
				}
			}
			bucket, exists := d.DepartureBuckets[bucketKey]
			if !exists || bucket.GroupCount == 0 {
				continue
			}
			departures := d.FlatDepartures[bucket.DepartureStart : bucket.DepartureStart+bucket.DepartureCount]
			groups := d.PatternDepartureGroups[bucket.GroupStart : bucket.GroupStart+bucket.GroupCount]
			for _, group := range groups {
				if group.IndexCount == 0 {
					continue
				}
				// Every trip in a partition has the same timezone and clock
				// semantics, so the sorted index can keep its binary search.
				clock := d.Journeys[departures[d.patternPosition(bucket.DepartureCount, group.IndexStart)].journey()]
				gtfsClock := clock.Flags&journeyUsesGTFSClock != 0
				location := queue.clockLocation(clock.DepartureTimezone)
				localArrival := currentArrival.In(location)
				// A spring GTFS day can begin on the previous civil evening.
				if day < makeDayKey(localArrival.AddDate(0, 0, -1)) || (!gtfsClock && day > makeDayKey(searchEnd.In(location))) {
					continue
				}
				serviceDate := dayKeyDate(day, location)
				threshold, upper, transition := planClockBounds(day, serviceDate, localArrival, searchEnd, gtfsClock)
				start := sort.Search(int(group.IndexCount), func(index int) bool {
					return departures[d.patternPosition(bucket.DepartureCount, group.IndexStart+uint32(index))].departureSeconds() >= threshold
				})
				// Once enough direct rides reach a destination, later departures
				// cannot beat the worst of those arrivals. A final walk or a
				// nonmonotonic civil clock would invalidate this clock bound.
				boundDirect := queue.earliestArrival && !queue.hasEgress && !transition && queue.isDestinationPattern(group.Pattern)
				directCount := 0
				var latestDirect int32
				retained := 0
				retentionLimit := 1
				if queue.earliestArrival {
					// Departure order does not imply arrival order, even on a feeder.
					// The search horizon bounds the scan, not the result count.
					retentionLimit = int(group.IndexCount)
				} else if queue.isDestinationPattern(group.Pattern) {
					retentionLimit = max(1, config.count)
				}
				for index := uint32(start); index < group.IndexCount; index++ {
					departureIndex := d.patternPosition(bucket.DepartureCount, group.IndexStart+index)
					entry := departures[departureIndex]
					if entry.departureSeconds() > upper {
						break
					}
					if transition || currentArrival.Nanosecond() != 0 && entry.departureSeconds() == threshold {
						departure := planServiceTime(serviceDate, entry.departureSeconds(), gtfsClock)
						if departure.Before(currentArrival) || departure.After(searchEnd) {
							continue
						}
					}
					if int(entry.journey()) >= len(d.Journeys) {
						continue
					}
					if _, replaced := queue.amendments.routes[journeyDayKey{Day: day, Journey: entry.journey()}]; replaced {
						continue
					}
					record := d.Journeys[entry.journey()]
					if current.requiredRoute != 0 && current.requiredRoute != record.ServiceRef || current.requiredTrip != 0 && current.requiredTrip != record.PrimaryID {
						continue
					}
					if len(queue.excludedJourneys)+len(excludedRuns)+len(superseded) > 0 {
						ref := d.stringView(record.PrimaryID)
						if queue.excludedJourneys[ref] || excludedRuns[ref] || superseded[ref] {
							continue
						}
					}
					// On the last hop there is no earlier alighting opportunity.
					if queue.earliestArrival && !transition && entry.pathIndex()+1 == record.PathCount && d.PathTimes[record.PathStart+entry.pathIndex()].DestinationArrival > upper {
						continue
					}
					if current.lastLegWasJourney {
						// Reboarding the same vehicle creates segmented duplicates.
						// Don't let an impossible departure use up this pattern's slots.
						candidateDeparture := planServiceTime(serviceDate, entry.departureSeconds(), gtfsClock)
						if current.hasLastJourney && current.lastJourney == entry.journey() ||
							candidateDeparture.Before(currentArrival.Add(time.Duration(sameStopChangeSeconds(rules, record))*time.Second)) {
							continue
						}
					}
					key := journeyDayKey{Day: day, Journey: entry.journey()}
					if existing, exists := journeys[key]; !exists || entry.departureSeconds() < existing.departureSeconds() {
						if boundDirect && !exists && directCount < config.count && record.PathCount > 0 {
							last := record.PathCount - 1
							tmpl := d.PathTemplates[record.TemplateStart+last]
							stop, ok := d.stopIndexForStringID(tmpl.DestinationStopRef)
							arrival := d.PathTimes[record.PathStart+last].DestinationArrival
							if ok && queue.destinationStops[stop] && canAlightAt(tmpl.DestinationActivity) && arrival >= entry.departureSeconds() && arrival <= upper {
								latestDirect = max(latestDirect, arrival)
								directCount++
								if directCount == config.count {
									upper = latestDirect
								}
							}
						}
						journeys[key] = entry
					}
					retained++
					if retained >= retentionLimit {
						break
					}
				}
			}
		}
	}

	parentDepth := uint16(0)
	parentSig := uint64(0)
	if current.routeIdx >= 0 {
		parentNode := queue.routeNodes[current.routeIdx]
		parentDepth = parentNode.depth
		parentSig = parentNode.signature
	}

	for active, boarding := range journeys {
		record := d.Journeys[active.Journey]
		serviceDate := dayKeyDate(active.Day, queue.clockLocation(record.DepartureTimezone))
		gtfsClock := record.Flags&journeyUsesGTFSClock != 0
		route := queue.route(active)
		boardingIndex := int(boarding.pathIndex())
		if boardingIndex < 0 || boardingIndex >= len(route.templates) {
			continue
		}
		departure := planServiceTime(serviceDate, boarding.departureSeconds(), gtfsClock)
		if departure.Before(currentArrival) || departure.After(searchEnd) {
			continue
		}
		startOffset := departure.Sub(queue.baseTime)
		for index := boardingIndex; index < len(route.templates); index++ {
			tmpl := route.templates[index]
			if !canAlightAt(tmpl.DestinationActivity) {
				continue
			}
			stop, exists := d.stopIndexForStringID(tmpl.DestinationStopRef)
			if !exists {
				continue
			}
			times := route.times[index]
			arrival := planServiceTime(serviceDate, times.DestinationArrival, gtfsClock)
			if arrival.Before(departure) {
				arrival = planServiceTime(serviceDate, times.DestinationArrival+serviceDaySeconds, gtfsClock)
			}
			if arrival.Before(departure) {
				continue
			}
			arrivalOffset := arrival.Sub(queue.baseTime)
			if arrivalOffset > searchEndOffset {
				break
			}
			node := compactRouteNode{
				parent:        current.routeIdx,
				depth:         parentDepth + 1,
				kind:          routeNodeJourney,
				journey:       active.Journey,
				serviceDay:    active.Day,
				originPathIdx: uint16(boardingIndex),
				destPathIdx:   uint16(index),
				startOffset:   startOffset,
				arrivalOffset: arrivalOffset,
			}
			if current.lastLegWasJourney {
				node.sameStopChange = true
				node.walkSeconds = sameStopChangeSeconds(rules, record)
			}
			node.signature = routeNodeSignature(d, queue, parentSig, node)
			tryPushPlanTransition(
				queue, best, stop, arrivalOffset, current.vehicleLegs+1,
				false, active.Journey, true, true, 0, 0, node,
			)
		}
	}
}

func canPushPlanState(queue *planQueue, best *planBest, stop uint32, arrivalOffset time.Duration, vehicleLegs int, walked bool, lastJourney journeyID, hasLastJourney bool, lastLegWasJourney bool, requiredRoute stringID, requiredTrip stringID, signature uint64) (planState, int, bool) {
	if queue != nil && len(queue.corridor) > 0 {
		remainingVehicleLegs := queue.maxVehicleLegs - vehicleLegs
		if remainingVehicleLegs < 0 || int(stop) >= len(queue.corridor) || queue.corridor[stop] > uint8(remainingVehicleLegs) {
			return planState{}, 0, false
		}
	}
	if queue != nil && queue.data != nil && int(stop) < len(queue.data.IncomingJourneyStateStops) && !queue.data.IncomingJourneyStateStops[stop] {
		lastJourney = 0
		hasLastJourney = false
	}
	state := planState{
		stop: stop, vehicleLegs: vehicleLegs, walked: walked,
		lastJourney: lastJourney, hasLastJourney: hasLastJourney, lastLegWasJourney: lastLegWasJourney,
		requiredRoute: requiredRoute, requiredTrip: requiredTrip,
	}
	limit := defaultPlanCount
	if queue != nil {
		limit = queue.maxLabelsPerState
		if queue.destinationStops[stop] {
			limit = queue.destinationLabels
		}
	}
	if limit <= 0 {
		limit = defaultPlanCount
	}
	if limit == 1 {
		if existing, exists := best.single[state]; exists {
			if arrivalOffset == existing.offset && signature == existing.signature {
				return state, limit, false
			}
			if arrivalOffset >= existing.offset {
				return state, limit, false
			}
		}
		return state, 1, true
	}
	if best.multi != nil {
		arrivals := best.multi[state]
		for _, arrival := range arrivals {
			if arrival.offset == arrivalOffset && arrival.signature == signature {
				return state, limit, false
			}
		}
		if len(arrivals) >= limit && arrivalOffset >= arrivals[len(arrivals)-1].offset {
			return state, limit, false
		}
	}
	return state, limit, true
}

func tryPushPlanTransition(queue *planQueue, best *planBest, stop uint32, arrivalOffset time.Duration, vehicleLegs int, walked bool, lastJourney journeyID, hasLastJourney bool, lastLegWasJourney bool, requiredRoute stringID, requiredTrip stringID, node compactRouteNode) bool {
	state, limit, ok := canPushPlanState(queue, best, stop, arrivalOffset, vehicleLegs, walked, lastJourney, hasLastJourney, lastLegWasJourney, requiredRoute, requiredTrip, node.signature)
	if !ok {
		return false
	}
	recordAcceptedPlanState(best, state, limit, arrivalOffset, node.signature)
	routeIdx := int32(len(queue.routeNodes))
	queue.routeNodes = append(queue.routeNodes, node)
	heap.Push(queue, &planLabel{
		stop:              stop,
		arrivalOffset:     arrivalOffset,
		vehicleLegs:       vehicleLegs,
		walked:            walked,
		lastJourney:       lastJourney,
		hasLastJourney:    hasLastJourney,
		lastLegWasJourney: lastLegWasJourney,
		requiredRoute:     requiredRoute,
		requiredTrip:      requiredTrip,
		routeIdx:          routeIdx,
		signature:         node.signature,
	})
	return true
}

func recordAcceptedPlanState(best *planBest, state planState, limit int, arrivalOffset time.Duration, signature uint64) {
	if limit == 1 {
		best.single[state] = planArrival{offset: arrivalOffset, signature: signature}
		return
	}
	if best.multi == nil {
		best.multi = make(map[planState][]planArrival)
	}
	arrivals := best.multi[state]
	if len(arrivals) >= limit {
		arrivals[len(arrivals)-1] = planArrival{offset: arrivalOffset, signature: signature}
	} else {
		arrivals = append(arrivals, planArrival{offset: arrivalOffset, signature: signature})
	}
	sort.Slice(arrivals, func(i, j int) bool { return arrivals[i].offset < arrivals[j].offset })
	best.multi[state] = arrivals
}

func pushPlanLabel(queue *planQueue, best *planBest, label *planLabel) bool {
	state, limit, ok := canPushPlanState(queue, best, label.stop, label.arrivalOffset, label.vehicleLegs, label.walked, label.lastJourney, label.hasLastJourney, label.lastLegWasJourney, label.requiredRoute, label.requiredTrip, label.signature)
	if !ok {
		return false
	}
	recordAcceptedPlanState(best, state, limit, label.arrivalOffset, label.signature)
	heap.Push(queue, label)
	return true
}

func currentPlanLabel(queue *planQueue, best *planBest, label *planLabel) bool {
	state := stateForPlanLabel(queue, label)
	if arrival, exists := best.single[state]; exists {
		return arrival.offset == label.arrivalOffset && arrival.signature == label.signature
	}
	if best.multi != nil {
		for _, arrival := range best.multi[state] {
			if arrival.offset == label.arrivalOffset && arrival.signature == label.signature {
				return true
			}
		}
	}
	return false
}

func stateForPlanLabel(queue *planQueue, label *planLabel) planState {
	lastJourney := label.lastJourney
	hasLastJourney := label.hasLastJourney
	if queue != nil && queue.data != nil && int(label.stop) < len(queue.data.IncomingJourneyStateStops) && !queue.data.IncomingJourneyStateStops[label.stop] {
		lastJourney = 0
		hasLastJourney = false
	}
	return planState{
		stop: label.stop, vehicleLegs: label.vehicleLegs, walked: label.walked,
		lastJourney: lastJourney, hasLastJourney: hasLastJourney, lastLegWasJourney: label.lastLegWasJourney,
		requiredRoute: label.requiredRoute, requiredTrip: label.requiredTrip,
	}
}

func hashSignatureString(h uint64, s string) uint64 {
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= 1099511628211
	}
	h ^= 0xff
	h *= 1099511628211
	return h
}

func routeNodeSignature(d *graphData, queue *planQueue, parentSig uint64, node compactRouteNode) uint64 {
	sig := parentSig
	if sig == 0 && node.parent < 0 {
		sig = 1469598103934665603
	}
	switch node.kind {
	case routeNodeJourney:
		record := d.Journeys[node.journey]
		route := queue.route(journeyDayKey{Day: node.serviceDay, Journey: node.journey})
		originTmpl := route.templates[node.originPathIdx]
		destTmpl := route.templates[node.destPathIdx]
		sig = hashSignatureString(sig, string(ctdf.JourneyPlanRouteItemTypeJourney))
		sig = hashSignatureString(sig, d.stringView(record.PrimaryID))
		sig = hashSignatureString(sig, "")
		sig = hashSignatureString(sig, d.stringView(originTmpl.OriginStopRef))
		sig = hashSignatureString(sig, d.stringView(destTmpl.DestinationStopRef))
	case routeNodeTransfer:
		sig = hashSignatureString(sig, string(ctdf.JourneyPlanRouteItemTypeTransfer))
		sig = hashSignatureString(sig, "")
		sig = hashSignatureString(sig, string(unpackTransferType(node.transferType)))
		sig = hashSignatureString(sig, d.stringView(d.Stops[node.originStop].PrimaryRef))
		sig = hashSignatureString(sig, d.stringView(d.Stops[node.destStop].PrimaryRef))
	case routeNodeAccessWalk:
		sig = hashSignatureString(sig, string(ctdf.JourneyPlanRouteItemTypeTransfer))
		sig = hashSignatureString(sig, "")
		sig = hashSignatureString(sig, string(unpackTransferType(node.transferType)))
		sig = hashSignatureString(sig, queue.originRef)
		sig = hashSignatureString(sig, d.stringView(d.Stops[node.destStop].PrimaryRef))
	}
	return sig
}

func materializePlan(d *graphData, queue *planQueue, label *planLabel, egressLeg *PlanLeg) Plan {
	baseCount := 0
	if label.routeIdx >= 0 {
		baseCount = int(queue.routeNodes[label.routeIdx].depth)
	}
	totalLegs := baseCount
	if egressLeg != nil {
		totalLegs++
	}
	legs := make([]PlanLeg, totalLegs)
	for idx := label.routeIdx; idx >= 0; {
		node := queue.routeNodes[idx]
		startTime := queue.baseTime.Add(node.startOffset)
		arrivalTime := queue.baseTime.Add(node.arrivalOffset)
		var leg PlanLeg
		switch node.kind {
		case routeNodeJourney:
			record := d.Journeys[node.journey]
			route := queue.route(journeyDayKey{Day: node.serviceDay, Journey: node.journey})
			originTmpl := route.templates[node.originPathIdx]
			destTmpl := route.templates[node.destPathIdx]
			leg = PlanLeg{
				Type:                        ctdf.JourneyPlanRouteItemTypeJourney,
				JourneyRef:                  d.stringValue(record.PrimaryID),
				AmendmentRef:                route.ref,
				ServiceDate:                 dayKeyDate(node.serviceDay, time.UTC).Format(ctdf.YearMonthDayFormat),
				JourneyOriginStopIndex:      int(node.originPathIdx),
				JourneyDestinationStopIndex: int(node.destPathIdx) + 1,
				OriginStopRef:               d.stringValue(originTmpl.OriginStopRef),
				DestinationStopRef:          d.stringValue(destTmpl.DestinationStopRef),
				StartTime:                   startTime,
				ArrivalTime:                 arrivalTime,
			}
			if node.sameStopChange {
				seconds := int(node.walkSeconds)
				leg.SameStopChangeSeconds = &seconds
			}
		case routeNodeTransfer:
			transfer := d.Transfers[node.transferIdx]
			leg = PlanLeg{
				Type:                     ctdf.JourneyPlanRouteItemTypeTransfer,
				TransferType:             unpackTransferType(node.transferType),
				OriginStopRef:            d.stringValue(d.Stops[node.originStop].PrimaryRef),
				DestinationStopRef:       d.stringValue(d.Stops[node.destStop].PrimaryRef),
				StartTime:                startTime,
				ArrivalTime:              arrivalTime,
				DistanceMetres:           int(transfer.DistanceMetres),
				WalkDurationSeconds:      int(transfer.WalkDurationSeconds),
				MinChangeDurationSeconds: int(transfer.MinChangeDurationSeconds),
				TotalDurationSeconds:     int(transfer.TotalDurationSeconds),
			}
		case routeNodeAccessWalk:
			leg = PlanLeg{
				Type:                 ctdf.JourneyPlanRouteItemTypeTransfer,
				TransferType:         unpackTransferType(node.transferType),
				OriginStopRef:        queue.originRef,
				DestinationStopRef:   d.stringValue(d.Stops[node.destStop].PrimaryRef),
				StartTime:            startTime,
				ArrivalTime:          arrivalTime,
				DistanceMetres:       int(node.distance),
				WalkDurationSeconds:  int(node.walkSeconds),
				TotalDurationSeconds: int(node.walkSeconds),
			}
		}
		legs[int(node.depth)-1] = leg
		idx = node.parent
	}
	if egressLeg != nil {
		legs[totalLegs-1] = *egressLeg
	}
	finalArrival := queue.baseTime.Add(label.arrivalOffset)
	if egressLeg != nil {
		finalArrival = egressLeg.ArrivalTime
	}
	return Plan{Legs: legs, StartTime: legs[0].StartTime, ArrivalTime: finalArrival}
}

func planKey(plan Plan) string {
	var b strings.Builder
	b.Grow(len(plan.Legs) * 64)
	for _, leg := range plan.Legs {
		b.WriteString(string(leg.Type))
		b.WriteByte(0)
		b.WriteString(leg.JourneyRef)
		b.WriteByte(0)
		b.WriteString(leg.ServiceDate)
		b.WriteByte(0)
		b.WriteString(leg.OriginStopRef)
		b.WriteByte(0)
		b.WriteString(leg.DestinationStopRef)
		b.WriteByte(0)
		b.WriteString(leg.StartTime.String())
		b.WriteByte(0)
	}
	return b.String()
}
