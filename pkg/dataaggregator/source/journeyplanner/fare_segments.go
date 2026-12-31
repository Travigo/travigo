package journeyplanner

import (
	"fmt"
	"iter"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
)

func planJourneyItems(plan ctdf.JourneyPlan) []ctdf.JourneyPlanRouteItem {
	journeyItems := make([]ctdf.JourneyPlanRouteItem, 0, 2)
	for _, item := range plan.RouteItems {
		if item.Journey != nil {
			journeyItems = append(journeyItems, item)
		}
	}
	return journeyItems
}

type effectiveFareSegment struct {
	returnTicket      bool
	inbound           bool
	firstLeg          int // zero-based index in the transit itinerary
	railThrough       bool
	item              ctdf.JourneyPlanRouteItem
	originalItems     []ctdf.JourneyPlanRouteItem
	coveredCalls      []*ctdf.JourneyCall
	operatorRefs      []string
	changeCallIndexes []int
	commonNetworks    []string
}

func buildEffectiveFareSegments(items []ctdf.JourneyPlanRouteItem, catalogues map[string]*fareCatalogue) ([]effectiveFareSegment, string) {
	if len(items) == 0 {
		return nil, "The itinerary has no fareable transit legs."
	}
	groups := [][]ctdf.JourneyPlanRouteItem{{items[0]}}
	for index := 1; index < len(items); index++ {
		joined, reason := fareLegsJoin(items[index-1], items[index], catalogues)
		if reason != "" {
			return nil, reason
		}
		if joined {
			groups[len(groups)-1] = append(groups[len(groups)-1], items[index])
		} else {
			groups = append(groups, []ctdf.JourneyPlanRouteItem{items[index]})
		}
	}

	segments := make([]effectiveFareSegment, 0, len(groups))
	for index, group := range groups {
		segment, reason := makeEffectiveFareSegment(group, index, catalogues)
		if reason != "" {
			return nil, reason
		}
		if len(segments) > 0 {
			prev := segments[len(segments)-1]
			segment.firstLeg = prev.firstLeg + len(prev.originalItems)
		}
		segments = append(segments, segment)
	}
	return segments, ""
}

func fareLegsJoin(from, to ctdf.JourneyPlanRouteItem, catalogues map[string]*fareCatalogue) (bool, string) {
	if from.Journey == nil || to.Journey == nil || from.Journey.DataSource == nil || to.Journey.DataSource == nil {
		return false, ""
	}
	fromCatalogue := catalogues[from.Journey.DataSource.DatasetID]
	toCatalogue := catalogues[to.Journey.DataSource.DatasetID]
	if fromCatalogue == nil || fromCatalogue != toCatalogue {
		if fromCatalogue != nil && len(fromCatalogue.effectiveJoins) > 0 {
			return false, "A fare join rule spans separate fare catalogues and cannot be resolved safely."
		}
		return false, ""
	}
	catalogue := fromCatalogue
	if len(catalogue.effectiveJoins) == 0 {
		return false, ""
	}
	fromNetworks := catalogue.serviceNetworks[from.Journey.ServiceRef]
	toNetworks := catalogue.serviceNetworks[to.Journey.ServiceRef]
	_, fromCall, _, _, fromOK := fareItemEndpointCalls(from)
	toCall, _, _, _, toOK := fareItemEndpointCalls(to)
	if !fromOK || !toOK || fromCall == nil || toCall == nil {
		return false, "A fare join could not resolve the transfer stop occurrences."
	}
	unresolved := false
	for _, join := range catalogue.effectiveJoins {
		if join.FromNetworkRef != "" {
			if len(fromNetworks) == 0 || len(toNetworks) == 0 {
				unresolved = true
				continue
			}
			if !containsFareRef(fromNetworks, join.FromNetworkRef) || !containsFareRef(toNetworks, join.ToNetworkRef) {
				continue
			}
		}
		if join.FromStopRef != "" {
			if fromCall.StopRef != join.FromStopRef || toCall.StopRef != join.ToStopRef {
				continue
			}
		} else if fromCall.StopRef == "" || toCall.StopRef == "" {
			unresolved = true
			continue
		} else if fromCall.StopRef != toCall.StopRef {
			continue
		}
		_, fromArrival := fareItemValidationTimes(from)
		toDeparture, _ := fareItemValidationTimes(to)
		if join.FromTimeframeRef != "" {
			matches, known := fareTimeframeMatches(join.FromTimeframeRef, fromArrival, from.Journey, fromCall, catalogue.timeframes, catalogue.stopTimezones)
			if !known {
				unresolved = true
				continue
			}
			if !matches {
				continue
			}
		}
		if join.ToTimeframeRef != "" {
			matches, known := fareTimeframeMatches(join.ToTimeframeRef, toDeparture, to.Journey, toCall, catalogue.timeframes, catalogue.stopTimezones)
			if !known {
				unresolved = true
				continue
			}
			if !matches {
				continue
			}
		}
		return true, ""
	}
	if unresolved {
		return false, "A fare join rule depends on missing network, stop, or timeframe data."
	}
	return false, ""
}

