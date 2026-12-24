package departuregraph

import (
	"container/heap"
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
)

func TestPlanDefaultsCoverOvernightJourneys(t *testing.T) {
	config := normalizePlanConfig(PlanRequest{})
	if config.maxDuration != 12*time.Hour {
		t.Fatalf("max duration = %s", config.maxDuration)
	}
	if config.maxExpandedLabels != 200000 {
		t.Fatalf("expanded labels = %d", config.maxExpandedLabels)
	}
}

func TestPlanResultCountDoesNotMultiplyIntermediateState(t *testing.T) {
	config := normalizePlanConfig(PlanRequest{Count: 20})
	if config.maxLabelsPerState != 1 {
		t.Fatalf("labels per intermediate state = %d, want 1", config.maxLabelsPerState)
	}
}

func TestPlanLabelDominanceKeepsOnlyEarliestCompleteState(t *testing.T) {
	queue := &planQueue{maxLabelsPerState: 1}
	heap.Init(queue)
	best := newPlanBest()
	first := &planLabel{stop: 1, arrivalOffset: 10 * time.Minute, vehicleLegs: 1}
	if !pushPlanLabel(queue, best, first) {
		t.Fatal("first label was rejected")
	}
	if pushPlanLabel(queue, best, &planLabel{stop: 1, arrivalOffset: 11 * time.Minute, vehicleLegs: 1}) {
		t.Fatal("dominated later label was retained")
	}
	earlier := &planLabel{stop: 1, arrivalOffset: 9 * time.Minute, vehicleLegs: 1}
	if !pushPlanLabel(queue, best, earlier) || currentPlanLabel(queue, best, first) || !currentPlanLabel(queue, best, earlier) {
		t.Fatal("earlier label did not replace the previous state")
	}
	transferred := &planLabel{stop: 1, arrivalOffset: 12 * time.Minute, vehicleLegs: 1, walked: true, signature: 12345}
	if !pushPlanLabel(queue, best, transferred) {
		t.Fatal("transfer-constrained state was incorrectly dominated")
	}
}

func TestPlanStateOnlyKeepsIncomingJourneyForRestrictedTransfers(t *testing.T) {
	data := newGraphData()
	data.Stops = make([]stopRecord, 2)
	data.IncomingJourneyStateStops = []bool{false, true}
	queue := &planQueue{data: data, maxLabelsPerState: 1}
	heap.Init(queue)

	unrestricted := newPlanBest()
	if !pushPlanLabel(queue, unrestricted, &planLabel{stop: 0, arrivalOffset: 0, lastJourney: 1, hasLastJourney: true}) {
		t.Fatal("first unrestricted arrival was rejected")
	}
	if pushPlanLabel(queue, unrestricted, &planLabel{stop: 0, arrivalOffset: 0, lastJourney: 2, hasLastJourney: true}) {
		t.Fatal("incoming journey unnecessarily split an unrestricted stop state")
	}

	restricted := newPlanBest()
	if !pushPlanLabel(queue, restricted, &planLabel{stop: 1, arrivalOffset: 0, lastJourney: 1, hasLastJourney: true}) ||
		!pushPlanLabel(queue, restricted, &planLabel{stop: 1, arrivalOffset: 0, lastJourney: 2, hasLastJourney: true}) {
		t.Fatal("route-restricted stop did not retain distinct incoming journeys")
	}
}

func TestIncomingJourneyStateFollowsPlatformAliasesToRestrictedTransfer(t *testing.T) {
	graph := New(nil, Config{Enabled: true})
	data := graph.current.Load()
	if err := data.loadTopology(context.Background(), planningTopologyLoader{
		stops: []*ctdf.Stop{
			{PrimaryIdentifier: "arrival"},
			{PrimaryIdentifier: "station"},
			{PrimaryIdentifier: "platform"},
			{PrimaryIdentifier: "destination"},
		},
		transfers: []*ctdf.StopTransfer{
			{FromStopRef: "arrival", ToStopRef: "station", Type: ctdf.StopTransferTypeSameStopGroup, TotalDurationSeconds: 30},
			{FromStopRef: "station", ToStopRef: "platform", Type: ctdf.StopTransferTypePlatformAlias, TotalDurationSeconds: 30},
			{FromStopRef: "platform", ToStopRef: "destination", Type: ctdf.StopTransferTypeTimed, FromRouteRef: "incoming", TotalDurationSeconds: 60},
		},
	}); err != nil {
		t.Fatal(err)
	}
	for _, identifier := range []string{"arrival", "station", "platform"} {
		stop, exists := data.stopIndex(identifier)
		if !exists || !data.IncomingJourneyStateStops[stop] {
			t.Fatalf("incoming journey state was not retained at %s", identifier)
		}
	}
	destination, exists := data.stopIndex("destination")
	if !exists || data.IncomingJourneyStateStops[destination] {
		t.Fatal("unrelated destination unnecessarily retained incoming journey state")
	}
}

