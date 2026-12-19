package journeyplanner

import (
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
)

type fareAccumulation struct {
	tickets              []ctdf.FareTicketCoverage
	split                bool
	price                ctdf.FareMoney
	productRefs          []string
	names                []string
	conditions           []string
	purchaseURL          string
	lastGroup            string
	transferRunFromGroup string
	transferRunToGroup   string
	transferRunCount     int
	transferRunStartItem int
	legacyProductRef     string
	legacyOfferRef       string
	legacyTransferPolicy *legacyFareTransferPolicy
	legacyStartItem      int
}

type fareTransferProduct struct {
	offerRef    string
	productType ctdf.FareProductType
	ref         string
	name        string
	price       ctdf.FareMoney
	conditions  []string
	purchaseURL string
}

func extendTransferCoverage(value *fareAccumulation, match fareMatchedProduct) {
	if len(value.tickets) > 0 && len(match.alternative.Tickets) > 0 {
		value.tickets[len(value.tickets)-1].ToLeg = match.alternative.Tickets[0].ToLeg
	}
}

// Future transfer eligibility depends on the active run and legacy entitlement,
// not the display names or the entire history of tickets. Negative adjustments
// can disqualify a cheaper subtotal, so retain distinct amounts in that case.
type transferState struct {
	currency                                    string
	exponent                                    int
	group, from, to, legacyProduct, legacyOffer string
	count, start, legacyStart                   int
	amount                                      int64
}

func appendFareAccumulation(values *[]fareAccumulation, seen map[transferState]int, value fareAccumulation, preserveAmounts bool) bool {
	state := transferState{currency: value.price.Currency, exponent: int(value.price.Exponent), group: value.lastGroup, from: value.transferRunFromGroup, to: value.transferRunToGroup,
		count: value.transferRunCount, start: value.transferRunStartItem, legacyStart: value.legacyStartItem, legacyProduct: value.legacyProductRef, legacyOffer: value.legacyOfferRef}
	if preserveAmounts {
		state.amount = value.price.AmountMinor
	}
	if index, ok := seen[state]; ok {
		if (*values)[index].price.AmountMinor > value.price.AmountMinor {
			(*values)[index] = cloneFareAccumulation(value)
		}
		return true
	}
	// Bound genuinely different entitlement states, not ticket permutations.
	if len(*values) >= 4096 {
		return false
	}
	seen[state] = len(*values)
	*values = append(*values, cloneFareAccumulation(value))
	return true
}