func makeEffectiveFareSegment(items []ctdf.JourneyPlanRouteItem, segmentIndex int, catalogues map[string]*fareCatalogue) (effectiveFareSegment, string) {
	segment := effectiveFareSegment{originalItems: append([]ctdf.JourneyPlanRouteItem(nil), items...)}
	if len(items) == 1 {
		segment.item = items[0]
		segment.coveredCalls = fareItemCoveredCalls(items[0])
		segment.operatorRefs = fareOperatorRefsForItems(items)
		return segment, ""
	}
	first, last := items[0], items[len(items)-1]
	if first.Journey == nil || last.Journey == nil {
		return effectiveFareSegment{}, "An effective fare leg is missing its source journey."
	}
	origin, _, _, _, originOK := fareItemEndpointCalls(first)
	_, destination, _, _, destinationOK := fareItemEndpointCalls(last)
	if !originOK || !destinationOK || origin == nil || destination == nil {
		return effectiveFareSegment{}, "An effective fare leg could not resolve its endpoint stop occurrences."
	}
	calls, changeCallIndexes, reason := joinedFareJourneyCalls(items)
	if reason != "" {
		return effectiveFareSegment{}, reason
	}

	journey := *first.Journey
	journey.Calls = calls
	journey.PrimaryIdentifier = fmt.Sprintf("fare-effective-%d-%s-%s", segmentIndex, first.Journey.PrimaryIdentifier, last.Journey.PrimaryIdentifier)
	operatorRefs := fareOperatorRefsForItems(items)
	journey.ServiceRef = first.Journey.ServiceRef
	journey.OperatorRef = first.Journey.OperatorRef
	journey.DepartureTime = origin.Departure
	journey.DepartureTimezone = first.Journey.DepartureTimezone
	if journey.DepartureTimezone == "" && origin.Stop != nil {
		journey.DepartureTimezone = origin.Stop.Timezone
	}
	servicesDiffer := false
	operatorsDiffer := false
	for _, routeItem := range items[1:] {
		if routeItem.Journey == nil {
			return effectiveFareSegment{}, "A joined fare leg is missing one of its source journeys."
		}
		servicesDiffer = servicesDiffer || routeItem.Journey.ServiceRef != first.Journey.ServiceRef
		operatorsDiffer = operatorsDiffer || routeItem.Journey.OperatorRef != first.Journey.OperatorRef
	}
	if servicesDiffer && effectiveFareHasRouteRules(items, catalogues) {
		return effectiveFareSegment{}, "A joined fare leg uses multiple routes, but the catalogue has route-specific rules."
	}
	if operatorsDiffer && effectiveFareHasOperatorRules(items, catalogues) {
		return effectiveFareSegment{}, "A joined fare leg uses multiple operators, but the catalogue has operator-specific rules."
	}

	if servicesDiffer {
		journey.ServiceRef = journey.PrimaryIdentifier
	}
	if operatorsDiffer {
		journey.OperatorRef = ""
	}
	firstCatalogue := catalogues[first.Journey.DataSource.DatasetID]
	if firstCatalogue != nil {
		if effectiveFareHasNetworkRules(items, catalogues) {
			for _, routeItem := range items {
				if len(firstCatalogue.serviceNetworks[routeItem.Journey.ServiceRef]) == 0 {
					return effectiveFareSegment{}, "A joined fare leg could not resolve the route networks required by fare rules."
				}
			}
		}
		if servicesDiffer {
			segment.commonNetworks = catalogueCommonNetworks(firstCatalogue, items)
		}
	}

	item := first
	item.Journey = &journey
	item.JourneyOriginStopIndex = 0
	item.JourneyDestinationStopIndex = len(calls) - 1
	item.OriginStopRef = origin.StopRef
	item.DestinationStopRef = destination.StopRef
	item.StartTime = first.StartTime
	item.ArrivalTime = last.ArrivalTime
	item.ScheduledStartTime, _ = fareItemValidationTimes(first)
	_, item.ScheduledArrivalTime = fareItemValidationTimes(last)
	segment.item = item
	segment.coveredCalls = fareItemCoveredCalls(item)
	segment.operatorRefs = operatorRefs
	segment.changeCallIndexes = changeCallIndexes
	return segment, ""
}