func TestGraphSimpleRouteIsNotStarvedByIncomingJourneyStates(t *testing.T) {
	serviceDate := time.Date(2026, 8, 16, 0, 0, 0, 0, time.UTC)
	graph := New(nil, Config{Enabled: true})
	data := graph.current.Load()
	if err := data.loadTopology(context.Background(), planningTopologyLoader{stops: []*ctdf.Stop{
		{PrimaryIdentifier: "origin", Location: &ctdf.Location{Coordinates: []float64{0, 52}}},
		{PrimaryIdentifier: "station", Location: &ctdf.Location{Coordinates: []float64{0.1, 52}}},
		{PrimaryIdentifier: "distractor", Location: &ctdf.Location{Coordinates: []float64{0.99, 52}}},
		{PrimaryIdentifier: "distractor-2", Location: &ctdf.Location{Coordinates: []float64{0.995, 52}}},
		{PrimaryIdentifier: "distractor-3", Location: &ctdf.Location{Coordinates: []float64{0.997, 52}}},
		{PrimaryIdentifier: "destination", Location: &ctdf.Location{Coordinates: []float64{1, 52}}},
	}}); err != nil {
		t.Fatal(err)
	}
	day := makeDayKey(serviceDate)
	data.addJourney(day, &ctdf.Journey{PrimaryIdentifier: "access-bus", Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{
		OriginStopRef: "origin", DestinationStopRef: "station",
		OriginDepartureTime: serviceTime(9 * 3600), DestinationArrivalTime: serviceTime(9*3600 + 20*60),
	})})
	data.addJourney(day, &ctdf.Journey{PrimaryIdentifier: "destination-train", Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{
		OriginStopRef: "station", DestinationStopRef: "destination",
		OriginDepartureTime: serviceTime(9*3600 + 30*60), DestinationArrivalTime: serviceTime(10*3600 + 30*60),
	})})
	for index := 0; index < 20; index++ {
		data.addJourney(day, &ctdf.Journey{PrimaryIdentifier: fmt.Sprintf("distractor-arrival-%d", index), Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{
			OriginStopRef: "origin", DestinationStopRef: "distractor",
			OriginDepartureTime: serviceTime(8*3600 + 55*60), DestinationArrivalTime: serviceTime(9*3600 + 60),
		})})
	}
	for index, leg := range [][2]string{{"distractor", "distractor-2"}, {"distractor-2", "distractor-3"}, {"distractor-3", "destination"}} {
		data.addJourney(day, &ctdf.Journey{PrimaryIdentifier: fmt.Sprintf("late-connection-%d", index), Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{
			OriginStopRef: leg[0], DestinationStopRef: leg[1],
			OriginDepartureTime: serviceTime(int32((11 + index) * 3600)), DestinationArrivalTime: serviceTime(int32((11+index)*3600 + 30*60)),
		})})
	}
	data.completeScan([]time.Time{serviceDate})

	for _, count := range []int{1, 5} {
		result, err := graph.Plan(context.Background(), PlanRequest{
			OriginRefs: []string{"origin"}, DestinationRefs: []string{"destination"},
			StartDateTime: serviceDate.Add(8*time.Hour + 50*time.Minute), Count: count, MaxChanges: 3,
			MaxExpandedLabels: 8, MaxSearchDurationMillis: 1000,
		})
		if err != nil {
			t.Fatal(err)
		}
		foundSimple := false
		for _, plan := range result.Plans {
			if len(plan.Legs) == 2 && plan.Legs[0].JourneyRef == "access-bus" {
				foundSimple = true
				break
			}
		}
		if !foundSimple {
			t.Fatalf("simple access route was starved for count %d: %#v", count, result)
		}
	}
}

func TestGraphReturnsRequestedDirectAlternatives(t *testing.T) {
	serviceDate := time.Date(2026, 8, 14, 0, 0, 0, 0, time.UTC)
	graph := New(nil, Config{Enabled: true})
	data := graph.current.Load()
	if err := data.loadTopology(context.Background(), planningTopologyLoader{stops: []*ctdf.Stop{
		{PrimaryIdentifier: "origin"}, {PrimaryIdentifier: "destination"},
	}}); err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 3; index++ {
		departure := int32(10*3600 + index*10*60)
		data.addJourney(makeDayKey(serviceDate), &ctdf.Journey{
			PrimaryIdentifier: "journey-" + string(rune('a'+index)),
			Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{
				OriginStopRef: "origin", DestinationStopRef: "destination",
				OriginDepartureTime: serviceTime(departure), DestinationArrivalTime: serviceTime(departure + 30*60),
			}),
		})
	}
	data.completeScan([]time.Time{serviceDate})

	result, err := graph.Plan(context.Background(), PlanRequest{
		OriginRefs: []string{"origin"}, DestinationRefs: []string{"destination"},
		StartDateTime: serviceDate.Add(9 * time.Hour), Count: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Plans) != 3 || result.SearchTruncated {
		t.Fatalf("result = %#v, want three complete alternatives", result)
	}
}

func TestGraphReturnsPartialAlternativesWhenBudgetEnds(t *testing.T) {
	serviceDate := time.Date(2026, 8, 14, 0, 0, 0, 0, time.UTC)
	graph := New(nil, Config{Enabled: true})
	data := graph.current.Load()
	if err := data.loadTopology(context.Background(), planningTopologyLoader{stops: []*ctdf.Stop{
		{PrimaryIdentifier: "origin"}, {PrimaryIdentifier: "destination"},
	}}); err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 5; index++ {
		departure := int32(10*3600 + index*10*60)
		data.addJourney(makeDayKey(serviceDate), &ctdf.Journey{PrimaryIdentifier: fmt.Sprintf("journey-%d", index), Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{
			OriginStopRef: "origin", DestinationStopRef: "destination",
			OriginDepartureTime: serviceTime(departure), DestinationArrivalTime: serviceTime(departure + 30*60),
		})})
	}
	data.completeScan([]time.Time{serviceDate})

	result, err := graph.Plan(context.Background(), PlanRequest{
		OriginRefs: []string{"origin"}, DestinationRefs: []string{"destination"},
		StartDateTime: serviceDate.Add(9 * time.Hour), Count: 5, MaxExpandedLabels: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Plans) == 0 || !result.SearchTruncated || result.SearchTruncatedReason != "expanded_label_budget" {
		t.Fatalf("partial result = %#v", result)
	}
}

func TestGraphSearchesLowestVehicleLegRoundBeforeWiderCorridors(t *testing.T) {
	serviceDate := time.Date(2026, 8, 14, 0, 0, 0, 0, time.UTC)
	stops := []*ctdf.Stop{{PrimaryIdentifier: "origin"}, {PrimaryIdentifier: "destination"}}
	for index := 0; index < 20; index++ {
		stops = append(stops,
			&ctdf.Stop{PrimaryIdentifier: fmt.Sprintf("a-%d", index)},
			&ctdf.Stop{PrimaryIdentifier: fmt.Sprintf("b-%d", index)},
			&ctdf.Stop{PrimaryIdentifier: fmt.Sprintf("c-%d", index)},
		)
	}
	graph := New(nil, Config{Enabled: true})
	data := graph.current.Load()
	if err := data.loadTopology(context.Background(), planningTopologyLoader{stops: stops}); err != nil {
		t.Fatal(err)
	}
	day := makeDayKey(serviceDate)
	data.addJourney(day, &ctdf.Journey{PrimaryIdentifier: "direct", Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{
		OriginStopRef: "origin", DestinationStopRef: "destination",
		OriginDepartureTime: serviceTime(10 * 3600), DestinationArrivalTime: serviceTime(12 * 3600),
	})})
	for index := 0; index < 20; index++ {
		refs := []string{"origin", fmt.Sprintf("a-%d", index), fmt.Sprintf("b-%d", index), fmt.Sprintf("c-%d", index), "destination"}
		for leg := 0; leg < 4; leg++ {
			departure := int32(9*3600 + index*60 + leg*120)
			data.addJourney(day, &ctdf.Journey{PrimaryIdentifier: fmt.Sprintf("distractor-%d-%d", index, leg), Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{
				OriginStopRef: refs[leg], DestinationStopRef: refs[leg+1],
				OriginDepartureTime: serviceTime(departure), DestinationArrivalTime: serviceTime(departure + 60),
			})})
		}
	}
	data.completeScan([]time.Time{serviceDate})

	result, err := graph.Plan(context.Background(), PlanRequest{
		OriginRefs: []string{"origin"}, DestinationRefs: []string{"destination"},
		StartDateTime: serviceDate.Add(8 * time.Hour), Count: 1, MaxChanges: 3, MaxExpandedLabels: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Plans) != 1 || result.Plans[0].Legs[0].JourneyRef != "direct" || result.SearchTruncated {
		t.Fatalf("iterative round result = %#v", result)
	}
}

