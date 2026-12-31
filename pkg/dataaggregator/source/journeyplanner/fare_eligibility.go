package journeyplanner

import (
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
)

func calculateFareSegment(valuationTime time.Time, segment effectiveFareSegment, catalogues map[string]*fareCatalogue, rider, media string, age *int, cards []ctdf.FareCardSelection, matches *[]fareMatchedProduct, itineraryScope []ctdf.JourneyPlanRouteItem) *ctdf.FareQuote {

	item := segment.item
	journey := item.Journey
	if journey.DataSource == nil || journey.DataSource.DatasetID == "" {
		return unavailableFare("The transit schedule has no linked fare dataset.")
	}
	catalogue := catalogues[journey.DataSource.DatasetID]
	if catalogue == nil {
		return unavailableFare("No active fare catalogue is available for this schedule.")
	}
	if catalogue.reason != "" {
		return unavailableFare(catalogue.reason)
	}
	if len(catalogue.caps) > 0 {
		return partialFare("The active fare catalogue contains fare caps, but prior fare spending is unavailable.")
	}
	travelDate, _ := fareItemValidationTimes(item)
	travelDate = fareLocalJourneyTime(travelDate, journey)
	riderRefs, riderAssumption, riderRequestFound, profileRiderReason := resolveFarePassenger(catalogue, rider, age, cards, travelDate)
	mediaRefs, mediaRequestFound := resolveFareMediaRefs(catalogue, media)
	if rider != "" && !riderRequestFound {
		return partialFare("The requested rider category is not present in the active fare catalogue.")
	}
	if media != "" && !mediaRequestFound {
		return partialFare("The requested fare media is not present in the active fare catalogue.")
	}
	requestedRailcards := selectedFareRailcards(catalogue, riderRefs, cards, travelDate)

	origin, destination, _, _, endpointsOK := fareItemEndpointCalls(item)
	if !endpointsOK || origin == nil || destination == nil {
		return partialFare("The fare catalogue could not resolve the boarded and alighted stop occurrences.")
	}

	serviceNetworks := catalogue.serviceNetworks[journey.ServiceRef]
	if segment.commonNetworks != nil {
		serviceNetworks = segment.commonNetworks
	}
	service, serviceFound := catalogue.services[journey.ServiceRef]

	quote := &ctdf.FareQuote{
		Certainty:    ctdf.FareCertaintyComputed,
		Availability: ctdf.FareAvailabilityUnknown,
		Source:       journey.DataSource.ProviderName,
	}
	if quote.Source == "" {
		quote.Source = journey.DataSource.DatasetID
	}
	if riderAssumption != "" {
		quote.PassengerAssumptions = []string{riderAssumption}
	}
	partialReason := profileRiderReason
	deferredPartialReason := ""
	deferredPriority := -1
	dateFiltered := false
	passengerFiltered := false
	negativeFareProductMatched := false
	highestPriority := -1
	seenOffers := map[string]bool{}
	matchedProducts := make([]fareMatchedProduct, 0)
	segmentOriginRef := catalogue.resolveStage(fareItemLocationRef(item, true), origin.StopRef, journey, true)
	segmentDestinationRef := catalogue.resolveStage(fareItemLocationRef(item, false), destination.StopRef, journey, false)
	wanted := ctdf.FareProductTypeSingleRide
	if segment.returnTicket {
		wanted = ctdf.FareProductTypeReturn
	}
	for ruleIndex, rule := range catalogue.rules {
		if segment.returnTicket && len(rule.ProductRefs) == 0 && catalogue.products[rule.ProductRef].Type != wanted {
			continue
		}
		if segment.railThrough && rule.RailConditions == nil {
			continue
		}
		routeMatches := fareRuleRouteMatches(rule, journey.ServiceRef, service, serviceFound)
		if !routeMatches {
			continue
		}
		if !fareRuleOperatorMatches(rule, journey.OperatorRef) {
			continue
		}
		if rule.NetworkRef != "" && !containsFareRef(serviceNetworks, rule.NetworkRef) {
			continue
		}
		ruleOrigin, ruleDestination := origin, destination
		originFareLocationRef := segmentOriginRef
		destinationFareLocationRef := segmentDestinationRef
		if rule.JourneyScope && len(itineraryScope) > 0 {
			first, last, valid := fareItineraryEndpoints(itineraryScope)
			if !valid {
				continue
			}
			ruleOrigin, _, _, _, _ = fareItemEndpointCalls(first)
			_, ruleDestination, _, _, _ = fareItemEndpointCalls(last)
			originFareLocationRef = fareItemLocationRef(first, true)
			destinationFareLocationRef = fareItemLocationRef(last, false)
		}
		if ruleOrigin == nil || ruleDestination == nil {
			continue
		}
		if segment.inbound {
			// A return is issued on the outward flow. Only the fare endpoints
			// reverse. Operator, time and train checks use the actual ride.
			ruleOrigin, ruleDestination = ruleDestination, ruleOrigin
			originFareLocationRef, destinationFareLocationRef = destinationFareLocationRef, originFareLocationRef
		}
		if rule.EmptyFieldsAreFallback {
			if rule.NetworkRef == "" && fareRefSetIntersects(serviceNetworks, catalogue.explicitFareNetworks) {
				continue
			}
			if rule.OriginRef == "" && fareLocationShouldSuppressFallback(catalogue.explicitFareOrigins, ruleOrigin.StopRef, originFareLocationRef, catalogue.locations) {
				continue
			}
			if rule.DestinationRef == "" && fareLocationShouldSuppressFallback(catalogue.explicitFareDestinations, ruleDestination.StopRef, destinationFareLocationRef, catalogue.locations) {
				continue
			}
		}
		if !fareLocationMatches(rule.OriginRef, ruleOrigin.StopRef, originFareLocationRef, catalogue.locations) ||
			!fareLocationMatches(rule.DestinationRef, ruleDestination.StopRef, destinationFareLocationRef, catalogue.locations) {
			continue
		}
		if len(rule.ViaRefs) > 0 {
			visits := false
			if rule.JourneyScope && len(itineraryScope) > 0 {
				visits = journeyItemsVisitFareLocations(itineraryScope, rule.ViaRefs, catalogue.locations)
			} else {
				visits = journeyItemVisitsFareLocations(item, rule.ViaRefs, catalogue.locations)
			}
			if !visits {
				continue
			}
		}
		rulePartialReason := ""
		// Older catalogues also need this check until the next NeTEx import.
		if len(rule.UnresolvedConstraints) == 0 && (strings.HasPrefix(rule.SourceIdentifier, "bods-feed-") || (rule.DataSource != nil && rule.DataSource.OriginalFormat == "gb-netex-fares")) &&
			(rule.OriginRef == "" || rule.DestinationRef == "") && rule.RouteRef == "" && len(rule.RouteRefs) == 0 && rule.NetworkRef == "" {
			rulePartialReason = "The fare has no confirmed service or zone coverage."
		}
		minimumFareApplies := false
		if len(rule.UnresolvedConstraints) > 0 {
			rulePartialReason = appendFareReason(rulePartialReason, "A matching fare has route, restriction or validity conditions that are not yet evaluated: "+strings.Join(rule.UnresolvedConstraints, "; "))
		}
		if rule.RailConditions != nil {
			matches, reason := fareRailConditionsMatch(catalogue, rule.RailConditions, segment, &minimumFareApplies)
			if !matches {
				if rule.OfferRef != "" {
					excludeFare(quote, rule.OfferRef, "rail_restriction")
				}
				continue
			}
			if reason != "" {
				rulePartialReason = appendFareReason(rulePartialReason, reason)
			}
		}
		if !fareRuleRiderMatches(catalogue, rule, riderRefs, age != nil && rider == "" && rule.RailConditions != nil, requestedRailcards) {
			if len(riderRefs) == 0 {
				if rule.RulePriority > deferredPriority {
					deferredPriority = rule.RulePriority
					deferredPartialReason = "A matching fare requires a rider category; no eligible category could be resolved."
				} else if rule.RulePriority == deferredPriority {
					deferredPartialReason = appendFareReason(deferredPartialReason, "A matching fare requires a rider category; no eligible category could be resolved.")
				}
			}
			continue
		}
		if !fareRuleMediaMatches(rule, media, mediaRefs) {
			continue
		}
		departureTime, arrivalTime := fareItemValidationTimes(item)
		fromTimeMatches, fromTimeKnown := fareTimeframeMatches(rule.FromTimeframeRef, departureTime, journey, origin, catalogue.timeframes, catalogue.stopTimezones)
		toTimeMatches, toTimeKnown := fareTimeframeMatches(rule.ToTimeframeRef, arrivalTime, journey, destination, catalogue.timeframes, catalogue.stopTimezones)
		if !fromTimeKnown || !toTimeKnown {
			if rule.RulePriority > deferredPriority {
				deferredPriority = rule.RulePriority
				deferredPartialReason = "A matching fare depends on a timeframe that could not be resolved for this service."
			} else if rule.RulePriority == deferredPriority {
				deferredPartialReason = appendFareReason(deferredPartialReason, "A matching fare depends on a timeframe that could not be resolved for this service.")
			}
			continue
		}
		if !fromTimeMatches || !toTimeMatches {
			continue
		}
		productRefs := rule.ProductRefs
		if len(productRefs) == 0 && rule.ProductRef != "" {
			productRefs = []string{rule.ProductRef}
		}
		offerRefs := rule.OfferRefs
		if len(offerRefs) == 0 && rule.OfferRef != "" {
			offerRefs = []string{rule.OfferRef}
		}
		if rule.RulePriority < highestPriority {
			continue
		}
		if len(productRefs) == 0 || len(offerRefs) != len(productRefs) {
			partialReason = appendFareReason(partialReason, "A matching fare rule references a missing product or offer.")
			continue
		}
		for variantIndex, productRef := range productRefs {
			product, productExists := catalogue.products[productRef]
			offer, offerExists := catalogue.offers[offerRefs[variantIndex]]
			if !productExists || !offerExists || (offer.ProductRef != "" && offer.ProductRef != productRef) {
				partialReason = appendFareReason(partialReason, "A matching fare rule references a missing product or offer.")
				continue
			}
			if product.Type != wanted {
				if !segment.returnTicket {
					excludeFare(quote, offer.PrimaryIdentifier, "not_single")
				}
				continue
			}
			if !fareOfferValidForProduct(offer, valuationTime, product, journey) {
				dateFiltered = true
				continue
			}
			if offer.Price.AmountMinor < 0 {
				// Negative GTFS Fares v2 products are transfer adjustments, not
				// standalone prices for a transit leg. Transfer rules resolve them
				// separately in combineFareLegs.
				negativeFareProductMatched = negativeFareProductMatched || matches == nil
				continue
			}
			if product.RailTicket != nil && !product.RailTicket.LastValidDay.IsZero() && !fareTravelDateWithinLastValidDay(valuationTime, product.RailTicket.LastValidDay, journey) {
				dateFiltered = true
				continue
			}
			if product.RailTicket != nil && !fareRailTicketAllowsPassengerCount(*product.RailTicket, 1) {
				passengerFiltered = true
				continue
			}
			if !fareRiderMatches(catalogue, product.RiderRef, riderRefs, age != nil && rider == "" && product.RailTicket != nil, requestedRailcards) {
				if len(riderRefs) == 0 {
					partialReason = appendFareReason(partialReason, "A matching fare requires a rider category; no eligible category could be resolved.")
				}
				continue
			}
			if media != "" && product.MediaRef != "" {
				if !mediaRefs[product.MediaRef] {
					continue
				}
			}
			if rulePartialReason != "" {
				excludeFare(quote, offer.PrimaryIdentifier, "unresolved_restriction")
				partialReason = appendFareReason(partialReason, rulePartialReason)
				if rule.RulePriority > deferredPriority {
					deferredPriority = rule.RulePriority
					deferredPartialReason = rulePartialReason
				}
				continue
			}
			mediaRef := preferredFareRuleRef(rule.MediaRefs, rule.MediaRef, mediaRefs)
			if mediaRef == "" {
				mediaRef = product.MediaRef
			}
			conditions := append([]string(nil), offer.SalesConditions...)
			if product.RailTicket != nil {
				conditions = append(conditions, fareRailTicketConditions(*product.RailTicket)...)
			}
			if rule.RailConditions != nil {
				conditions = append(conditions, fareRailConditionDescriptions(rule.RailConditions)...)
			}
			if offer.SalesOfferPackage != "" {
				conditions = append(conditions, "Purchase option: "+offer.SalesOfferPackage)
			}
			if product.PaymentMethod != "" {
				if paymentCondition := farePaymentCondition(product.PaymentMethod); paymentCondition != "" {
					conditions = append(conditions, paymentCondition)
				}
			}
			if mediaRef != "" {
				if fareMedia, exists := catalogue.media[mediaRef]; exists {
					conditions = append(conditions, "Ticket medium: "+fareMedia.Name)
				}
			}
			riderRef := preferredFareRuleRef(rule.RiderRefs, rule.RiderRef, riderRefs)
			if riderRef == "" {
				riderRef = product.RiderRef
			}
			if riderRef != "" && !(product.RailTicket != nil && age != nil) {
				if rider, exists := catalogue.riders[riderRef]; exists {
					conditions = append(conditions, fareRiderCondition(rider))
				}
			}
			if !segment.returnTicket {
				conditions = slices.DeleteFunc(conditions, func(c string) bool { return strings.HasPrefix(c, "Return ") || strings.HasPrefix(c, "Return:") })
			}
			nonStandardDiscount := rule.RailConditions != nil && rule.RailConditions.NonStandardDiscount
			priceVariants := railFarePriceVariants(catalogue, product, offer.Price, travelDate, age, requestedRailcards, nonStandardDiscount, minimumFareApplies)
			for _, priceVariant := range priceVariants {
				if priceVariant.partialReason != "" {
					excludeFare(quote, offer.PrimaryIdentifier, "unverified_discount")
					partialReason = appendFareReason(partialReason, priceVariant.partialReason)
					continue
				}
				if rule.RulePriority > highestPriority {
					highestPriority = rule.RulePriority
					quote.Alternatives = nil
					seenOffers = map[string]bool{}
					matchedProducts = nil
				}
				alternativeKey := offer.PrimaryIdentifier + "\x00" + mediaRef + "\x00" + priceVariant.key
				alternative := ctdf.FareQuoteAlternative{
					Eligibility: "eligible",
					Tickets:     []ctdf.FareTicketCoverage{{OfferRef: offer.PrimaryIdentifier, ProductRef: product.PrimaryIdentifier, ProductType: product.Type, FromLeg: segment.firstLeg + 1, ToLeg: segment.firstLeg + len(segment.originalItems)}},
					ProductRef:  product.PrimaryIdentifier,
					Name:        product.Name,
					Price:       priceVariant.price,
					Conditions:  cleanFareConditions(conditions, priceVariant.conditions),
					PurchaseURL: offer.SalesURL,
				}
				matchedProducts = append(matchedProducts, fareMatchedProduct{
					ruleIndex: ruleIndex, variant: priceVariant.key, minimumAdjustment: priceVariant.minimumAdjustment,
					alternative:          alternative,
					legGroupRef:          rule.LegGroupRef,
					offerRef:             offer.PrimaryIdentifier,
					legacyTransferPolicy: legacyFareTransferPolicyForProduct(product),
				})
				if !seenOffers[alternativeKey] {
					seenOffers[alternativeKey] = true
					quote.Alternatives = append(quote.Alternatives, alternative)
				}
			}
		}
	}
	if deferredPriority > highestPriority {
		partialReason = appendFareReason(partialReason, deferredPartialReason)
	}
	if len(quote.Alternatives) == 0 {
		if partialReason != "" || len(quote.Exclusions) > 0 {
			if partialReason == "" {
				partialReason = "No eligible single ticket could be confirmed."
			}
			quote.Certainty = ctdf.FareCertaintyPartial
			quote.Reason = partialReason
			return quote
		}
		if negativeFareProductMatched {
			return partialFare("A matching negative fare product is a transfer discount and cannot price a single transit leg.")
		}
		if dateFiltered {
			return unavailableFare("No matching fare offers are valid on this journey date.")
		}
		if passengerFiltered {
			return unavailableFare("Matching rail tickets require a different passenger count; this quote assumes one passenger.")
		}
		return unavailableFare("No imported fare rules match this journey.")
	}
	// Unknown or unsupported tickets never invalidate a separately eligible
	// single. Profile errors apply to the passenger, not just one product.
	if profileRiderReason != "" || deferredPriority > highestPriority {
		quote.Certainty = ctdf.FareCertaintyPartial
		quote.Reason = appendFareReason(profileRiderReason, deferredPartialReason)
		quote.Alternatives = nil
		return quote
	}
	sort.Slice(quote.Alternatives, func(i, j int) bool {
		a, b := quote.Alternatives[i].Price, quote.Alternatives[j].Price
		if a.Currency != b.Currency {
			return a.Currency < b.Currency
		}
		if a.Exponent != b.Exponent {
			return a.Exponent < b.Exponent
		}
		if a.AmountMinor != b.AmountMinor {
			return a.AmountMinor < b.AmountMinor
		}
		if quote.Alternatives[i].ProductRef != quote.Alternatives[j].ProductRef {
			return quote.Alternatives[i].ProductRef < quote.Alternatives[j].ProductRef
		}
		return lessFareOption(quote.Alternatives[i], quote.Alternatives[j])
	})
	first := quote.Alternatives[0].Price
	for _, alternative := range quote.Alternatives[1:] {
		if alternative.Price.Currency != first.Currency || alternative.Price.Exponent != first.Exponent {
			return partialFare("Matching fare products use different currencies and cannot be compared.")
		}
	}
	quote.Alternatives = quote.Alternatives[:min(len(quote.Alternatives), maxFareOptions)]
	quote.Price = &first
	if matches != nil {
		*matches = matchedProducts
	}
	return quote
}

