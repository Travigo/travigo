package journeyplanner

import (
	"slices"
	"strings"

	"github.com/travigo/travigo/pkg/ctdf"
)

func containsFareRef(values []string, ref string) bool {
	for _, value := range values {
		if value == ref {
			return true
		}
	}
	return false
}

func fareRuleRouteMatches(rule ctdf.FareLegRule, serviceRef string, service ctdf.Service, serviceFound bool) bool {
	if len(rule.RouteRefs) == 0 {
		return fareRouteMatches(rule.RouteRef, serviceRef, service, serviceFound)
	}
	for _, routeRef := range rule.RouteRefs {
		if fareRouteMatches(routeRef, serviceRef, service, serviceFound) {
			return true
		}
	}
	return false
}

func fareRuleOperatorMatches(rule ctdf.FareLegRule, operatorRef string) bool {
	if len(rule.OperatorRefs) == 0 {
		return rule.OperatorRef == "" || rule.OperatorRef == operatorRef
	}
	if operatorRef == "" {
		return false
	}
	for _, ref := range rule.OperatorRefs {
		if ref == operatorRef {
			return true
		}
	}
	return false
}

func fareRuleRiderMatches(catalogue *fareCatalogue, rule ctdf.FareLegRule, selected map[string]bool, useRailAdultBaseline bool, cards []ctdf.FareRiderCategory) bool {
	if len(rule.RiderRefs) == 0 {
		return fareRiderMatches(catalogue, rule.RiderRef, selected, useRailAdultBaseline, cards)
	}
	for _, ref := range rule.RiderRefs {
		if fareRiderMatches(catalogue, ref, selected, useRailAdultBaseline, cards) {
			return true
		}
	}
	return false
}

func fareRuleMediaMatches(rule ctdf.FareLegRule, media string, mediaRefs map[string]bool) bool {
	if media == "" {
		return true
	}
	if len(rule.MediaRefs) == 0 {
		return rule.MediaRef == "" || mediaRefs[rule.MediaRef]
	}
	for _, ref := range rule.MediaRefs {
		if mediaRefs[ref] {
			return true
		}
	}
	return false
}

func preferredFareRuleRef(refs []string, fallback string, selected map[string]bool) string {
	if len(refs) == 0 {
		return fallback
	}
	for _, ref := range refs {
		if selected[ref] {
			return ref
		}
	}
	for _, ref := range refs {
		if ref != "" {
			return ref
		}
	}
	return fallback
}

func fareRouteMatches(routeRef, serviceRef string, service ctdf.Service, serviceFound bool) bool {
	if routeRef == "" || routeRef == serviceRef {
		return true
	}
	if serviceRef != "" && strings.HasSuffix(serviceRef, ":"+routeRef) {
		return true
	}
	localRef := routeRef
	if index := strings.LastIndex(localRef, ":"); index >= 0 && index+1 < len(localRef) {
		localRef = localRef[index+1:]
	}
	if serviceRef != "" && strings.HasSuffix(serviceRef, ":"+localRef) {
		return true
	}
	if serviceFound {
		if service.ServiceName == routeRef || service.ServiceName == localRef {
			return true
		}
		for _, identifier := range service.OtherIdentifiers {
			if identifier == routeRef || identifier == localRef || strings.HasSuffix(identifier, ":"+localRef) {
				return true
			}
		}
	}
	return false
}

func fareItineraryEndpoints(items []ctdf.JourneyPlanRouteItem) (ctdf.JourneyPlanRouteItem, ctdf.JourneyPlanRouteItem, bool) {
	if len(items) == 0 || items[0].Journey == nil || items[len(items)-1].Journey == nil {
		return ctdf.JourneyPlanRouteItem{}, ctdf.JourneyPlanRouteItem{}, false
	}
	first, last := items[0], items[len(items)-1]
	firstOrigin, _, _, _, firstOK := fareItemEndpointCalls(first)
	_, lastDestination, _, _, lastOK := fareItemEndpointCalls(last)
	if !firstOK || !lastOK || firstOrigin == nil || lastDestination == nil {
		return ctdf.JourneyPlanRouteItem{}, ctdf.JourneyPlanRouteItem{}, false
	}
	return first, last, true
}

// The schedule's numeric stage is local to a feed. Fetch all candidate
// zones so that service and operator restrictions can disambiguate them.
func stageParents(number, stop string, locations map[string]ctdf.FareLocation) map[string]string {
	parents := map[string]string{}
	for _, loc := range locations {
		if loc.Type != ctdf.FareLocationTypeStage || loc.ParentRef == "" {
			continue
		}
		local, namespace := loc.StageNumber, loc.SourceNamespace
		if local == "" {
			local = loc.SourceIdentifier
			if strings.HasPrefix(local, "bods-feed-") {
				namespace, local, _ = strings.Cut(local, ":")
			}
		}
		if local == number && (len(loc.StopRefs) == 0 || slices.Contains(loc.StopRefs, stop)) {
			parents[loc.ParentRef] = namespace
		}
	}
	return parents
}