func TestGraphResultCountOnlyWidensDestinationPatterns(t *testing.T) {
	serviceDate := time.Date(2026, 8, 14, 0, 0, 0, 0, time.UTC)
	graph := New(nil, Config{Enabled: true})
	data := graph.current.Load()
	if err := data.loadTopology(context.Background(), planningTopologyLoader{stops: []*ctdf.Stop{
		{PrimaryIdentifier: "origin"}, {PrimaryIdentifier: "interchange"}, {PrimaryIdentifier: "destination"},
	}}); err != nil {
		t.Fatal(err)
	}
	day := makeDayKey(serviceDate)
	for index := 0; index < 20; index++ {
		departure := int32(9*3600 + index*60)
		data.addJourney(day, &ctdf.Journey{PrimaryIdentifier: fmt.Sprintf("feeder-%02d", index), ServiceRef: "feeder", Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{
			OriginStopRef: "origin", DestinationStopRef: "interchange",
			OriginDepartureTime: serviceTime(departure), DestinationArrivalTime: serviceTime(departure + 10*60),
		})})
	}
	for index := 0; index < 5; index++ {
		departure := int32(10*3600 + index*10*60)
		data.addJourney(day, &ctdf.Journey{PrimaryIdentifier: fmt.Sprintf("final-%02d", index), ServiceRef: "final", Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{
			OriginStopRef: "interchange", DestinationStopRef: "destination",
			OriginDepartureTime: serviceTime(departure), DestinationArrivalTime: serviceTime(departure + 30*60),
		})})
	}
	data.completeScan([]time.Time{serviceDate})
	request := PlanRequest{
		OriginRefs: []string{"origin"}, DestinationRefs: []string{"destination"},
		StartDateTime: serviceDate.Add(8 * time.Hour), MaxChanges: 1,
	}
	request.Count = 1
	first, err := graph.Plan(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	request.Count = 5
	alternatives, err := graph.Plan(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Plans) != 1 || len(alternatives.Plans) != 5 {
		t.Fatalf("first = %#v, alternatives = %#v", first, alternatives)
	}
	if alternatives.ExpandedLabels > first.ExpandedLabels+5 {
		t.Fatalf("count widened intermediate frontier: first=%d alternatives=%d", first.ExpandedLabels, alternatives.ExpandedLabels)
	}
}

