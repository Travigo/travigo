package journeyplanner

import (
	"slices"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataaggregator/query"
)

// A boundary counts paid legs from the home end, so outward and inbound
// tickets can be matched even when the two itineraries differ.
type fareDirection struct {
	legs        int
	singles     map[int][]pricedSpan
	returns     map[int][]returnSpan
	assumptions []string
}

type pricedSpan struct {
	end    int
	option ctdf.FareQuoteAlternative
}

type returnSpan struct {
	end       int
	catalogue *fareCatalogue
	item      ctdf.JourneyPlanRouteItem
	matches   map[returnKey]ctdf.FareQuoteAlternative
}

// Both halves must qualify under the same rule, offer and passenger discount.
type returnKey struct {
	ruleIndex      int
	offer, variant string
	beforeMinimum  ctdf.FareMoney
}

func (c *fareCatalogue) hasReturns() bool {
	if c == nil || c.reason != "" || len(c.caps) > 0 {
		return false
	}
	for _, p := range c.products {
		if p.Type == ctdf.FareProductTypeReturn {
			return true
		}
	}
	return false
}

func priceDirection(plan ctdf.JourneyPlan, inbound bool, catalogues map[string]*fareCatalogue, q query.JourneyPlan) fareDirection {
	items := planJourneyItems(plan)
	d := fareDirection{legs: len(items), singles: map[int][]pricedSpan{}, returns: map[int][]returnSpan{}}
	if plan.Fare != nil {
		d.assumptions = plan.Fare.PassengerAssumptions
	}
	addSingle := func(start, end int, quote *ctdf.FareQuote) {
		if quote == nil || quote.Price == nil || len(quote.Alternatives) == 0 {
			return
		}
		a := quote.Alternatives[0]
		a.Tickets = slices.Clone(a.Tickets)
		for i := range a.Tickets {
			t := &a.Tickets[i]
			t.FromLeg += start
			t.ToLeg += start
			if inbound {
				t.ReturnFromLeg, t.ReturnToLeg = t.FromLeg, t.ToLeg
				t.FromLeg, t.ToLeg = 0, 0
			}
		}
		if inbound {
			start, end = d.legs-end, d.legs-start
		}
		d.singles[start] = append(d.singles[start], pricedSpan{end, a})
	}
	addSingle(0, len(items), plan.Fare)
	segments, reason := buildEffectiveFareSegments(items, catalogues)
	if reason != "" {
		return d
	}
	// Keep full-direction transfer pricing. Also price each uninterrupted
	// catalogue separately, so bus singles can flank a rail return.
	for start := 0; start < len(segments); {
		seg := segments[start]
		if seg.item.Journey.DataSource == nil {
			break
		}
		c := catalogues[seg.item.Journey.DataSource.DatasetID]
		end := start + 1
		for end < len(segments) && segments[end].item.Journey.DataSource != nil && catalogues[segments[end].item.Journey.DataSource.DatasetID] == c {
			end++
		}
		lo, hi := seg.firstLeg, len(items)
		if end < len(segments) {
			hi = segments[end].firstLeg
		}
		if lo != 0 || hi != len(items) {
			sub := ctdf.JourneyPlan{RouteItems: items[lo:hi], StartTime: items[lo].StartTime}
			addSingle(lo, hi, calculatePlanFare(sub, catalogues, q.FareRider, q.FareMedia, q.FareAge, q.FareCards))
		}
		if !c.hasReturns() {
			start = end
			continue
		}
		for i := start; i < end; i++ {
			for j := i; j < end; j++ {
				span := segments[i]
				a, b := span.firstLeg, segments[j].firstLeg+len(segments[j].originalItems)
				if j > i {
					if segments[j-1].item.DestinationStopRef != segments[j].item.OriginStopRef || segments[j].item.OriginStopRef == "" {
						break
					}
					span, reason = makeEffectiveFareSegment(items[a:b], i, catalogues)
					if reason != "" {
						break
					}
					span.railThrough = true
				}
				departure, _ := fareItemValidationTimes(span.item)
				if end-start > 1 && (i != start || j != end-1) && len(c.transferRules) == 0 {
					span.firstLeg = 0
					single := calculateFareSegment(departure, span, catalogues, q.FareRider, q.FareMedia, q.FareAge, q.FareCards, nil, nil)
					addSingle(a, b, single)
				}
				span.firstLeg = a
				span.returnTicket = true
				span.inbound = inbound
				var matches []fareMatchedProduct
				calculateFareSegment(departure, span, catalogues, q.FareRider, q.FareMedia, q.FareAge, q.FareCards, &matches, nil)
				if len(matches) == 0 {
					continue
				}
				if inbound {
					a, b = d.legs-b, d.legs-a
				}
				offers := make(map[returnKey]ctdf.FareQuoteAlternative, len(matches))
				for _, m := range matches {
					price := m.alternative.Price
					price.AmountMinor -= m.minimumAdjustment
					offers[returnKey{m.ruleIndex, m.offerRef, m.variant, price}] = m.alternative
				}
				d.returns[a] = append(d.returns[a], returnSpan{b, c, span.item, offers})
			}
		}
		start = end
	}
	return d
}