func combineFareLegs(items []ctdf.JourneyPlanRouteItem, legMatches [][]fareMatchedProduct, catalogues map[string]*fareCatalogue, allSameCatalogue bool, rider, media string, age *int, cards []ctdf.FareCardSelection) ([]ctdf.FareQuoteAlternative, string) {
	if len(items) != len(legMatches) || len(items) < 2 {
		return nil, "The itinerary's fare legs could not be aligned with their fare rules."
	}
	legCatalogues := make([]*fareCatalogue, len(items))
	for index, item := range items {
		if item.Journey == nil || item.Journey.DataSource == nil {
			return nil, "A transit leg is missing its linked fare catalogue."
		}
		legCatalogues[index] = catalogues[item.Journey.DataSource.DatasetID]
		if legCatalogues[index] == nil || legCatalogues[index].reason != "" {
			return nil, "A transit leg's active fare catalogue could not be read."
		}
		if len(legCatalogues[index].caps) > 0 {
			return nil, "The active fare catalogue contains fare caps, but journey spending history is unavailable."
		}
		if len(legMatches[index]) == 0 {
			return nil, "At least one transit leg has no complete matching fare product."
		}
		for _, match := range legMatches[index] {
			product := legCatalogues[index].products[match.alternative.ProductRef]
			if unsupportedFareProductType(product.Type) {
				return nil, "A matching fare product represents a pass or multi-trip entitlement that is not evaluated by this journey quote."
			}
		}
	}
	if !allSameCatalogue {
		for _, catalogue := range legCatalogues {
			if len(catalogue.transferRules) > 0 {
				return nil, "Transfer rules span more than one fare catalogue and cannot be resolved together."
			}
		}
	}

	preserveAmounts := false
	for _, cat := range legCatalogues {
		for _, offer := range cat.offers {
			if offer.Price.AmountMinor < 0 {
				preserveAmounts = true
				break
			}
		}
	}
	accumulations := make([]fareAccumulation, 0, len(legMatches[0]))
	initialSeen := map[transferState]int{}
	for _, match := range legMatches[0] {
		accumulation := fareAccumulation{
			tickets: match.alternative.Tickets, price: match.alternative.Price,
			productRefs: []string{match.alternative.ProductRef},
			names:       []string{match.alternative.Name},
			conditions:  append([]string(nil), match.alternative.Conditions...),
			purchaseURL: match.alternative.PurchaseURL,
			lastGroup:   match.legGroupRef,
		}
		setLegacyFareTransferState(&accumulation, match, 0)
		if !appendFareAccumulation(&accumulations, initialSeen, accumulation, preserveAmounts) {
			return nil, "Too many distinct transfer entitlements apply to this itinerary."
		}
	}
	for legIndex := 1; legIndex < len(legMatches); legIndex++ {
		catalogue := legCatalogues[legIndex-1]
		if !allSameCatalogue {
			catalogue = nil
		}
		var next []fareAccumulation
		nextSeen := map[transferState]int{}
		for _, accumulation := range accumulations {
			for _, match := range legMatches[legIndex] {
				transferCount := 1
				transferStartItem := legIndex - 1
				if accumulation.transferRunFromGroup == accumulation.lastGroup && accumulation.transferRunToGroup == match.legGroupRef && accumulation.transferRunCount > 0 {
					transferCount = accumulation.transferRunCount + 1
					transferStartItem = accumulation.transferRunStartItem
				}
				rules := matchingFareTransferRules(catalogue, accumulation.lastGroup, match.legGroupRef, transferCount)
				applicableRules := make([]ctdf.FareTransferRule, 0, len(rules))
				unresolvedDuration := false
				bestTransferCount := int(^uint(0) >> 1)
				for _, rule := range rules {
					applies, known := fareTransferDurationMatches(rule, items[transferStartItem], items[legIndex])
					if !known {
						unresolvedDuration = true
						continue
					}
					if !applies {
						continue
					}
					count := int(^uint(0) >> 1)
					if rule.FromLegGroupRef != rule.ToLegGroupRef {
						count = 1
					} else if rule.TransferCount != nil && *rule.TransferCount > 0 {
						count = *rule.TransferCount
					}
					if count < bestTransferCount {
						bestTransferCount = count
						applicableRules = nil
					}
					if count == bestTransferCount {
						applicableRules = append(applicableRules, rule)
					}
				}
				if unresolvedDuration {
					return nil, "A matching transfer rule depends on journey times that could not be resolved."
				}

				if len(applicableRules) == 0 {
					canContinue, known := canContinueLegacyFare(accumulation, match, items, legIndex)
					if !known {
						return nil, "A legacy GTFS transfer entitlement depends on journey times that could not be resolved."
					}
					if canContinue {
						value := cloneFareAccumulation(accumulation)
						extendTransferCoverage(&value, match)
						value.lastGroup = match.legGroupRef
						value.transferRunFromGroup = ""
						value.transferRunToGroup = ""
						value.transferRunCount = 0
						value.transferRunStartItem = 0
						if !appendFareAccumulation(&next, nextSeen, value, preserveAmounts) {
							return nil, "Too many distinct transfer entitlements apply to this itinerary."
						}
						continue
					}
					combined, ok := addFareMoney(accumulation.price, match.alternative.Price)
					if !ok {
						return nil, "Matching fares use different currencies or exceed the supported amount range."
					}
					value := cloneFareAccumulation(accumulation)
					value.price = combined
					value.split = true
					value.tickets = append(value.tickets, match.alternative.Tickets...)
					value.productRefs = append(value.productRefs, match.alternative.ProductRef)
					value.names = append(value.names, match.alternative.Name)
					value.conditions = append(value.conditions, match.alternative.Conditions...)
					if value.purchaseURL != match.alternative.PurchaseURL {
						value.purchaseURL = ""
					}
					value.lastGroup = match.legGroupRef
					value.transferRunFromGroup = ""
					value.transferRunToGroup = ""
					value.transferRunCount = 0
					value.transferRunStartItem = 0
					setLegacyFareTransferState(&value, match, legIndex)
					if !appendFareAccumulation(&next, nextSeen, value, preserveAmounts) {
						return nil, "Too many distinct transfer entitlements apply to this itinerary."
					}
					continue
				}

				for _, rule := range applicableRules {
					transferTime, _ := fareItemValidationTimes(items[legIndex])
					transferTime = fareLocalJourneyTime(transferTime, items[legIndex].Journey)
					transferProducts, reason := fareTransferProducts(catalogue, rule, rider, media, age, cards, transferTime)
					if len(transferProducts) == 0 && reason != "" {
						continue
					}
					for _, transfer := range transferProducts {
						value := cloneFareAccumulation(accumulation)
						value.lastGroup = match.legGroupRef
						value.transferRunFromGroup = accumulation.lastGroup
						value.transferRunToGroup = match.legGroupRef
						value.transferRunCount = transferCount
						value.transferRunStartItem = transferStartItem
						switch rule.TransferType {
						case "0":
							extendTransferCoverage(&value, match)
							price, ok := addFareMoney(value.price, transfer.price)
							if !ok {
								return nil, "A fare transfer uses a different currency or exceeds the supported amount range."
							}
							value.price = price
						case "1":
							value.split = true
							value.tickets = append(value.tickets, match.alternative.Tickets...)
							price, ok := addFareMoney(value.price, transfer.price)
							if !ok {
								return nil, "A fare transfer uses a different currency or exceeds the supported amount range."
							}
							price, ok = addFareMoney(price, match.alternative.Price)
							if !ok {
								return nil, "Matching fares use different currencies or exceed the supported amount range."
							}
							value.price = price
							value.productRefs = append(value.productRefs, match.alternative.ProductRef)
							value.names = append(value.names, match.alternative.Name)
							value.conditions = append(value.conditions, match.alternative.Conditions...)
						case "2":
							transferPrice := transfer.price
							if transferPrice.Currency == "" {
								transferPrice.Currency = accumulation.price.Currency
								transferPrice.Exponent = accumulation.price.Exponent
							}
							if legIndex == 1 {
								// The first AB transfer replaces the A fare. Later AB
								// transfers are added to the already processed subtotal S.
								value.price = transferPrice
								value.tickets = nil
								value.productRefs = nil
								value.names = nil
								value.conditions = nil
								value.purchaseURL = transfer.purchaseURL
							} else {
								price, ok := addFareMoney(accumulation.price, transferPrice)
								if !ok {
									return nil, "A fare transfer uses a different currency or exceeds the supported amount range."
								}
								value.price = price
							}
						default:
							return nil, "The active fare catalogue contains an unsupported transfer type."
						}
						if transfer.ref != "" {
							fromLeg, toLeg := legIndex, legIndex+1
							if len(match.alternative.Tickets) > 0 {
								toLeg = match.alternative.Tickets[0].ToLeg
							}
							if prior := accumulation.tickets; len(prior) > 0 {
								fromLeg = prior[len(prior)-1].FromLeg
							}
							value.tickets = append(value.tickets, ctdf.FareTicketCoverage{OfferRef: transfer.offerRef, ProductRef: transfer.ref, ProductType: transfer.productType, FromLeg: fromLeg, ToLeg: toLeg})
							value.productRefs = append(value.productRefs, transfer.ref)
						}
						if transfer.name != "" {
							value.names = append(value.names, transfer.name)
						}
						value.conditions = append(value.conditions, transfer.conditions...)
						clearLegacyFareTransferState(&value)
						if value.purchaseURL != transfer.purchaseURL {
							value.purchaseURL = ""
						}
						if !appendFareAccumulation(&next, nextSeen, value, preserveAmounts) {
							return nil, "Too many distinct transfer entitlements apply to this itinerary."
						}
					}
				}
			}
		}
		accumulations = next
		if len(accumulations) == 0 {
			return nil, "No fare transfer option can be resolved for this itinerary."
		}
	}

	validAccumulations := accumulations[:0]
	for _, accumulation := range accumulations {
		if accumulation.price.AmountMinor < 0 {
			continue
		}
		validAccumulations = append(validAccumulations, accumulation)
	}
	accumulations = validAccumulations
	if len(accumulations) == 0 {
		return nil, "Transfer discounts would produce a negative total fare for this itinerary."
	}
	for index := range accumulations {
		if len(accumulations[index].productRefs) > 1 {
			accumulations[index].purchaseURL = ""
		}
	}
	result := make([]ctdf.FareQuoteAlternative, 0, len(accumulations))
	for _, accumulation := range accumulations {
		name := strings.Join(accumulation.names, " + ")
		if name == "" {
			name = "Fare for all transit legs"
		}
		productRef := ""
		if len(accumulation.productRefs) == 1 {
			productRef = accumulation.productRefs[0]
		}
		result = append(result, ctdf.FareQuoteAlternative{
			Eligibility: "eligible", Tickets: accumulation.tickets, Split: accumulation.split, ProductRef: productRef,
			ProductRefs: append([]string(nil), accumulation.productRefs...),
			Name:        name,
			Price:       accumulation.price,
			Conditions:  cleanFareConditions(accumulation.conditions),
			PurchaseURL: accumulation.purchaseURL,
		})
	}
	sort.Slice(result, func(i, j int) bool {
		a, b := result[i].Price, result[j].Price
		if a.Currency != b.Currency {
			return a.Currency < b.Currency
		}
		if a.Exponent != b.Exponent {
			return a.Exponent < b.Exponent
		}
		if a.AmountMinor != b.AmountMinor {
			return a.AmountMinor < b.AmountMinor
		}
		return strings.Join(result[i].ProductRefs, "\x00") < strings.Join(result[j].ProductRefs, "\x00")
	})
	first := result[0].Price
	for _, alternative := range result[1:] {
		if alternative.Price.Currency != first.Currency || alternative.Price.Exponent != first.Exponent {
			return nil, "Matching fares use different currencies and cannot be compared."
		}
	}
	return result[:min(len(result), maxFareOptions)], ""
}