func matchingStageParent(number, stop string, locations map[string]ctdf.FareLocation) string {
	parents := stageParents(number, stop, locations)
	if len(parents) == 1 {
		for parent := range parents {
			return parent
		}
	}
	return ""
}

func (c *fareCatalogue) resolveStage(ref, stop string, journey *ctdf.Journey, origin bool) string {
	number := journeyFareStageNumber(ref)
	if number == "" || c.locations[ref].ParentRef != "" {
		return ref
	}
	parents := stageParents(number, stop, c.locations)
	if len(parents) < 2 {
		return ref
	}
	service, found := c.services[journey.ServiceRef]
	var selected string
	for _, rule := range c.rules {
		zone := rule.DestinationRef
		if origin {
			zone = rule.OriginRef
		}
		namespace := parents[zone]
		if namespace == "" || !strings.HasPrefix(rule.SourceIdentifier, namespace+":") ||
			(rule.RouteRef == "" && len(rule.RouteRefs) == 0) ||
			!fareRuleRouteMatches(rule, journey.ServiceRef, service, found) ||
			!fareRuleOperatorMatches(rule, journey.OperatorRef) {
			continue
		}
		if selected != "" && selected != zone {
			return ref
		}
		selected = zone
	}
	if selected != "" {
		return selected
	}
	return ref
}

func fareLocationMatches(ref, stopRef, journeyLocationRef string, locations map[string]ctdf.FareLocation) bool {
	if ref == "" {
		return true
	}
	if journeyLocationRef == ref {
		return true
	}
	if journeyLocationRef != "" {
		if journeyLocation, exists := locations[journeyLocationRef]; exists && journeyLocation.ParentRef == ref {
			return true
		}
		if stageNumber := journeyFareStageNumber(journeyLocationRef); stageNumber != "" {
			if matchingStageParent(stageNumber, stopRef, locations) == ref {
				return true
			}
		}
	}
	location, exists := locations[ref]
	if !exists {
		return false
	}
	for _, candidate := range location.StopRefs {
		if candidate == stopRef {
			return true
		}
	}
	return false
}

func fareRefSetIntersects(refs []string, candidates map[string]bool) bool {
	for _, ref := range refs {
		if candidates[ref] {
			return true
		}
	}
	return false
}

func fareLocationShouldSuppressFallback(refs map[string]bool, stopRef, journeyLocationRef string, locations map[string]ctdf.FareLocation) bool {
	for ref := range refs {
		location, exists := locations[ref]
		if exists && location.Type != ctdf.FareLocationTypeArea && fareLocationMatches(ref, stopRef, journeyLocationRef, locations) {
			return true
		}
	}
	matched := make([]string, 0)
	for ref, location := range locations {
		if location.Type == ctdf.FareLocationTypeArea && fareLocationMatches(ref, stopRef, journeyLocationRef, locations) {
			matched = append(matched, ref)
		}
	}
	if len(matched) == 0 {
		return false
	}
	for _, ref := range matched {
		if !refs[ref] {
			return false
		}
	}
	return true
}

func journeyItemsVisitFareLocations(items []ctdf.JourneyPlanRouteItem, refs []string, locations map[string]ctdf.FareLocation) bool {
	if len(refs) == 0 {
		return true
	}
	for _, ref := range refs {
		found := false
		for _, item := range items {
			if journeyItemVisitsFareLocations(item, []string{ref}, locations) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func journeyItemVisitsFareLocations(item ctdf.JourneyPlanRouteItem, refs []string, locations map[string]ctdf.FareLocation) bool {
	start, end, ok := fareItemLegRange(item)
	if !ok || len(refs) == 0 {
		return false
	}
	for _, ref := range refs {
		found := false
		for origin, destination := range fareLegCalls(item.Journey, start, end) {
			if fareLocationMatches(ref, origin.StopRef, "", locations) || fareLocationMatches(ref, destination.StopRef, "", locations) {
				found = true
				break
			}
			if origin.Outgoing != nil && (fareLocationMatches(ref, origin.StopRef, origin.Outgoing.OriginFareLocationRef, locations) ||
				fareLocationMatches(ref, destination.StopRef, origin.Outgoing.DestinationFareLocationRef, locations)) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func journeyFareStageNumber(ref string) string {
	const marker = "-fare-location-stage-"
	index := strings.LastIndex(ref, marker)
	if index < 0 {
		return ""
	}
	return ref[index+len(marker):]
}

func fareItemLocationRef(item ctdf.JourneyPlanRouteItem, origin bool) string {
	_, _, start, end, ok := fareItemEndpointCalls(item)
	if !ok {
		return ""
	}
	if origin {
		boardingCall, _ := item.Journey.LegEndpoints(start)
		if boardingCall != nil && boardingCall.Outgoing != nil {
			return boardingCall.Outgoing.OriginFareLocationRef
		}
		return ""
	}
	previous, _ := item.Journey.LegEndpoints(end - 1)
	if previous != nil && previous.Outgoing != nil {
		return previous.Outgoing.DestinationFareLocationRef
	}
	return ""
}