func farePaymentCondition(method string) string {
	switch strings.TrimSpace(method) {
	case "0":
		return "Payment at boarding"
	case "1":
		return "Payment before boarding"
	default:
		return "Payment method: " + strings.TrimSpace(method)
	}
}

func unsupportedFareProductType(productType ctdf.FareProductType) bool {
	switch productType {
	case ctdf.FareProductTypeSingleRide, ctdf.FareProductTypeReturn:
		return false
	default:
		return true
	}
}

func fareOfferValidForProduct(offer ctdf.FareOffer, travelTime time.Time, product ctdf.FareProduct, journey *ctdf.Journey) bool {
	from, to, exclusive := offer.UsageValidFrom, offer.UsageValidTo, offer.UsageValidToExclusive
	if from.IsZero() && to.IsZero() && exclusive.IsZero() {
		// Before usage dates were stored separately, both UK importers wrote
		// the travel window into the sales fields. Keep active versions readable.
		from, to, exclusive = offer.SalesValidFrom, offer.SalesValidTo, offer.SalesValidToExclusive
	}
	if travelTime.IsZero() {
		return from.IsZero() && to.IsZero() && exclusive.IsZero()
	}
	if !exclusive.IsZero() && !travelTime.Before(exclusive) {
		return false
	}
	if product.RailTicket != nil {
		// Rail flow dates are inclusive local calendar days, stored as UTC dates.
		travelTime = fareRailCalendarDate(travelTime, journey)
		from = time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC)
		to = time.Date(to.Year(), to.Month(), to.Day(), 0, 0, 0, 0, time.UTC)
	}
	return (from.IsZero() || !travelTime.Before(from)) &&
		(!exclusive.IsZero() || to.IsZero() || !travelTime.After(to))
}