func TestGraphUsesPatternDepartureIndexAndHonoursExclusions(t *testing.T) {
	serviceDate := time.Date(2026, 8, 14, 0, 0, 0, 0, time.UTC)
	graph := New(nil, Config{Enabled: true})
	data := graph.current.Load()
	if err := data.loadTopology(context.Background(), planningTopologyLoader{stops: []*ctdf.Stop{
		{PrimaryIdentifier: "origin"}, {PrimaryIdentifier: "destination"},
	}}); err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 20; index++ {
		departure := int32(10*3600 + index*60)
		data.addJourney(makeDayKey(serviceDate), &ctdf.Journey{
			PrimaryIdentifier: fmt.Sprintf("journey-%02d", index),
			Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{
				OriginStopRef: "origin", DestinationStopRef: "destination",
				OriginDepartureTime: serviceTime(departure), DestinationArrivalTime: serviceTime(departure + 30*60),
			}),
		})
	}
	data.completeScan([]time.Time{serviceDate})

	originID := data.StopIDs["origin"]
	bucket := bucketKey{Day: makeDayKey(serviceDate), StopRef: originID}
	patternBucket, exists := data.DepartureBuckets[bucket]
	if !exists || patternBucket.GroupCount != 1 {
		t.Fatalf("departure pattern bucket = %#v, exists = %t, want one shared pattern", patternBucket, exists)
	}
	group := data.PatternDepartureGroups[patternBucket.GroupStart]
	if group.IndexCount != 20 || len(data.PatternIndexes8) != 20 {
		t.Fatalf("pattern departure group = %#v, indexes = %d, want 20", group, len(data.PatternIndexes8))
	}

	result, err := graph.Plan(context.Background(), PlanRequest{
		OriginRefs: []string{"origin"}, DestinationRefs: []string{"destination"},
		StartDateTime: serviceDate.Add(9 * time.Hour), Count: 1,
		ExcludedJourneyRefs: []string{"journey-00"},
		ExcludedRuns:        []DatedJourneyRef{{JourneyRef: "journey-01", ServiceDate: "2026-08-14"}, {JourneyRef: "journey-02", ServiceDate: "2026-08-15"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Plans) != 1 || result.Plans[0].Legs[0].JourneyRef != "journey-02" {
		t.Fatalf("excluded journey was not bypassed: %#v", result.Plans)
	}
}

func BenchmarkGraphPatternIndexedPlanner(b *testing.B) {
	for _, earliest := range []bool{false, true} {
		b.Run(fmt.Sprintf("earliest=%t", earliest), func(b *testing.B) { benchmarkPatternPlanner(b, earliest) })
	}
}

func benchmarkPatternPlanner(b *testing.B, earliest bool) {
	serviceDate := time.Date(2026, 8, 14, 0, 0, 0, 0, time.UTC)
	graph := New(nil, Config{Enabled: true})
	data := graph.current.Load()
	if err := data.loadTopology(context.Background(), planningTopologyLoader{stops: []*ctdf.Stop{
		{PrimaryIdentifier: "origin"}, {PrimaryIdentifier: "destination"},
	}}); err != nil {
		b.Fatal(err)
	}
	for index := 0; index < 5000; index++ {
		departure := int32(10*3600 + index*60)
		data.addJourney(makeDayKey(serviceDate), &ctdf.Journey{
			PrimaryIdentifier: fmt.Sprintf("journey-%04d", index), ServiceRef: "service",
			Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{
				OriginStopRef: "origin", DestinationStopRef: "destination",
				OriginDepartureTime: serviceTime(departure), DestinationArrivalTime: serviceTime(departure + 30*60),
			}),
		})
	}
	data.completeScan([]time.Time{serviceDate})
	request := PlanRequest{
		OriginRefs: []string{"origin"}, DestinationRefs: []string{"destination"},
		StartDateTime: serviceDate.Add(9 * time.Hour), Count: 3, EarliestArrival: earliest,
	}
	b.ResetTimer()
	for index := 0; index < b.N; index++ {
		result, err := graph.Plan(context.Background(), request)
		if err != nil || len(result.Plans) != 3 {
			b.Fatalf("plan result = %#v, err = %v", result, err)
		}
	}
}

func TestGraphCoordinatesAllowAccessInterchangeAndEgressWalks(t *testing.T) {
	serviceDate := time.Date(2026, 8, 14, 0, 0, 0, 0, time.UTC)
	graph := New(nil, Config{Enabled: true})
	data := graph.current.Load()
	if err := data.loadTopology(context.Background(), planningTopologyLoader{
		stops: []*ctdf.Stop{
			{PrimaryIdentifier: "access", Location: &ctdf.Location{Coordinates: []float64{0, 52}}},
			{PrimaryIdentifier: "arrival", Location: &ctdf.Location{Coordinates: []float64{0.1, 52}}},
			{PrimaryIdentifier: "departure", Location: &ctdf.Location{Coordinates: []float64{0.101, 52}}},
			{PrimaryIdentifier: "approach", Location: &ctdf.Location{Coordinates: []float64{0.2, 52}}},
		},
		transfers: []*ctdf.StopTransfer{{
			FromStopRef: "arrival", ToStopRef: "departure", Type: ctdf.StopTransferTypeNearbyWalk,
			DistanceMetres: 100, WalkDurationSeconds: 90, TotalDurationSeconds: 90,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	day := makeDayKey(serviceDate)
	data.addJourney(day, &ctdf.Journey{PrimaryIdentifier: "first", Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{
		OriginStopRef: "access", DestinationStopRef: "arrival",
		OriginDepartureTime: serviceTime(9 * 3600), DestinationArrivalTime: serviceTime(9*3600 + 20*60),
	})})
	data.addJourney(day, &ctdf.Journey{PrimaryIdentifier: "second", Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{
		OriginStopRef: "departure", DestinationStopRef: "approach",
		OriginDepartureTime: serviceTime(9*3600 + 30*60), DestinationArrivalTime: serviceTime(10 * 3600),
	})})
	data.completeScan([]time.Time{serviceDate})

	result, err := graph.Plan(context.Background(), PlanRequest{
		OriginLocation:      &PlanLocation{Longitude: 0, Latitude: 52},
		DestinationLocation: &PlanLocation{Longitude: 0.2005, Latitude: 52},
		StartDateTime:       serviceDate.Add(8 * time.Hour), Count: 1, MaxChanges: 1,
		MaxTransferDistanceMetres: 500, OriginLocationStopCount: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Plans) != 1 || len(result.Plans[0].Legs) != 5 {
		t.Fatalf("coordinate plan = %#v", result.Plans)
	}
	legs := result.Plans[0].Legs
	if legs[0].Type != ctdf.JourneyPlanRouteItemTypeTransfer || legs[2].TransferType != ctdf.StopTransferTypeNearbyWalk || legs[4].DestinationStopRef[:22] != "coordinate-destination" {
		t.Fatalf("access/interchange/egress legs = %#v", legs)
	}
}

func TestGraphCoordinateAccessCanTraversePlatformAlias(t *testing.T) {
	serviceDate := time.Date(2026, 8, 14, 0, 0, 0, 0, time.UTC)
	graph := New(nil, Config{Enabled: true})
	data := graph.current.Load()
	if err := data.loadTopology(context.Background(), planningTopologyLoader{
		stops: []*ctdf.Stop{
			{PrimaryIdentifier: "access", Location: &ctdf.Location{Coordinates: []float64{0, 52}}},
			{PrimaryIdentifier: "station", Location: &ctdf.Location{Coordinates: []float64{0.001, 52}}},
			{PrimaryIdentifier: "destination", Location: &ctdf.Location{Coordinates: []float64{0.1, 52}}},
		},
		transfers: []*ctdf.StopTransfer{{
			FromStopRef: "access", ToStopRef: "station", Type: ctdf.StopTransferTypePlatformAlias,
			DistanceMetres: 50, WalkDurationSeconds: 60, TotalDurationSeconds: 60,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	data.addJourney(makeDayKey(serviceDate), &ctdf.Journey{
		PrimaryIdentifier: "journey",
		Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{
			OriginStopRef: "station", DestinationStopRef: "destination",
			OriginDepartureTime: serviceTime(10 * 3600), DestinationArrivalTime: serviceTime(11 * 3600),
		}),
	})
	data.completeScan([]time.Time{serviceDate})

	result, err := graph.Plan(context.Background(), PlanRequest{
		OriginLocation: &PlanLocation{Longitude: 0, Latitude: 52}, DestinationRefs: []string{"destination"},
		StartDateTime: serviceDate.Add(9 * time.Hour), Count: 1,
		MaxTransferDistanceMetres: 80, OriginLocationStopCount: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Plans) != 1 || len(result.Plans[0].Legs) != 3 || result.Plans[0].Legs[1].TransferType != ctdf.StopTransferTypePlatformAlias {
		t.Fatalf("plans = %#v", result.Plans)
	}
}

func TestGraphAppliesRouteRestrictedTransfer(t *testing.T) {
	serviceDate := time.Date(2026, 8, 14, 0, 0, 0, 0, time.UTC)
	graph := New(nil, Config{Enabled: true})
	data := graph.current.Load()
	if err := data.loadTopology(context.Background(), planningTopologyLoader{
		stops: []*ctdf.Stop{{PrimaryIdentifier: "origin"}, {PrimaryIdentifier: "arrival"}, {PrimaryIdentifier: "departure"}, {PrimaryIdentifier: "destination"}},
		transfers: []*ctdf.StopTransfer{{
			FromStopRef: "arrival", ToStopRef: "departure", Type: ctdf.StopTransferTypeTimed,
			FromRouteRef: "service-in", ToRouteRef: "service-out", TotalDurationSeconds: 120,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	data.addJourney(makeDayKey(serviceDate), &ctdf.Journey{PrimaryIdentifier: "in", ServiceRef: "service-in", Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{
		OriginStopRef: "origin", DestinationStopRef: "arrival", OriginDepartureTime: serviceTime(9 * 3600), DestinationArrivalTime: serviceTime(9*3600 + 30*60),
	})})
	data.addJourney(makeDayKey(serviceDate), &ctdf.Journey{PrimaryIdentifier: "out", ServiceRef: "service-out", Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{
		OriginStopRef: "departure", DestinationStopRef: "destination", OriginDepartureTime: serviceTime(10 * 3600), DestinationArrivalTime: serviceTime(11 * 3600),
	})})
	data.completeScan([]time.Time{serviceDate})

	result, err := graph.Plan(context.Background(), PlanRequest{
		OriginRefs: []string{"origin"}, DestinationRefs: []string{"destination"}, StartDateTime: serviceDate.Add(8 * time.Hour), Count: 1, MaxChanges: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Plans) != 1 || len(result.Plans[0].Legs) != 3 {
		t.Fatalf("plans = %#v", result.Plans)
	}
}

func TestPlanQueuePrioritisesAdmissibleDestinationEstimate(t *testing.T) {
	data := newGraphData()
	data.Stops = []stopRecord{
		{Longitude: 0, Latitude: 52, HasLocation: true},
		{Longitude: 1.99, Latitude: 52, HasLocation: true},
		{Longitude: 2, Latitude: 52, HasLocation: true},
	}
	base := time.Date(2026, 8, 13, 10, 0, 0, 0, time.UTC)
	queue := newPlanQueue(data, base, map[uint32]bool{2: true})
	heap.Init(queue)
	heap.Push(queue, &planLabel{stop: 0, arrivalOffset: 0})
	heap.Push(queue, &planLabel{stop: 1, arrivalOffset: 10 * time.Minute})
	if got := heap.Pop(queue).(*planLabel).stop; got != 1 {
		t.Fatalf("first stop = %d, want destination-directed stop 1", got)
	}
}

func TestPlanQueuePrioritisesUsefulLowChangeRoute(t *testing.T) {
	queue := &planQueue{}
	heap.Init(queue)
	heap.Push(queue, &planLabel{stop: 0, arrivalOffset: 0, vehicleLegs: 3})
	heap.Push(queue, &planLabel{stop: 1, arrivalOffset: 3 * time.Minute, vehicleLegs: 1})
	if got := heap.Pop(queue).(*planLabel).stop; got != 1 {
		t.Fatalf("first stop = %d, want lower-change route", got)
	}
}

type planningTopologyLoader struct {
	stops     []*ctdf.Stop
	transfers []*ctdf.StopTransfer
}

func (loader planningTopologyLoader) ScanStops(_ context.Context, visit func(*ctdf.Stop) error) error {
	for _, stop := range loader.stops {
		if err := visit(stop); err != nil {
			return err
		}
	}
	return nil
}

func (loader planningTopologyLoader) ScanTransfers(_ context.Context, visit func(*ctdf.StopTransfer) error) error {
	for _, transfer := range loader.transfers {
		if err := visit(transfer); err != nil {
			return err
		}
	}
	return nil
}

func TestGraphPlansJourneyAndFinalTransferEntirelyInMemory(t *testing.T) {
	serviceDate := time.Date(2026, 8, 12, 0, 0, 0, 0, time.UTC)
	loader := planningTopologyLoader{
		stops: []*ctdf.Stop{
			{PrimaryIdentifier: "origin", OtherIdentifiers: []string{"origin-alias"}, Location: &ctdf.Location{Coordinates: []float64{0, 52}}},
			{PrimaryIdentifier: "middle", OtherIdentifiers: []string{"middle-alias"}, Location: &ctdf.Location{Coordinates: []float64{0.05, 52}}},
			{PrimaryIdentifier: "approach", OtherIdentifiers: []string{"approach-alias"}, Location: &ctdf.Location{Coordinates: []float64{0.1, 52}}},
			{PrimaryIdentifier: "destination", Location: &ctdf.Location{Coordinates: []float64{0.101, 52}}},
		},
		transfers: []*ctdf.StopTransfer{{FromStopRef: "approach", ToStopRef: "destination", Type: ctdf.StopTransferTypeNearbyWalk, DistanceMetres: 100, WalkDurationSeconds: 80, TotalDurationSeconds: 80}},
	}
	graph := New(nil, Config{Enabled: true})
	data := graph.current.Load()
	if err := data.loadTopology(context.Background(), loader); err != nil {
		t.Fatal(err)
	}
	data.addJourney(makeDayKey(serviceDate), &ctdf.Journey{
		PrimaryIdentifier: "journey-1",
		Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{
			OriginStopRef: "origin-alias", DestinationStopRef: "middle-alias",
			OriginDepartureTime: serviceTime(10*3600 + 5*60), DestinationArrivalTime: serviceTime(10*3600 + 15*60),
		}, &ctdf.JourneyPathItem{
			OriginStopRef: "middle-alias", DestinationStopRef: "approach-alias",
			OriginDepartureTime: serviceTime(10*3600 + 15*60), DestinationArrivalTime: serviceTime(10*3600 + 25*60),
		}),
	})
	data.completeScan([]time.Time{serviceDate})

	result, err := graph.Plan(context.Background(), PlanRequest{OriginRefs: []string{"origin"}, DestinationRefs: []string{"destination"}, StartDateTime: serviceDate.Add(10 * time.Hour), Count: 1})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if len(result.Plans) != 1 || len(result.Plans[0].Legs) != 2 {
		t.Fatalf("plans = %#v", result.Plans)
	}
	if result.Plans[0].Legs[0].JourneyRef != "journey-1" || result.Plans[0].Legs[1].TransferType != ctdf.StopTransferTypeNearbyWalk {
		t.Fatalf("legs = %#v", result.Plans[0].Legs)
	}
}

func TestStaticCorridorFindsUpstreamRideAndTransferLinks(t *testing.T) {
	serviceDate := time.Date(2026, 8, 12, 0, 0, 0, 0, time.UTC)
	loader := planningTopologyLoader{
		stops: []*ctdf.Stop{
			{PrimaryIdentifier: "origin"},
			{PrimaryIdentifier: "approach"},
			{PrimaryIdentifier: "destination"},
			{PrimaryIdentifier: "unrelated"},
		},
		transfers: []*ctdf.StopTransfer{{FromStopRef: "approach", ToStopRef: "destination", Type: ctdf.StopTransferTypeNearbyWalk, TotalDurationSeconds: 60}},
	}
	graph := New(nil, Config{Enabled: true})
	data := graph.current.Load()
	if err := data.loadTopology(context.Background(), loader); err != nil {
		t.Fatal(err)
	}
	data.addJourney(makeDayKey(serviceDate), &ctdf.Journey{PrimaryIdentifier: "journey-1", Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{OriginStopRef: "origin", DestinationStopRef: "approach", OriginDepartureTime: serviceTime(3600), DestinationArrivalTime: serviceTime(4200)})})
	data.completeScan([]time.Time{serviceDate})
	destination, _ := data.stopIndex("destination")
	origin, _ := data.stopIndex("origin")
	approach, _ := data.stopIndex("approach")
	unrelated, _ := data.stopIndex("unrelated")
	corridor := data.planCorridor(map[uint32]bool{destination: true}, 2)
	if corridor[destination] != 0 || corridor[approach] != 0 || corridor[origin] != 1 {
		t.Fatalf("corridor rides destination=%d approach=%d origin=%d", corridor[destination], corridor[approach], corridor[origin])
	}
	if corridor[unrelated] != unreachableCorridorRides {
		t.Fatalf("unrelated stop rides = %d", corridor[unrelated])
	}
	if cached := data.planCorridor(map[uint32]bool{destination: true}, 2); len(cached) == 0 || &cached[0] != &corridor[0] {
		t.Fatal("destination corridor was not cached")
	}
	if lower := data.planCorridor(map[uint32]bool{destination: true}, 1); len(lower) == 0 || &lower[0] != &corridor[0] {
		t.Fatal("smaller vehicle-leg bound did not reuse cached destination corridor")
	}
}

func TestStaticCorridorDeduplicatesIdenticalStopPatterns(t *testing.T) {
	serviceDate := time.Date(2026, 8, 12, 0, 0, 0, 0, time.UTC)
	loader := planningTopologyLoader{stops: []*ctdf.Stop{
		{PrimaryIdentifier: "origin"},
		{PrimaryIdentifier: "middle"},
		{PrimaryIdentifier: "destination"},
	}}
	graph := New(nil, Config{Enabled: true})
	data := graph.current.Load()
	if err := data.loadTopology(context.Background(), loader); err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 2; index++ {
		data.addJourney(makeDayKey(serviceDate), &ctdf.Journey{
			PrimaryIdentifier: fmt.Sprintf("journey-%d", index),
			Calls:             ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{OriginStopRef: "origin", DestinationStopRef: "middle", OriginDepartureTime: serviceTime(3600 + int32(index*600)), DestinationArrivalTime: serviceTime(3900 + int32(index*600))}, &ctdf.JourneyPathItem{OriginStopRef: "middle", DestinationStopRef: "destination", OriginDepartureTime: serviceTime(3960 + int32(index*600)), DestinationArrivalTime: serviceTime(4260 + int32(index*600))}),
		})
	}
	data.completeScan([]time.Time{serviceDate})
	if len(data.StaticPatterns) != 1 || len(data.StaticPatternStops) != 3 || len(data.ArrivalPatterns) != 2 {
		t.Fatalf("patterns=%d stops=%d arrivals=%d", len(data.StaticPatterns), len(data.StaticPatternStops), len(data.ArrivalPatterns))
	}
}

func TestGraphCoordinateOriginUsesSpatialStopIndex(t *testing.T) {
	serviceDate := time.Date(2026, 8, 12, 0, 0, 0, 0, time.UTC)
	loader := planningTopologyLoader{stops: []*ctdf.Stop{
		{PrimaryIdentifier: "nearby", Location: &ctdf.Location{Coordinates: []float64{0, 52}}},
		{PrimaryIdentifier: "destination", Location: &ctdf.Location{Coordinates: []float64{0.01, 52}}},
	}}
	graph := New(nil, Config{Enabled: true})
	data := graph.current.Load()
	if err := data.loadTopology(context.Background(), loader); err != nil {
		t.Fatal(err)
	}
	data.addJourney(makeDayKey(serviceDate), &ctdf.Journey{PrimaryIdentifier: "journey-1", Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{OriginStopRef: "nearby", DestinationStopRef: "destination", OriginDepartureTime: serviceTime(3600), DestinationArrivalTime: serviceTime(4200)})})
	data.completeScan([]time.Time{serviceDate})
	result, err := graph.Plan(context.Background(), PlanRequest{OriginLocation: &PlanLocation{Longitude: 0.0001, Latitude: 52}, DestinationRefs: []string{"destination"}, StartDateTime: serviceDate.Add(30 * time.Minute), Count: 1, MaxTransferDistanceMetres: 200})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Plans) != 1 || len(result.Plans[0].Legs) != 2 || result.Plans[0].Legs[0].Type != ctdf.JourneyPlanRouteItemTypeTransfer {
		t.Fatalf("plans = %#v", result.Plans)
	}
}

func TestGraphDoesNotTreatStopTransfersAsWalkingNetwork(t *testing.T) {
	serviceDate := time.Date(2026, 8, 12, 0, 0, 0, 0, time.UTC)
	loader := planningTopologyLoader{
		stops: []*ctdf.Stop{
			{PrimaryIdentifier: "origin"},
			{PrimaryIdentifier: "middle"},
			{PrimaryIdentifier: "destination"},
		},
		transfers: []*ctdf.StopTransfer{
			{FromStopRef: "origin", ToStopRef: "middle", Type: ctdf.StopTransferTypeNearbyWalk, TotalDurationSeconds: 60},
			{FromStopRef: "middle", ToStopRef: "destination", Type: ctdf.StopTransferTypeNearbyWalk, TotalDurationSeconds: 60},
		},
	}
	graph := New(nil, Config{Enabled: true})
	data := graph.current.Load()
	if err := data.loadTopology(context.Background(), loader); err != nil {
		t.Fatal(err)
	}
	data.completeScan([]time.Time{serviceDate})
	result, err := graph.Plan(context.Background(), PlanRequest{OriginRefs: []string{"origin"}, DestinationRefs: []string{"destination"}, StartDateTime: serviceDate, Count: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Plans) != 0 {
		t.Fatalf("transfer chain was returned as a journey: %#v", result.Plans)
	}
}

func TestPlanClientUsesJourneyGraphEndpoint(t *testing.T) {
	serviceDate := time.Date(2026, 8, 12, 0, 0, 0, 0, time.UTC)
	graph := New(nil, Config{Enabled: true})
	data := graph.current.Load()
	if err := data.loadTopology(context.Background(), planningTopologyLoader{stops: []*ctdf.Stop{
		{PrimaryIdentifier: "origin"}, {PrimaryIdentifier: "destination"},
	}}); err != nil {
		t.Fatal(err)
	}
	data.addJourney(makeDayKey(serviceDate), &ctdf.Journey{PrimaryIdentifier: "journey-1", Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{OriginStopRef: "origin", DestinationStopRef: "destination", OriginDepartureTime: serviceTime(3600), DestinationArrivalTime: serviceTime(4200)})})
	data.completeScan([]time.Time{serviceDate})
	client := NewClient("http://journey-graph", &http.Client{Transport: handlerTransport{handler: NewServer(graph).Handler()}})
	result, err := client.Plan(context.Background(), PlanRequest{OriginRefs: []string{"origin"}, DestinationRefs: []string{"destination"}, StartDateTime: serviceDate.Add(30 * time.Minute), Count: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Plans) != 1 || result.Plans[0].Legs[0].JourneyRef != "journey-1" {
		t.Fatalf("result = %#v", result)
	}
}

func TestNormalizePlanConfigClampsUpperBounds(t *testing.T) {
	config := normalizePlanConfig(PlanRequest{
		Count:                     100,
		MaxChanges:                999,
		MaxJourneyDurationSeconds: 9999999,
		MaxTransferDistanceMetres: 9999999,
		OriginLocationStopCount:   9999,
		MaxExpandedLabels:         99999999,
		MaxSearchDurationMillis:   99999999,
	})
	if config.count != 20 || config.maxVehicleLegs != maxPlanMaxChanges+1 || config.maxDuration != maxPlanDuration ||
		config.maxTransferDistance != maxPlanTransferDistance || config.originStops != maxPlanOriginStops ||
		config.maxExpandedLabels != maxPlanExpandedLabels || config.maxSearchDuration != maxPlanSearchDuration {
		t.Fatalf("unexpected clamped config: %#v", config)
	}
}

func TestGraphEarliestArrivalWithOneResultConsidersTransfers(t *testing.T) {
	day := time.Date(2026, 8, 14, 0, 0, 0, 0, time.UTC)
	graph := New(nil, Config{Enabled: true})
	data := graph.current.Load()
	if err := data.loadTopology(context.Background(), planningTopologyLoader{stops: []*ctdf.Stop{
		{PrimaryIdentifier: "origin"}, {PrimaryIdentifier: "hub"}, {PrimaryIdentifier: "destination"},
	}}); err != nil {
		t.Fatal(err)
	}
	addTrip := func(ref, from, to string, departure, arrival int32) {
		data.addJourney(makeDayKey(day), &ctdf.Journey{
			PrimaryIdentifier: ref,
			Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{
				OriginStopRef: from, DestinationStopRef: to,
				OriginDepartureTime: serviceTime(departure * 60), DestinationArrivalTime: serviceTime(arrival * 60),
			}),
		})
	}
	// The connection is seven minutes earlier, less than the 12-minute
	// recommended-mode leg penalty, so both round and priority changes matter.
	addTrip("direct", "origin", "destination", 18*60+10, 19*60+7)
	addTrip("slow-feeder", "origin", "hub", 18*60+1, 18*60+50)
	addTrip("feeder", "origin", "hub", 18*60+5, 18*60+20)
	addTrip("onward", "hub", "destination", 18*60+35, 19*60)
	data.completeScan([]time.Time{day})

	for _, tc := range []struct {
		name              string
		earliest          bool
		count, maxChanges int
		firstRef          string
	}{
		{"recommended retains direct preference", false, 1, 1, "direct"},
		{"earliest with count one returns the connection", true, 1, 1, "feeder"},
		{"earliest with alternatives also returns the connection first", true, 2, 1, "feeder"},
		{"earliest still honours direct only", true, 1, 0, "direct"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := graph.Plan(context.Background(), PlanRequest{
				OriginRefs: []string{"origin"}, DestinationRefs: []string{"destination"},
				StartDateTime: day.Add(18 * time.Hour), Count: tc.count, MaxChanges: tc.maxChanges,
				EarliestArrival: tc.earliest,
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(result.Plans) != tc.count || len(result.Plans[0].Legs) == 0 || result.Plans[0].Legs[0].JourneyRef != tc.firstRef || result.SearchTruncated {
				t.Fatalf("plans = %#v, want %d plans starting with %s", result, tc.count, tc.firstRef)
			}
		})
	}
}

func TestGraphEarliestArrivalIncludesCoordinateEgress(t *testing.T) {
	day := time.Date(2026, 8, 14, 0, 0, 0, 0, time.UTC)
	graph := New(nil, Config{Enabled: true})
	data := graph.current.Load()
	if err := data.loadTopology(context.Background(), planningTopologyLoader{stops: []*ctdf.Stop{
		{PrimaryIdentifier: "origin"},
		{PrimaryIdentifier: "long-walk", Location: &ctdf.Location{Coordinates: []float64{0.19, 52}}},
		{PrimaryIdentifier: "short-walk", Location: &ctdf.Location{Coordinates: []float64{0.1999, 52}}},
	}}); err != nil {
		t.Fatal(err)
	}
	for i, stop := range []string{"long-walk", "short-walk"} {
		data.addJourney(makeDayKey(day), &ctdf.Journey{
			PrimaryIdentifier: stop,
			Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{
				OriginStopRef: "origin", DestinationStopRef: stop,
				OriginDepartureTime: serviceTime(18 * 3600), DestinationArrivalTime: serviceTime(18*3600 + 600 + int32(i)*120),
			}),
		})
	}
	data.completeScan([]time.Time{day})

	result, err := graph.Plan(context.Background(), PlanRequest{
		OriginRefs: []string{"origin"}, DestinationLocation: &PlanLocation{Longitude: 0.2, Latitude: 52},
		StartDateTime: day.Add(18 * time.Hour), Count: 1, EarliestArrival: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Plans) != 1 || len(result.Plans[0].Legs) != 2 || result.Plans[0].Legs[0].JourneyRef != "short-walk" || result.SearchTruncated {
		t.Fatalf("plans = %#v, want short final walk", result)
	}
}

func TestGraphEarliestArrivalLooksPastFirstDepartureOnSamePattern(t *testing.T) {
	day := time.Date(2026, 8, 14, 0, 0, 0, 0, time.UTC)
	graph := New(nil, Config{Enabled: true})
	data := graph.current.Load()
	if err := data.loadTopology(context.Background(), planningTopologyLoader{stops: []*ctdf.Stop{
		{PrimaryIdentifier: "origin"}, {PrimaryIdentifier: "destination"},
	}}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id                 string
		departure, arrival int32
	}{
		{"slow", 18 * 60, 20 * 60},
		{"overtakes", 18*60 + 5, 19 * 60},
	} {
		data.addJourney(makeDayKey(day), &ctdf.Journey{
			PrimaryIdentifier: tc.id,
			Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{
				OriginStopRef: "origin", DestinationStopRef: "destination",
				OriginDepartureTime: serviceTime(tc.departure * 60), DestinationArrivalTime: serviceTime(tc.arrival * 60),
			}),
		})
	}
	data.completeScan([]time.Time{day})

	for _, count := range []int{1, 2} {
		result, err := graph.Plan(context.Background(), PlanRequest{
			OriginRefs: []string{"origin"}, DestinationRefs: []string{"destination"},
			StartDateTime: day.Add(18 * time.Hour), Count: count, EarliestArrival: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Plans) != count || result.Plans[0].Legs[0].JourneyRef != "overtakes" || result.SearchTruncated {
			t.Fatalf("count %d plans = %#v, want overtaking service first", count, result)
		}
	}
}

func BenchmarkMultiStopCorridor(b *testing.B) {
	const n = 100000
	d := newGraphData()
	d.StaticRoutingReady = true
	d.Stops = make([]stopRecord, n)
	d.ReverseTransferOffsets = make([]uint32, n+1)
	d.ArrivalPatternOffsets = make([]uint32, n+1)
	destinations := map[uint32]bool{1: true, 50: true, 100: true}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		d.planCorridor(destinations, 4)
	}
}

func TestPlannerSearchWindowAndOvertaking(t *testing.T) {
	day := time.Date(2026, 8, 14, 0, 0, 0, 0, time.UTC)
	graph := New(nil, Config{Enabled: true})
	d := graph.current.Load()
	if err := d.loadTopology(context.Background(), planningTopologyLoader{stops: []*ctdf.Stop{
		{PrimaryIdentifier: "a", Location: &ctdf.Location{Coordinates: []float64{2, 0}}},
		{PrimaryIdentifier: "b", Location: &ctdf.Location{Coordinates: []float64{1, 52}}},
		{PrimaryIdentifier: "c"},
	}}); err != nil {
		t.Fatal(err)
	}
	add := func(id, from, to string, dep, arr int32) {
		d.addJourney(makeDayKey(day), &ctdf.Journey{PrimaryIdentifier: id, Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{OriginStopRef: from, DestinationStopRef: to, OriginDepartureTime: serviceTime(18*3600 + dep*60), DestinationArrivalTime: serviceTime(18*3600 + arr*60)})})
	}
	for i := int32(0); i < 20; i++ {
		add(fmt.Sprint("slow", i), "a", "b", i, 60+i)
	}
	add("fast", "a", "b", 20, 30)
	add("connection", "b", "c", 35, 45)
	d.completeScan([]time.Time{day})
	start := day.Add(18 * time.Hour)
	req := PlanRequest{OriginRefs: []string{"a"}, StartDateTime: start, Count: 1, EarliestArrival: true, MaxChanges: 1}
	plan := func() []Plan {
		t.Helper()
		result, err := graph.Plan(context.Background(), req)
		if err != nil || result.SearchTruncated {
			t.Fatalf("graph returned %+v, %v", result, err)
		}
		return result.Plans
	}
	for _, dest := range []string{"b", "c"} {
		req.DestinationRefs = []string{dest}
		for _, minutes := range []int{50, 90} {
			req.MaxJourneyDurationSeconds = minutes * 60
			if got := plan(); len(got) != 1 || got[0].Legs[0].JourneyRef != "fast" {
				t.Fatalf("to %s in %dm: %+v", dest, minutes, got)
			}
		}
	}
	req.DestinationRefs = nil
	req.DestinationLocation = &PlanLocation{Longitude: 1.01, Latitude: 52}
	req.MaxJourneyDurationSeconds = 61 * 60
	req.ExcludedJourneyRefs = []string{"fast"}
	for _, earliest := range []bool{false, true} {
		req.EarliestArrival = earliest
		if got := plan(); len(got) != 0 {
			t.Fatalf("final walk exceeded window: %+v", got)
		}
	}
	req.DestinationLocation = &PlanLocation{Longitude: 2, Latitude: 0}
	if got := plan(); len(got) != 1 || len(got[0].Legs) != 1 || !got[0].ArrivalTime.Equal(start) {
		t.Fatalf("zero-distance walk: %+v", got)
	}
}

func TestMultiStopCorridorCache(t *testing.T) {
	d := newGraphData()
	d.StaticRoutingReady = true
	d.Stops = make([]stopRecord, 3)
	d.ReverseTransferOffsets = make([]uint32, 4)
	d.ArrivalPatternOffsets = make([]uint32, 4)
	first := d.planCorridor(map[uint32]bool{0: true, 1: true}, 3)
	same := d.planCorridor(map[uint32]bool{1: true, 0: true}, 2)
	other := d.planCorridor(map[uint32]bool{0: true, 2: true}, 2)
	if &first[0] != &same[0] || other[1] != unreachableCorridorRides || other[2] != 0 {
		t.Fatal("corridor cache did not match exact destination set")
	}
}