func fareOperatorRefsForItems(items []ctdf.JourneyPlanRouteItem) []string {
	refs := make([]string, 0, len(items))
	for _, item := range items {
		if item.Journey != nil && item.Journey.OperatorRef != "" && !containsFareRef(refs, item.Journey.OperatorRef) {
			refs = append(refs, item.Journey.OperatorRef)
		}
	}
	return refs
}

func joinedFareJourneyCalls(items []ctdf.JourneyPlanRouteItem) ([]ctdf.JourneyCall, []int, string) {
	calls := make([]ctdf.JourneyCall, 0)
	changeCallIndexes := make([]int, 0, len(items)-1)
	for itemIndex, item := range items {
		if item.Journey == nil {
			return nil, nil, "A joined fare leg is missing one of its source journeys."
		}
		start, end, ok := fareItemLegRange(item)
		if !ok {
			return nil, nil, "A joined fare leg could not resolve its covered path."
		}
		firstCallInItem := true
		for origin, destination := range fareLegCalls(item.Journey, start, end) {
			if len(calls) == 0 || calls[len(calls)-1].StopRef != origin.StopRef {
				current := *origin
				current.Start = false
				current.End = false
				calls = append(calls, current)
			} else {
				previous := &calls[len(calls)-1]
				previous.Departure = origin.Departure
				if previous.Departure.IsZero() {
					previous.Departure = origin.Arrival
				}
				previous.Outgoing = origin.Outgoing
				if previous.Stop == nil {
					previous.Stop = origin.Stop
				}
			}
			if itemIndex > 0 && firstCallInItem {
				changeCallIndexes = append(changeCallIndexes, len(calls)-1)
			}
			firstCallInItem = false
			current := *destination
			current.Start = false
			current.End = false
			calls = append(calls, current)
		}
	}
	if len(calls) < 2 {
		return nil, nil, "A joined fare leg does not contain at least two endpoint stop occurrences."
	}
	calls[0].Start = true
	calls[len(calls)-1].End = true
	calls[len(calls)-1].Outgoing = nil
	return calls, changeCallIndexes, ""
}

func catalogueCommonNetworks(catalogue *fareCatalogue, items []ctdf.JourneyPlanRouteItem) []string {
	if catalogue == nil || len(items) == 0 {
		return nil
	}
	common := catalogue.serviceNetworks[items[0].Journey.ServiceRef]
	for _, item := range items[1:] {
		networks := catalogue.serviceNetworks[item.Journey.ServiceRef]
		filtered := make([]string, 0, len(common))
		for _, network := range common {
			if containsFareRef(networks, network) {
				filtered = append(filtered, network)
			}
		}
		common = filtered
	}
	return common
}

func effectiveFareHasRouteRules(items []ctdf.JourneyPlanRouteItem, catalogues map[string]*fareCatalogue) bool {
	return effectiveFareHasRule(items, catalogues, func(rule ctdf.FareLegRule) bool {
		return rule.RouteRef != "" || len(rule.RouteRefs) > 0
	})
}

func effectiveFareHasOperatorRules(items []ctdf.JourneyPlanRouteItem, catalogues map[string]*fareCatalogue) bool {
	return effectiveFareHasRule(items, catalogues, func(rule ctdf.FareLegRule) bool {
		return rule.OperatorRef != "" || len(rule.OperatorRefs) > 0
	})
}

