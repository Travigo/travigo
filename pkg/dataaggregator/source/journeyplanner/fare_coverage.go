package journeyplanner

import (
	"slices"
	"sort"
	"strings"

	"github.com/travigo/travigo/pkg/ctdf"
)

const maxFareOptions = 12

func excludeFare(quote *ctdf.FareQuote, offer, code string) {
	// Bound diagnostics independently of the number of offers considered.
	exclusion := ctdf.FareExclusion{OfferRef: offer, ReasonCode: code}
	if len(quote.Exclusions) < maxFareOptions && !slices.Contains(quote.Exclusions, exclusion) {
		quote.Exclusions = append(quote.Exclusions, exclusion)
	}
}

func cleanFareConditions(groups ...[]string) []string {
	var out []string
	for _, group := range groups {
		for _, condition := range group {
			condition = strings.TrimSpace(condition)
			if condition == "" || condition == "Rail route: ." || condition == "Route restriction: ." ||
				strings.HasPrefix(condition, "Return ") || strings.HasPrefix(condition, "Return:") ||
				condition == "Ticket requires 1 to 1 passengers" || slices.Contains(out, condition) {
				continue
			}
			out = append(out, condition)
		}
	}
	return out
}

// A fare that can change the price of the next leg must go through the
// transfer evaluator. Otherwise costs are additive across ticket boundaries.
func independentFareSegments(segments []effectiveFareSegment, matches [][]fareMatchedProduct, catalogues map[string]*fareCatalogue) bool {
	for i, segment := range segments {
		j := segment.item.Journey
		if j == nil || j.DataSource == nil {
			return false
		}
		c := catalogues[j.DataSource.DatasetID]
		if c == nil || len(c.transferRules) > 0 {
			return false
		}
		for _, m := range matches[i] {
			if m.legacyTransferPolicy != nil {
				return false
			}
		}
	}
	return true
}

func extendFarePath(prefix, ticket ctdf.FareQuoteAlternative) (ctdf.FareQuoteAlternative, bool) {
	if len(prefix.Tickets) == 0 {
		return ticket, true
	}
	price, ok := addFareMoney(prefix.Price, ticket.Price)
	if !ok {
		return ctdf.FareQuoteAlternative{}, false
	}
	tickets := append(slices.Clone(prefix.Tickets), ticket.Tickets...)
	refs := make([]string, 0, len(tickets))
	for _, t := range tickets {
		refs = append(refs, t.ProductRef)
	}
	return ctdf.FareQuoteAlternative{
		Eligibility: "eligible", Tickets: tickets, Split: true, ProductRefs: refs,
		Price: price, Name: prefix.Name + " + " + ticket.Name,
		Conditions: cleanFareConditions(prefix.Conditions, ticket.Conditions),
	}, true
}

// Each vertex represents a boarding boundary. An edge covers one or more
// complete segments. Prefixes reaching the same vertex have identical future
// choices, so only the best K per currency are needed to return the best K.
func bestFareCoverage(segments []effectiveFareSegment, matches [][]fareMatchedProduct, catalogues map[string]*fareCatalogue, rider, media string, age *int, cards []ctdf.FareCardSelection) ([]ctdf.FareQuoteAlternative, string) {
	paths := make([][]ctdf.FareQuoteAlternative, len(segments)+1)
	paths[0] = []ctdf.FareQuoteAlternative{{}}
	rail := make(map[*fareCatalogue]bool)
	for _, seg := range segments {
		c := catalogues[seg.item.Journey.DataSource.DatasetID]
		if _, seen := rail[c]; !seen {
			rail[c] = slices.ContainsFunc(c.rules, func(r ctdf.FareLegRule) bool { return r.RailConditions != nil })
		}
	}
	for start, seg := range segments {
		if len(paths[start]) == 0 {
			continue
		}
		c := catalogues[seg.item.Journey.DataSource.DatasetID]
		if c.reason != "" || len(c.caps) > 0 {
			continue
		}
		items := slices.Clone(seg.originalItems)
		for end := start; end < len(segments); end++ {
			choices := matches[start]
			if end > start {
				next := segments[end]
				if !rail[c] || catalogues[next.item.Journey.DataSource.DatasetID] != c {
					break
				}
				_, alight, _, _, ok := fareItemEndpointCalls(segments[end-1].item)
				board, _, _, _, boardOK := fareItemEndpointCalls(next.item)
				if !ok || !boardOK || alight == nil || board == nil || alight.StopRef == "" || alight.StopRef != board.StopRef {
					break
				}
				items = append(items, next.originalItems...)
				through, reason := makeEffectiveFareSegment(items, start, catalogues)
				if reason != "" {
					break
				}
				through.firstLeg = seg.firstLeg
				through.railThrough = true
				departure, _ := fareItemValidationTimes(through.item)
				choices = nil
				calculateFareSegment(departure, through, catalogues, rider, media, age, cards, &choices, nil)
			}
			// Remove duplicate matches for multiple rules granting the same ticket.
			seen := map[string]bool{}
			for _, choice := range choices {
				a := choice.alternative
				if a.Eligibility != "eligible" || len(a.Tickets) == 0 {
					continue
				}
				key := choice.offerRef + "\x00" + strings.Join(a.Conditions, "\x00")
				if seen[key] {
					continue
				}
				seen[key] = true
				for _, prefix := range paths[start] {
					combined, ok := extendFarePath(prefix, a)
					if !ok {
						continue
					}
					candidates := paths[end+1]
					if len(candidates) > 0 && (candidates[0].Price.Currency != combined.Price.Currency || candidates[0].Price.Exponent != combined.Price.Exponent) {
						return nil, "Matching tickets use different currencies and cannot be compared."
					}
					pos := sort.Search(len(candidates), func(i int) bool { return lessFareOption(combined, candidates[i]) })
					if pos < maxFareOptions {
						candidates = slices.Insert(candidates, pos, combined)
						paths[end+1] = candidates[:min(len(candidates), maxFareOptions)]
					}
				}
			}
		}
	}
	if len(paths[len(segments)]) == 0 {
		return nil, "No verified combination of tickets covers the whole journey."
	}
	return paths[len(segments)], ""
}

func lessFareOption(a, b ctdf.FareQuoteAlternative) bool {
	if a.Price.AmountMinor != b.Price.AmountMinor {
		return a.Price.AmountMinor < b.Price.AmountMinor
	}
	if len(a.Tickets) != len(b.Tickets) {
		return len(a.Tickets) < len(b.Tickets)
	}
	for i, t := range a.Tickets {
		if t.OfferRef != b.Tickets[i].OfferRef {
			return t.OfferRef < b.Tickets[i].OfferRef
		}
	}
	return strings.Join(a.Conditions, "\x00") < strings.Join(b.Conditions, "\x00")
}
