package journeyplanner

import (
	"context"
	"slices"
	"sync"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type fareCatalogue struct {
	datasetID                string
	rules                    []ctdf.FareLegRule
	transferRules            []ctdf.FareTransferRule
	effectiveJoins           []ctdf.FareEffectiveLegJoin
	caps                     []ctdf.FareCap
	railStatusDiscounts      []ctdf.FareRailStatusDiscount
	railcardMinimumFares     []ctdf.FareRailcardMinimumFare
	locations                map[string]ctdf.FareLocation
	products                 map[string]ctdf.FareProduct
	riders                   map[string]ctdf.FareRiderCategory
	media                    map[string]ctdf.FareMedia
	offers                   map[string]ctdf.FareOffer
	transferOffers           map[string][]string
	timeframes               []ctdf.FareTimeframe
	services                 map[string]ctdf.Service
	serviceNetworks          map[string][]string
	explicitFareNetworks     map[string]bool
	explicitFareOrigins      map[string]bool
	explicitFareDestinations map[string]bool
	stopTimezones            map[string]string
	stopCodes                map[string]fareStopCodes
	reason                   string
}

func loadFareCatalogueForHead(ctx context.Context, head *ctdf.FareVersionHead, items []ctdf.JourneyPlanRouteItem, rider, media string, age *int, cards []ctdf.FareCardSelection) *fareCatalogue {
	catalogue := &fareCatalogue{
		serviceNetworks:          map[string][]string{},
		services:                 map[string]ctdf.Service{},
		explicitFareNetworks:     map[string]bool{},
		explicitFareOrigins:      map[string]bool{},
		explicitFareDestinations: map[string]bool{},
	}
	var routeNetworks []ctdf.FareRouteNetwork
	catalogue.datasetID = head.DatasetID
	versionFilter := bson.M{"datasetid": head.DatasetID, "fareversionid": head.ActiveVersionID}

	stopRefs := map[string]bool{}
	locationRefs := map[string]bool{}
	serviceRefs := map[string]bool{}
	stageNumbers := map[string]bool{}
	for _, item := range items {
		if item.Journey == nil {
			continue
		}
		if item.Journey.ServiceRef != "" {
			serviceRefs[item.Journey.ServiceRef] = true
		}
		start, end, ok := fareItemLegRange(item)
		if !ok {
			continue
		}
		for origin, destination := range fareLegCalls(item.Journey, start, end) {
			for _, call := range []*ctdf.JourneyCall{origin, destination} {
				if call == nil {
					continue
				}
				addFareRef(stopRefs, call.StopRef)
				addFareRef(locationRefs, call.StopRef)
			}
			if origin != nil && origin.Outgoing != nil {
				addFareRef(locationRefs, origin.Outgoing.OriginFareLocationRef)
				addFareRef(locationRefs, origin.Outgoing.DestinationFareLocationRef)
				addFareRef(stageNumbers, journeyFareStageNumber(origin.Outgoing.OriginFareLocationRef))
				addFareRef(stageNumbers, journeyFareStageNumber(origin.Outgoing.DestinationFareLocationRef))
			}
		}
	}
	// Fare snapshots can outlive the merged stop IDs they were built with.
	aliases := map[string]string{}
	lookupStops := sortedFareRefs(stopRefs)
	catalogue.stopTimezones, catalogue.stopCodes = readFareStopIdentifiers(ctx, lookupStops, aliases)
	for alias := range aliases {
		lookupStops = append(lookupStops, alias)
	}
	locationFilter := fareLocationLookupFilter(versionFilter, sortedFareRefs(locationRefs), lookupStops, sortedFareRefs(stageNumbers))
	catalogue.locations = readFareLocations(ctx, locationFilter)
	if catalogue.locations == nil {
		catalogue.reason = "The active fare locations could not be read."
		return catalogue
	}
	if !loadFareLocationParents(ctx, versionFilter, catalogue.locations) {
		catalogue.reason = "The active fare location groups could not be read."
		return catalogue
	}

	for _, location := range catalogue.locations {
		for i, ref := range location.StopRefs {
			if current := aliases[ref]; current != "" {
				location.StopRefs[i] = current
			}
		}
	}
	originRefs, destinationRefs := fareRuleEndpointRefs(items, catalogue.locations)
	rulesFilter := bson.M{
		"datasetid":      head.DatasetID,
		"fareversionid":  head.ActiveVersionID,
		"originref":      fareRuleEndpointMatch(originRefs),
		"destinationref": fareRuleEndpointMatch(destinationRefs),
	}
	cursor, err := database.GetCollection("fare_leg_rules").Find(ctx, rulesFilter)
	if err != nil {
		catalogue.reason = "The active fare catalogue could not be read."
		return catalogue
	}
	if err := cursor.All(ctx, &catalogue.rules); err != nil {
		_ = cursor.Close(ctx)
		catalogue.reason = "The active fare catalogue could not be read."
		return catalogue
	}
	_ = cursor.Close(ctx)
	if len(catalogue.rules) == 0 {
		catalogue.reason = "The active fare catalogue has no evaluable leg rules."
		return catalogue
	}

	serviceIDs := sortedFareRefs(serviceRefs)
	if len(serviceIDs) > 0 {
		var services []ctdf.Service
		cursor, err := database.GetCollection("services").Find(ctx,
			bson.M{"$or": bson.A{
				bson.M{"primaryidentifier": bson.M{"$in": serviceIDs}},
				bson.M{"otheridentifiers": bson.M{"$in": serviceIDs}},
			}},
			options.Find().SetProjection(bson.M{"primaryidentifier": 1, "networkref": 1, "servicename": 1, "otheridentifiers": 1}),
		)
		if err != nil {
			catalogue.reason = "The active fare service networks could not be read."
			return catalogue
		}
		if err := cursor.All(ctx, &services); err != nil {
			_ = cursor.Close(ctx)
			catalogue.reason = "The active fare service networks could not be read."
			return catalogue
		}
		_ = cursor.Close(ctx)
		for _, service := range services {
			for _, ref := range append(service.OtherIdentifiers, service.PrimaryIdentifier) {
				if !serviceRefs[ref] || (ref != service.PrimaryIdentifier && catalogue.services[ref].PrimaryIdentifier == ref) {
					continue
				}
				catalogue.services[ref] = service
			}
		}
		for ref, service := range catalogue.services {
			if service.NetworkRef != "" {
				catalogue.serviceNetworks[ref] = []string{service.NetworkRef}
			}
		}
		routeNetworks = readFareRouteNetworks(ctx, fareFilterAnd(versionFilter,
			bson.M{"routeref": bson.M{"$in": serviceIDs}},
		))
		if routeNetworks == nil {
			catalogue.reason = "The active fare route networks could not be read."
			return catalogue
		}
	}
	networkRefs := map[string]bool{}
	for _, networks := range catalogue.serviceNetworks {
		for _, ref := range networks {
			addFareRef(networkRefs, ref)
		}
	}
	for _, routeNetwork := range routeNetworks {
		addFareRef(networkRefs, routeNetwork.NetworkRef)
		if !containsFareRef(catalogue.serviceNetworks[routeNetwork.RouteRef], routeNetwork.NetworkRef) {
			catalogue.serviceNetworks[routeNetwork.RouteRef] = append(catalogue.serviceNetworks[routeNetwork.RouteRef], routeNetwork.NetworkRef)
		}
	}
	// Only empty dimensions of fallback rules need an explicit-match check.
	// Distinct keeps the result bounded by the references in this request.
	var origins, destinations, networks bool
	for _, rule := range catalogue.rules {
		if rule.EmptyFieldsAreFallback {
			origins = origins || rule.OriginRef == ""
			destinations = destinations || rule.DestinationRef == ""
			networks = networks || rule.NetworkRef == ""
		}
	}
	for _, lookup := range []struct {
		needed         bool
		field          string
		refs, explicit map[string]bool
	}{
		{origins, "originref", originRefs, catalogue.explicitFareOrigins},
		{destinations, "destinationref", destinationRefs, catalogue.explicitFareDestinations},
		{networks, "networkref", networkRefs, catalogue.explicitFareNetworks},
	} {
		if !lookup.needed || len(lookup.refs) == 0 {
			continue
		}
		filter := fareFilterAnd(versionFilter, bson.M{"emptyfieldsarefallback": true, lookup.field: bson.M{"$in": sortedFareRefs(lookup.refs)}})
		values, err := database.GetCollection("fare_leg_rules").Distinct(ctx, lookup.field, filter)
		if err != nil {
			catalogue.reason = "The active fare catalogue could not be read."
			return catalogue
		}
		for _, value := range values {
			if ref, ok := value.(string); ok {
				addFareRef(lookup.explicit, ref)
			}
		}
	}

	productRefs := map[string]bool{}
	offerRefs := map[string]bool{}
	riderRefs := map[string]bool{}
	mediaRefs := map[string]bool{}
	legGroupRefs := map[string]bool{}
	timeframeRefs := map[string]bool{}
	conditionRefs := map[string]bool{}
	allRuleLocationRefs := map[string]bool{}
	for _, rule := range catalogue.rules {
		if rule.RailConditions != nil {
			for _, ref := range rule.RailConditions.SharedRefs {
				conditionRefs[ref] = true
			}
		}
		for _, ref := range rule.ProductRefs {
			addFareRef(productRefs, ref)
		}
		for _, ref := range rule.OfferRefs {
			addFareRef(offerRefs, ref)
		}
		addFareRef(productRefs, rule.ProductRef)
		addFareRef(offerRefs, rule.OfferRef)
		addFareRef(riderRefs, rule.RiderRef)
		addFareRef(mediaRefs, rule.MediaRef)
		for _, ref := range rule.RiderRefs {
			addFareRef(riderRefs, ref)
		}
		for _, ref := range rule.MediaRefs {
			addFareRef(mediaRefs, ref)
		}
		addFareRef(legGroupRefs, rule.LegGroupRef)
		addFareRef(timeframeRefs, rule.FromTimeframeRef)
		addFareRef(timeframeRefs, rule.ToTimeframeRef)
		addFareRef(allRuleLocationRefs, rule.OriginRef)
		addFareRef(allRuleLocationRefs, rule.DestinationRef)
		for _, ref := range rule.ViaRefs {
			addFareRef(allRuleLocationRefs, ref)
		}
	}
	if len(conditionRefs) > 0 {
		var sets []ctdf.FareRailConditionSet
		if err := readFareCollection(ctx, "fare_rail_conditions", fareIdentifierFilter(versionFilter, sortedFareRefs(conditionRefs)), &sets); err != nil || !resolveRailConditions(catalogue.rules, sets) {
			catalogue.reason = "The active rail fare conditions could not be read."
			return catalogue
		}
	}

	for ref := range allRuleLocationRefs {
		if _, exists := catalogue.locations[ref]; !exists {
			catalogue.locations[ref] = ctdf.FareLocation{}
		}
	}
	missingLocationRefs := map[string]bool{}
	for ref := range allRuleLocationRefs {
		if _, exists := catalogue.locations[ref]; !exists || catalogue.locations[ref].PrimaryIdentifier == "" {
			missingLocationRefs[ref] = true
		}
	}
	if len(missingLocationRefs) > 0 {
		missing := readFareLocations(ctx, fareLocationLookupFilter(versionFilter, sortedFareRefs(missingLocationRefs), nil, nil))
		if missing == nil {
			catalogue.reason = "The active fare location references could not be read."
			return catalogue
		}
		for ref, location := range missing {
			catalogue.locations[ref] = location
		}
		if !loadFareLocationParents(ctx, versionFilter, catalogue.locations) {
			catalogue.reason = "The active fare location groups could not be read."
			return catalogue
		}
	}

	// Resolve all rule dependencies before loading products and options so base
	// and transfer fares share one product/offer/rider/media read each.
	transferProductRefs := map[string]bool{}
	catalogue.transferRules = readFareTransferRules(ctx, fareTransferFilter(versionFilter, sortedFareRefs(legGroupRefs)))
	if catalogue.transferRules == nil {
		catalogue.reason = "The active fare transfer rules could not be read."
		return catalogue
	}
	for _, rule := range catalogue.transferRules {
		addFareRef(transferProductRefs, rule.ProductRef)
		for _, ref := range rule.ProductRefs {
			addFareRef(transferProductRefs, ref)
		}
	}
	for ref := range transferProductRefs {
		addFareRef(productRefs, ref)
	}
	catalogue.products = readFareProducts(ctx, fareIdentifierFilter(versionFilter, sortedFareRefs(productRefs)))
	if catalogue.products == nil {
		catalogue.reason = "The active fare products could not be read."
		return catalogue
	}
	for _, product := range catalogue.products {
		addFareRef(riderRefs, product.RiderRef)
		addFareRef(mediaRefs, product.MediaRef)
	}
	offerClauses := bson.A{}
	if refs := sortedFareRefs(offerRefs); len(refs) > 0 {
		offerClauses = append(offerClauses, bson.M{"primaryidentifier": bson.M{"$in": refs}})
	}
	if refs := sortedFareRefs(transferProductRefs); len(refs) > 0 {
		offerClauses = append(offerClauses, bson.M{"productref": bson.M{"$in": refs}})
	}
	offerFilter := fareFilterAnd(versionFilter, bson.M{"primaryidentifier": bson.M{"$in": []string{}}})
	if len(offerClauses) > 0 {
		offerFilter = fareFilterAnd(versionFilter, bson.M{"$or": offerClauses})
	}
	// Independent reads share one immutable version. Limit concurrency to
	// three connections per catalogue even when all options are requested.
	var reads sync.WaitGroup
	reads.Go(func() {
		catalogue.offers = readFareOffers(ctx, offerFilter)
	})
	reads.Go(func() {
		catalogue.riders = readFareRiders(ctx, fareRiderFilter(versionFilter, sortedFareRefs(riderRefs), rider))
		catalogue.media = readFareMedia(ctx, fareMediaFilter(versionFilter, sortedFareRefs(mediaRefs), media))
		catalogue.caps = readFareCaps(ctx, versionFilter)
	})
	catalogue.railStatusDiscounts = []ctdf.FareRailStatusDiscount{}
	catalogue.railcardMinimumFares = []ctdf.FareRailcardMinimumFare{}
	if len(conditionRefs) > 0 || slices.ContainsFunc(catalogue.rules, func(rule ctdf.FareLegRule) bool { return rule.RailConditions != nil }) {
		cardRequested := rider != "" || slices.ContainsFunc(cards, func(card ctdf.FareCardSelection) bool { return card.DatasetID == head.DatasetID })
		if cardRequested || (age != nil && *age >= 5 && *age < 16) {
			catalogue.railStatusDiscounts = readFareRailStatusDiscounts(ctx, versionFilter)
		}
		if cardRequested {
			catalogue.railcardMinimumFares = readFareRailcardMinimumFares(ctx, versionFilter)
		}
	}
	reads.Wait()
	if catalogue.offers == nil || catalogue.riders == nil || catalogue.media == nil || catalogue.caps == nil || catalogue.railStatusDiscounts == nil || catalogue.railcardMinimumFares == nil {
		catalogue.reason = "The active fare product options could not be read."
		return catalogue
	}

	catalogue.effectiveJoins = readFareEffectiveJoins(ctx, fareEffectiveJoinFilter(versionFilter, sortedFareRefs(stopRefs), sortedFareRefs(networkRefs)))
	for _, join := range catalogue.effectiveJoins {
		addFareRef(timeframeRefs, join.FromTimeframeRef)
		addFareRef(timeframeRefs, join.ToTimeframeRef)
	}
	catalogue.timeframes = readFareTimeframes(ctx, fareIdentifierFieldFilter(versionFilter, "groupref", sortedFareRefs(timeframeRefs)))
	if catalogue.locations == nil || catalogue.transferRules == nil || catalogue.effectiveJoins == nil || catalogue.caps == nil || catalogue.products == nil || catalogue.riders == nil || catalogue.media == nil || catalogue.offers == nil || catalogue.timeframes == nil {
		catalogue.reason = "The active fare catalogue is incomplete."
	}
	return catalogue
}