func returnWindow(product ctdf.FareProduct, out, back ctdf.JourneyPlanRouteItem) bool {
	depart, _ := fareItemValidationTimes(out)
	returning, _ := fareItemValidationTimes(back)
	if depart.IsZero() || returning.Before(depart) {
		return false
	}
	first, last := fareRailCalendarDate(depart, out.Journey), fareRailCalendarDate(returning, back.Journey)
	if product.RailTicket == nil {
		// Older NeTEx catalogues do not distinguish day and period returns.
		return first.Equal(last)
	}
	v := product.RailTicket.Validity
	if v == nil || v.ReturnAfterWeekday != "" || v.ReturnDays+v.ReturnMonths <= 0 {
		return false
	}
	earliest := first.AddDate(0, v.ReturnAfterMonths, v.ReturnAfterDays)
	limit := first.AddDate(0, v.ReturnMonths, v.ReturnDays)
	// AddDate normalises 31 January into March. A calendar month ends
	// at the next month boundary when there is no corresponding date.
	if v.ReturnMonths > 0 && v.ReturnDays == 0 && limit.Day() != first.Day() {
		limit = limit.AddDate(0, 0, 1-limit.Day())
	}
	return !last.Before(earliest) && last.Before(limit)
}

func sharedReturn(out, back returnSpan) (ctdf.FareQuoteAlternative, bool) {
	var best ctdf.FareQuoteAlternative
	if out.catalogue != back.catalogue {
		return best, false
	}
	for key, option := range out.matches {
		inbound, ok := back.matches[key]
		if !ok || inbound.ProductRef != option.ProductRef {
			continue
		}
		product := out.catalogue.products[option.ProductRef]
		rule := out.catalogue.rules[key.ruleIndex]
		// Never assume that a wildcard service fare covers an unrelated trip
		// back. Zone-based returns may use different stops in the same zones.
		if (product.RailTicket != nil || rule.OriginRef == "") && out.item.OriginStopRef != back.item.DestinationStopRef {
			continue
		}
		if (product.RailTicket != nil || rule.DestinationRef == "") && out.item.DestinationStopRef != back.item.OriginStopRef {
			continue
		}
		if !returnWindow(product, out.item, back.item) {
			continue
		}
		// The underlying discounted price matches. One ticket must meet
		// both directions' railcard minimums, without charging either twice.
		option.Price.AmountMinor = max(option.Price.AmountMinor, inbound.Price.AmountMinor)
		option.Tickets = slices.Clone(option.Tickets)
		t := inbound.Tickets[0]
		option.Tickets[0].ReturnFromLeg, option.Tickets[0].ReturnToLeg = t.FromLeg, t.ToLeg
		option.Conditions = cleanFareConditions(option.Conditions, inbound.Conditions)
		if len(best.Tickets) == 0 || lessFareOption(option, best) {
			best = option
		}
	}
	return best, len(best.Tickets) > 0
}

func roundTripFare(out, back fareDirection) *ctdf.FareQuote {
	// Retain the best complete price with and without a shared ticket.
	type state struct {
		i, j   int
		shared bool
	}
	paths := map[state]ctdf.FareQuoteAlternative{{}: {}}
	for i := 0; i <= out.legs; i++ {
		for j := 0; j <= back.legs; j++ {
			for _, shared := range []bool{false, true} {
				prefix, ok := paths[state{i, j, shared}]
				if !ok {
					continue
				}
				extend := func(to state, a ctdf.FareQuoteAlternative) {
					next, ok := extendFarePath(prefix, a)
					if !ok {
						return
					}
					if prev, found := paths[to]; !found || lessFareOption(next, prev) {
						paths[to] = next
					}
				}
				for _, a := range out.singles[i] {
					extend(state{a.end, j, shared}, a.option)
				}
				for _, b := range back.singles[j] {
					extend(state{i, b.end, shared}, b.option)
				}
				for _, a := range out.returns[i] {
					for _, b := range back.returns[j] {
						if ticket, ok := sharedReturn(a, b); ok {
							extend(state{a.end, b.end, true}, ticket)
						}
					}
				}
			}
		}
	}
	quote := &ctdf.FareQuote{Certainty: ctdf.FareCertaintyComputed, Availability: ctdf.FareAvailabilityUnknown, PassengerAssumptions: uniqueFareNames(slices.Concat(out.assumptions, back.assumptions))}
	for _, shared := range []bool{true, false} {
		a, ok := paths[state{out.legs, back.legs, shared}]
		if !ok || len(a.Tickets) == 0 || out.legs == 0 || back.legs == 0 {
			continue
		}
		if quote.Price != nil && (quote.Price.Currency != a.Price.Currency || quote.Price.Exponent != a.Price.Exponent) {
			return partialFare("Tickets use different currencies and cannot be compared.")
		}
		if quote.Price == nil || lessFareOption(a, quote.Alternatives[0]) {
			quote.Alternatives = slices.Insert(quote.Alternatives, 0, a)
			quote.Price = &a.Price
		} else {
			quote.Alternatives = append(quote.Alternatives, a)
		}
	}
	if quote.Price == nil {
		return partialFare("No verified ticket combination covers both directions.")
	}
	return quote
}