func matchingFareTransferRules(catalogue *fareCatalogue, fromGroup, toGroup string, currentTransferCount int) []ctdf.FareTransferRule {
	if catalogue == nil {
		return nil
	}
	fromExact, toExact := false, false
	for _, rule := range catalogue.transferRules {
		fromExact = fromExact || (fromGroup != "" && rule.FromLegGroupRef == fromGroup)
		toExact = toExact || (toGroup != "" && rule.ToLegGroupRef == toGroup)
	}
	result := make([]ctdf.FareTransferRule, 0)
	for _, rule := range catalogue.transferRules {
		fromMatches := rule.FromLegGroupRef == fromGroup || (!fromExact && rule.FromLegGroupRef == "")
		toMatches := rule.ToLegGroupRef == toGroup || (!toExact && rule.ToLegGroupRef == "")
		if !fromMatches || !toMatches {
			continue
		}
		count := 1
		if rule.FromLegGroupRef == rule.ToLegGroupRef {
			if rule.TransferCount == nil {
				continue
			}
			count = *rule.TransferCount
			if count == -1 {
				count = int(^uint(0) >> 1)
			} else if count < currentTransferCount {
				continue
			}
		}
		result = append(result, rule)
	}
	return result
}

func fareTransferDurationMatches(rule ctdf.FareTransferRule, from, to ctdf.JourneyPlanRouteItem) (bool, bool) {
	if rule.DurationSeconds == nil {
		return true, true
	}
	fromDeparture, fromArrival := fareItemValidationTimes(from)
	toDeparture, toArrival := fareItemValidationTimes(to)
	var start, end time.Time
	switch rule.DurationType {
	case "0":
		start, end = fromDeparture, toArrival
	case "1":
		start, end = fromDeparture, toDeparture
	case "2":
		start, end = fromArrival, toDeparture
	case "3":
		start, end = fromArrival, toArrival
	default:
		return false, false
	}
	if start.IsZero() || end.IsZero() {
		return false, false
	}
	seconds := end.Sub(start).Seconds()
	return seconds >= 0 && seconds <= float64(*rule.DurationSeconds), true
}

