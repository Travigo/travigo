package journeyplanner

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
)

func addFareQuotes(ctx context.Context, plans []ctdf.JourneyPlan, rider, media string, age *int, cards []ctdf.FareCardSelection) map[string]*fareCatalogue {
	started := time.Now()
	catalogues := map[string]*fareCatalogue{}
	scheduleItems := map[string][]ctdf.JourneyPlanRouteItem{}
	for index := range plans {
		for _, item := range planJourneyItems(plans[index]) {
			if item.Journey == nil || item.Journey.DataSource == nil {
				continue
			}
			datasetID := item.Journey.DataSource.DatasetID
			if datasetID != "" {
				scheduleItems[datasetID] = append(scheduleItems[datasetID], item)
			}
		}
	}
	heads, headErrors := activeFareVersionHeads(ctx, slices.Collect(maps.Keys(scheduleItems)))
	schedulesByHead := make(map[*ctdf.FareVersionHead][]string)
	for schedule := range scheduleItems {
		if head := heads[schedule]; head != nil {
			schedulesByHead[head] = append(schedulesByHead[head], schedule)
			continue
		}
		reason := "No active fare catalogue is available for this schedule."
		if headErrors[schedule] != nil {
			reason = "The active fare catalogue could not be found."
		}
		catalogues[schedule] = &fareCatalogue{reason: reason}
	}
	// A through fare can use endpoints from multiple schedules linked to one version.
	loadedRules := 0
	for head, schedules := range schedulesByHead {
		var items []ctdf.JourneyPlanRouteItem
		for _, schedule := range schedules {
			items = append(items, scheduleItems[schedule]...)
		}
		catalogue := loadFareCatalogueForHead(ctx, head, items, rider, media, age, cards)
		loadedRules += len(catalogue.rules)
		for _, schedule := range schedules {
			catalogues[schedule] = catalogue
		}
	}
	loaded := time.Now()
	outcomes := map[ctdf.FareCertainty]int{}
	exclusions := map[string]int{}
	for index := range plans {
		plans[index].Fare = calculatePlanFare(plans[index], catalogues, rider, media, age, cards)
		q := plans[index].Fare
		outcomes[q.Certainty]++
		for _, e := range q.Exclusions {
			exclusions[e.ReasonCode]++
		}
	}
	log.Debug().Int("fare_catalogues", len(schedulesByHead)).Int("fare_rules", loadedRules).Dur("catalogue_load", loaded.Sub(started)).Dur("quote_elapsed", time.Since(started)).Interface("outcomes", outcomes).Interface("sampled_exclusions", exclusions).Msg("Journey fare evaluation")
	return catalogues
}

type fareMatchedProduct struct {
	minimumAdjustment    int64
	ruleIndex            int
	variant              string
	alternative          ctdf.FareQuoteAlternative
	legGroupRef          string
	offerRef             string
	legacyTransferPolicy *legacyFareTransferPolicy
}

type legacyFareTransferPolicy struct {
	maxTransfers            *int
	transfersUnlimited      bool
	transferDurationSeconds *int64
}

func legacyFareTransferPolicyForProduct(product ctdf.FareProduct) *legacyFareTransferPolicy {
	if product.MaxTransfers == nil && !product.TransfersUnlimited && product.TransferDurationSeconds == nil {
		return nil
	}
	return &legacyFareTransferPolicy{
		maxTransfers:            product.MaxTransfers,
		transfersUnlimited:      product.TransfersUnlimited,
		transferDurationSeconds: product.TransferDurationSeconds,
	}
}