func effectiveFareHasNetworkRules(items []ctdf.JourneyPlanRouteItem, catalogues map[string]*fareCatalogue) bool {
	return effectiveFareHasRule(items, catalogues, func(rule ctdf.FareLegRule) bool { return rule.NetworkRef != "" })
}

func effectiveFareHasRule(items []ctdf.JourneyPlanRouteItem, catalogues map[string]*fareCatalogue, predicate func(ctdf.FareLegRule) bool) bool {
	for _, item := range items {
		if item.Journey == nil || item.Journey.DataSource == nil {
			continue
		}
		if catalogue := catalogues[item.Journey.DataSource.DatasetID]; catalogue != nil {
			for _, rule := range catalogue.rules {
				if predicate(rule) {
					return true
				}
			}
		}
	}
	return false
}

func fareItemValidationTimes(item ctdf.JourneyPlanRouteItem) (time.Time, time.Time) {
	departure, arrival := item.ScheduledStartTime, item.ScheduledArrivalTime
	if departure.IsZero() {
		departure = item.StartTime
	}
	if arrival.IsZero() {
		arrival = item.ArrivalTime
	}
	if item.Journey != nil && !item.ServiceDate.IsZero() && (departure.IsZero() || arrival.IsZero()) {
		_, _, start, end, ok := fareItemEndpointCalls(item)
		if ok {
			day := item.ServiceDate.Midnight(item.Journey.ScheduleLocation(time.UTC))
			if departure.IsZero() {
				departure = ctdf.ScheduledTimeOnServiceDate(item.Journey, start, day, ctdf.BoardTypeDeparture)
			}
			if arrival.IsZero() {
				arrival = ctdf.ScheduledTimeOnServiceDate(item.Journey, end-1, day, ctdf.BoardTypeArrival)
			}
		}
	}
	return departure, arrival
}

func fareItemEndpointCalls(item ctdf.JourneyPlanRouteItem) (origin, destination *ctdf.JourneyCall, startLeg, endLeg int, ok bool) {
	if item.Journey == nil {
		return nil, nil, 0, 0, false
	}
	startLeg, endLeg = item.JourneyOriginStopIndex, item.JourneyDestinationStopIndex
	if startLeg >= 0 && endLeg > startLeg {
		origin, _ = item.Journey.LegEndpoints(startLeg)
		_, destination = item.Journey.LegEndpoints(endLeg - 1)
		if origin != nil && destination != nil && origin.StopRef == item.OriginStopRef && destination.StopRef == item.DestinationStopRef {
			return origin, destination, startLeg, endLeg, true
		}
	}
	// Older or externally constructed items may not carry path indexes. Resolve
	// by endpoint refs as a fallback, while preferring planner-provided indexes
	// to distinguish repeated visits to the same stop.
	startLeg, endLeg = graphLegStopIndexes(item.Journey, &item)
	if startLeg < 0 || endLeg <= startLeg {
		return nil, nil, 0, 0, false
	}
	origin, _ = item.Journey.LegEndpoints(startLeg)
	_, destination = item.Journey.LegEndpoints(endLeg - 1)
	if origin == nil || destination == nil || origin.StopRef != item.OriginStopRef || destination.StopRef != item.DestinationStopRef {
		return nil, nil, 0, 0, false
	}
	return origin, destination, startLeg, endLeg, true
}

// fareLegCalls walks a boarded interval in leg-index order, including across
// gaps between call segments. LegEndpoints would restart at the first call for
// every index in the interval.
func fareLegCalls(journey *ctdf.Journey, start, end int) iter.Seq2[*ctdf.JourneyCall, *ctdf.JourneyCall] {
	return func(yield func(*ctdf.JourneyCall, *ctdf.JourneyCall) bool) {
		index := 0
		for origin, destination := range journey.LegCalls() {
			if index >= end {
				return
			}
			if index >= start && !yield(origin, destination) {
				return
			}
			index++
		}
	}
}

func fareItemLegRange(item ctdf.JourneyPlanRouteItem) (int, int, bool) {
	_, _, startLeg, endLeg, ok := fareItemEndpointCalls(item)
	return startLeg, endLeg, ok
}