func fareTransferProducts(catalogue *fareCatalogue, rule ctdf.FareTransferRule, rider, media string, age *int, cards []ctdf.FareCardSelection, travelTime time.Time) ([]fareTransferProduct, string) {
	productRefs := rule.ProductRefs
	if len(productRefs) == 0 && rule.ProductRef != "" {
		productRefs = []string{rule.ProductRef}
	}
	if len(productRefs) == 0 {
		return []fareTransferProduct{{price: ctdf.FareMoney{Currency: ""}, name: "Free transfer"}}, ""
	}
	riderRefs, _, riderFound, partialReason := resolveFarePassenger(catalogue, rider, age, cards, travelTime)
	mediaRefs, mediaFound := resolveFareMediaRefs(catalogue, media)
	if partialReason != "" {
		return nil, partialReason
	}
	if rider != "" && !riderFound {
		return nil, "The requested rider category is not present for a matching transfer fare."
	}
	if media != "" && !mediaFound {
		return nil, "The requested fare medium is not present for a matching transfer fare."
	}
	requestedRailcards := selectedFareRailcards(catalogue, riderRefs, cards, travelTime)
	result := make([]fareTransferProduct, 0)
	for _, productRef := range productRefs {
		product, exists := catalogue.products[productRef]
		if !exists {
			return nil, "A matching transfer rule references a missing fare product."
		}
		if !fareRiderMatches(catalogue, product.RiderRef, riderRefs, age != nil && rider == "" && product.RailTicket != nil, requestedRailcards) {
			continue
		}
		if media != "" && product.MediaRef != "" && !mediaRefs[product.MediaRef] {
			continue
		}
		if catalogue.transferOffers == nil {
			catalogue.transferOffers = make(map[string][]string)
			for id, offer := range catalogue.offers {
				catalogue.transferOffers[offer.ProductRef] = append(catalogue.transferOffers[offer.ProductRef], id)
			}
		}
		for _, id := range catalogue.transferOffers[productRef] {
			offer := catalogue.offers[id]
			if !fareOfferValidForProduct(offer, travelTime, product, nil) {
				continue
			}
			conditions := append([]string(nil), offer.SalesConditions...)
			if product.MediaRef != "" {
				if fareMedia, exists := catalogue.media[product.MediaRef]; exists {
					conditions = append(conditions, "Ticket medium: "+fareMedia.Name)
				}
			}
			if product.RiderRef != "" && !(product.RailTicket != nil && age != nil) {
				if category, exists := catalogue.riders[product.RiderRef]; exists {
					conditions = append(conditions, fareRiderCondition(category))
				}
			}
			for _, variant := range railFarePriceVariants(catalogue, product, offer.Price, travelTime, age, requestedRailcards, false, false) {
				if variant.partialReason != "" {
					partialReason = appendFareReason(partialReason, variant.partialReason)
					continue
				}
				result = append(result, fareTransferProduct{
					offerRef: id, productType: product.Type, ref: productRef, name: product.Name, price: variant.price,
					conditions: append(append([]string(nil), conditions...), variant.conditions...), purchaseURL: offer.SalesURL,
				})
			}
		}
	}
	if len(result) == 0 {
		return nil, "A matching transfer product has no eligible dated offer."
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].ref != result[j].ref {
			return result[i].ref < result[j].ref
		}
		if result[i].price.Currency != result[j].price.Currency {
			return result[i].price.Currency < result[j].price.Currency
		}
		return result[i].price.AmountMinor < result[j].price.AmountMinor
	})
	return result, ""
}