func calculatePlanFare(plan ctdf.JourneyPlan, catalogues map[string]*fareCatalogue, rider, media string, age *int, cards []ctdf.FareCardSelection) *ctdf.FareQuote {
	journeyItems := planJourneyItems(plan)
	if len(journeyItems) == 0 {
		return unavailableFare("This itinerary has no fareable transit leg.")
	}
	if len(journeyItems) > 1 {
		segments, reason := buildEffectiveFareSegments(journeyItems, catalogues)
		if reason != "" {
			return partialFare(reason)
		}
		quote := &ctdf.FareQuote{Certainty: ctdf.FareCertaintyComputed, Availability: ctdf.FareAvailabilityUnknown}
		perLegMatches := make([][]fareMatchedProduct, len(segments))
		segmentQuotes := make([]*ctdf.FareQuote, len(segments))
		allSameCatalogue := true
		var firstCatalogue *fareCatalogue
		for _, item := range journeyItems {
			if item.Journey == nil || item.Journey.DataSource == nil {
				continue
			}
			catalogue := catalogues[item.Journey.DataSource.DatasetID]
			if catalogue == nil {
				allSameCatalogue = false
				continue
			}
			if firstCatalogue == nil {
				firstCatalogue = catalogue
			} else if catalogue != firstCatalogue {
				allSameCatalogue = false
			}
		}
		for index, segment := range segments {
			item := segment.item
			scope := []ctdf.JourneyPlanRouteItem(nil)
			if allSameCatalogue {
				scope = journeyItems
			}
			valuationTime, _ := fareItemValidationTimes(segment.item)
			if valuationTime.IsZero() {
				valuationTime = plan.StartTime
			}
			componentQuote := calculateFareSegment(valuationTime, segment, catalogues, rider, media, age, cards, &perLegMatches[index], scope)
			segmentQuotes[index] = componentQuote
			for _, excluded := range componentQuote.Exclusions {
				excludeFare(quote, excluded.OfferRef, excluded.ReasonCode)
			}
			for _, assumption := range componentQuote.PassengerAssumptions {
				if !containsFareRef(quote.PassengerAssumptions, assumption) {
					quote.PassengerAssumptions = append(quote.PassengerAssumptions, assumption)
				}
			}
			component := ctdf.FareQuoteComponent{Certainty: componentQuote.Certainty, Reason: componentQuote.Reason}
			if item.Journey != nil {
				if len(segment.originalItems) == 1 {
					component.JourneyRef = segment.originalItems[0].Journey.PrimaryIdentifier
				} else {
					for _, original := range segment.originalItems {
						if original.Journey != nil {
							component.JourneyRefs = append(component.JourneyRefs, original.Journey.PrimaryIdentifier)
						}
					}
				}
				if len(segment.originalItems) > 0 && segment.originalItems[0].Journey != nil {
					component.ServiceRef = segment.originalItems[0].Journey.ServiceRef
				}
				component.StartTime = item.StartTime
				component.ArrivalTime = item.ArrivalTime
				if origin, _, _, _, ok := fareItemEndpointCalls(item); ok && origin != nil {
					component.OriginStopRef = origin.StopRef
				}
				if _, destination, _, _, ok := fareItemEndpointCalls(item); ok && destination != nil {
					component.DestinationRef = destination.StopRef
				}
			}
			component.Price = componentQuote.Price
			component.Alternatives = componentQuote.Alternatives
			quote.Components = append(quote.Components, component)
		}
		if len(segments) == 1 {
			segmentQuotes[0].Components = quote.Components
			return segmentQuotes[0]
		}
		segmentItems := make([]ctdf.JourneyPlanRouteItem, len(segments))
		for index := range segments {
			segmentItems[index] = segments[index].item
		}
		var combined []ctdf.FareQuoteAlternative
		if independentFareSegments(segments, perLegMatches, catalogues) {
			combined, reason = bestFareCoverage(segments, perLegMatches, catalogues, rider, media, age, cards)
		} else {
			combined, reason = combineFareLegs(segmentItems, perLegMatches, catalogues, allSameCatalogue, rider, media, age, cards)
		}
		if len(combined) == 0 && reason == "" {
			reason = "The fare catalogue does not contain enough leg and transfer detail to calculate a total."
		}
		if reason != "" {
			quote.Certainty = ctdf.FareCertaintyPartial
			quote.Reason = reason
			return quote
		}
		// An eligible through ticket can cover a stop with no individual ticket.
		quote.Alternatives = combined
		quote.Price = &quote.Alternatives[0].Price
		for _, item := range journeyItems {
			if item.Journey != nil && item.Journey.DataSource != nil {
				quote.Source = item.Journey.DataSource.ProviderName
				if quote.Source == "" {
					quote.Source = item.Journey.DataSource.DatasetID
				}
				break
			}
		}
		return quote
	}
	segment := effectiveFareSegment{item: journeyItems[0], originalItems: journeyItems, coveredCalls: fareItemCoveredCalls(journeyItems[0]), operatorRefs: fareOperatorRefsForItems(journeyItems)}
	departure, _ := fareItemValidationTimes(segment.item)
	return calculateFareSegment(departure, segment, catalogues, rider, media, age, cards, nil, nil)
}

func unavailableFare(reason string) *ctdf.FareQuote {
	return &ctdf.FareQuote{
		Certainty:    ctdf.FareCertaintyUnavailable,
		Availability: ctdf.FareAvailabilityUnknown,
		Reason:       reason,
	}
}

func appendFareReason(current, next string) string {
	if next == "" {
		return current
	}
	if current == "" {
		return next
	}
	if strings.Contains(current, next) {
		return current
	}
	return current + " " + next
}

func partialFare(reason string) *ctdf.FareQuote {
	return &ctdf.FareQuote{
		Certainty:    ctdf.FareCertaintyPartial,
		Availability: ctdf.FareAvailabilityUnknown,
		Reason:       reason,
	}
}