func fareRailCalendarDate(travelTime time.Time, journey *ctdf.Journey) time.Time {
	local := fareLocalJourneyTime(travelTime, journey)
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
}

func fareLocalJourneyTime(travelTime time.Time, journey *ctdf.Journey) time.Time {
	location, err := time.LoadLocation("Europe/London")
	if err != nil {
		location = time.UTC
	}
	if journey != nil && journey.DepartureTimezone != "" {
		if journeyLocation, loadErr := time.LoadLocation(journey.DepartureTimezone); loadErr == nil {
			location = journeyLocation
		}
	}
	if location == nil {
		location = time.UTC
	}
	return travelTime.In(location)
}

func fareTimeframeMatches(groupRef string, travelTime time.Time, journey *ctdf.Journey, call *ctdf.JourneyCall, timeframes []ctdf.FareTimeframe, stopTimezones map[string]string) (bool, bool) {
	if groupRef == "" {
		return true, true
	}
	if travelTime.IsZero() || journey == nil {
		return false, false
	}
	location := travelTime.Location()
	timezone := journey.DepartureTimezone
	if call != nil && call.Stop != nil && call.Stop.Timezone != "" {
		timezone = call.Stop.Timezone
	} else if call != nil && stopTimezones[call.StopRef] != "" {
		timezone = stopTimezones[call.StopRef]
	}
	if timezone != "" {
		loaded, err := time.LoadLocation(timezone)
		if err != nil {
			return false, false
		}
		location = loaded
	}
	localTime := travelTime.In(location)
	localDate := time.Date(localTime.Year(), localTime.Month(), localTime.Day(), 0, 0, 0, 0, time.UTC)
	clockSeconds := int64(localTime.Hour()*3600 + localTime.Minute()*60 + localTime.Second())
	foundGroup := false
	serviceSpecificUnknown := false
	for _, timeframe := range timeframes {
		if timeframe.GroupRef != groupRef {
			continue
		}
		foundGroup = true
		if timeframe.ServiceRef != "" {
			if timeframe.Availability == nil {
				serviceSpecificUnknown = true
				continue
			}
			if fareTimeframeDateListed(timeframe.RemovedDates, localTime) {
				continue
			}
			if !fareTimeframeDateListed(timeframe.AddedDates, localTime) && !timeframe.Availability.MatchDate(localDate) {
				continue
			}
		}
		if clockSeconds >= timeframe.StartTimeSecond && clockSeconds < timeframe.EndTimeSecond {
			return true, true
		}
	}
	if !foundGroup {
		return false, false
	}
	if serviceSpecificUnknown {
		return false, false
	}
	return false, true
}

func fareTimeframeDateListed(dates []time.Time, date time.Time) bool {
	for _, candidate := range dates {
		if candidate.Year() == date.Year() && candidate.Month() == date.Month() && candidate.Day() == date.Day() {
			return true
		}
	}
	return false
}