func cloneFareAccumulation(value fareAccumulation) fareAccumulation {
	value.tickets = slices.Clone(value.tickets)
	value.productRefs = append([]string(nil), value.productRefs...)
	value.names = append([]string(nil), value.names...)
	value.conditions = append([]string(nil), value.conditions...)
	return value
}

func setLegacyFareTransferState(value *fareAccumulation, match fareMatchedProduct, startItem int) {
	clearLegacyFareTransferState(value)
	if match.legacyTransferPolicy == nil {
		return
	}
	value.legacyProductRef = match.alternative.ProductRef
	value.legacyOfferRef = match.offerRef
	value.legacyTransferPolicy = match.legacyTransferPolicy
	value.legacyStartItem = startItem
}

func clearLegacyFareTransferState(value *fareAccumulation) {
	value.legacyProductRef = ""
	value.legacyOfferRef = ""
	value.legacyTransferPolicy = nil
	value.legacyStartItem = 0
}

func canContinueLegacyFare(accumulation fareAccumulation, match fareMatchedProduct, items []ctdf.JourneyPlanRouteItem, currentItem int) (bool, bool) {
	policy := accumulation.legacyTransferPolicy
	if policy == nil || match.legacyTransferPolicy == nil ||
		accumulation.legacyProductRef != match.alternative.ProductRef || accumulation.legacyOfferRef != match.offerRef {
		return false, true
	}
	transferCount := currentItem - accumulation.legacyStartItem
	if transferCount <= 0 {
		return false, true
	}
	if !policy.transfersUnlimited && (policy.maxTransfers == nil || transferCount > *policy.maxTransfers) {
		return false, true
	}
	if policy.transferDurationSeconds != nil {
		if accumulation.legacyStartItem < 0 || accumulation.legacyStartItem >= len(items) || currentItem < 0 || currentItem >= len(items) {
			return false, false
		}
		firstDeparture, _ := fareItemValidationTimes(items[accumulation.legacyStartItem])
		transferDeparture, _ := fareItemValidationTimes(items[currentItem])
		if firstDeparture.IsZero() || transferDeparture.IsZero() {
			return false, false
		}
		elapsed := transferDeparture.Sub(firstDeparture).Seconds()
		return elapsed >= 0 && elapsed <= float64(*policy.transferDurationSeconds), true
	}
	return true, true
}

func addFareMoney(left, right ctdf.FareMoney) (ctdf.FareMoney, bool) {
	if left.Currency == "" && left.AmountMinor == 0 {
		return right, true
	}
	if right.Currency == "" && right.AmountMinor == 0 {
		return left, true
	}
	maxInt64 := int64(^uint64(0) >> 1)
	minInt64 := -maxInt64 - 1
	if left.Currency != right.Currency || left.Exponent != right.Exponent ||
		(right.AmountMinor > 0 && left.AmountMinor > maxInt64-right.AmountMinor) ||
		(right.AmountMinor < 0 && left.AmountMinor < minInt64-right.AmountMinor) {
		return ctdf.FareMoney{}, false
	}
	left.AmountMinor += right.AmountMinor
	return left, true
}
