package journeyplanner

import (
	"fmt"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
)

var pricingTime = time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

func pricingTrip(stops ...string) (ctdf.JourneyPlan, *fareCatalogue) {
	c := &fareCatalogue{
		datasetID: "fares",
		products:  map[string]ctdf.FareProduct{},
		offers:    map[string]ctdf.FareOffer{},
		locations: map[string]ctdf.FareLocation{},
	}
	p := ctdf.JourneyPlan{StartTime: pricingTime}
	for i, stop := range stops {
		c.locations[stop] = ctdf.FareLocation{FareRecord: ctdf.FareRecord{PrimaryIdentifier: stop}, StopRefs: []string{stop}}
		if i == 0 {
			continue
		}
		start := pricingTime.Add(time.Duration(i-1) * time.Hour)
		end := start.Add(45 * time.Minute)
		j := &ctdf.Journey{
			PrimaryIdentifier: fmt.Sprintf("train-%d", i),
			DataSource:        &ctdf.DataSourceReference{DatasetID: "schedule"},
			OperatorRef:       "gb-toc-XC", ServiceRef: "service",
			DepartureTimezone: "Europe/London",
			Calls: []ctdf.JourneyCall{
				{StopRef: stops[i-1], Departure: ctdf.ServiceTimeAt(start.Clock())},
				{StopRef: stop, Arrival: ctdf.ServiceTimeAt(end.Clock())},
			},
		}
		p.RouteItems = append(p.RouteItems, ctdf.JourneyPlanRouteItem{
			Journey: j, OriginStopRef: stops[i-1], DestinationStopRef: stop,
			JourneyDestinationStopIndex: 1, StartTime: start, ArrivalTime: end,
		})
		p.ArrivalTime = end
	}
	return p, c
}

func pricingTicket(c *fareCatalogue, id, from, to string, amount int64, kind ctdf.FareProductType) {
	record := ctdf.FareRecord{PrimaryIdentifier: id}
	c.products[id] = ctdf.FareProduct{
		FareRecord: record, Name: id, Type: kind, Class: ctdf.FareClassStandard,
		RailTicket: &ctdf.FareRailTicket{TicketCode: id},
	}
	c.offers[id] = ctdf.FareOffer{
		FareRecord: record, ProductRef: id,
		Price: ctdf.FareMoney{Currency: "GBP", Exponent: 2, AmountMinor: amount},
	}
	c.rules = append(c.rules, ctdf.FareLegRule{
		OriginRef: from, DestinationRef: to, ProductRef: id, OfferRef: id,
		RailConditions: &ctdf.FareRailConditions{TicketCode: id, RouteCode: "00000"},
	})
}

func pricingQuote(p ctdf.JourneyPlan, c *fareCatalogue) *ctdf.FareQuote {
	return calculatePlanFare(p, map[string]*fareCatalogue{"schedule": c}, "", "", nil, nil)
}

func pricingExpectTotal(t *testing.T, q *ctdf.FareQuote, want int64) {
	t.Helper()
	if q.Certainty != ctdf.FareCertaintyComputed || q.Price == nil || q.Price.AmountMinor != want {
		t.Errorf("want computed %dp, got %s price=%+v options=%d reason=%s", want, q.Certainty, q.Price, len(q.Alternatives), q.Reason)
	}
}

func TestFareReturnDoesNotSuppressSingle(t *testing.T) {
	p, c := pricingTrip("A", "B")
	pricingTicket(c, "SDS", "A", "B", 500, ctdf.FareProductTypeSingleRide)
	pricingExpectTotal(t, pricingQuote(p, c), 500)
	pricingTicket(c, "SDR", "A", "B", 800, ctdf.FareProductTypeReturn)
	pricingExpectTotal(t, pricingQuote(p, c), 500)
}

func TestFarePartialMustNotExposeTripTotal(t *testing.T) {
	p, c := pricingTrip("A", "B", "C")
	pricingTicket(c, "SDS", "A", "B", 500, ctdf.FareProductTypeSingleRide)
	c.rules[0].UnresolvedConstraints = []string{"unknown routing condition"}
	pricingTicket(c, "SOS", "B", "C", 400, ctdf.FareProductTypeSingleRide)
	q := pricingQuote(p, c)
	if q.Price != nil || q.Certainty != ctdf.FareCertaintyPartial {
		t.Errorf("want partial with no total, got %s price=%+v reason=%s", q.Certainty, q.Price, q.Reason)
	}
}

func TestFareConsiderThroughRailTicket(t *testing.T) {
	p, c := pricingTrip("A", "B", "C")
	pricingTicket(c, "SDS", "A", "B", 500, ctdf.FareProductTypeSingleRide)
	pricingTicket(c, "SOS", "B", "C", 400, ctdf.FareProductTypeSingleRide)
	pricingTicket(c, "SVS", "A", "C", 600, ctdf.FareProductTypeSingleRide)
	pricingExpectTotal(t, pricingQuote(p, c), 600)
}

func TestFareWalkDoesNotChangeBoardingDate(t *testing.T) {
	p, c := pricingTrip("A", "B")
	pricingTicket(c, "SDS", "A", "B", 500, ctdf.FareProductTypeSingleRide)
	offer := c.offers["SDS"]
	offer.SalesValidFrom = pricingTime.Add(-12 * time.Hour)
	c.offers["SDS"] = offer
	item := p.RouteItems[0]
	item.StartTime = offer.SalesValidFrom.Add(5 * time.Minute)
	item.ArrivalTime = item.StartTime.Add(45 * time.Minute)
	item.Journey.Calls[0].Departure = ctdf.ServiceTimeAt(item.StartTime.Clock())
	item.Journey.Calls[1].Arrival = ctdf.ServiceTimeAt(item.ArrivalTime.Clock())
	p.StartTime, p.ArrivalTime = item.StartTime, item.ArrivalTime
	p.RouteItems = []ctdf.JourneyPlanRouteItem{item}
	pricingExpectTotal(t, pricingQuote(p, c), 500)
	p.StartTime = item.StartTime.Add(-10 * time.Minute)
	p.RouteItems = []ctdf.JourneyPlanRouteItem{{StartTime: p.StartTime, ArrivalTime: item.StartTime}, item}
	pricingExpectTotal(t, pricingQuote(p, c), 500)
}

func TestFareBODSStageWithNamespace(t *testing.T) {
	// Single applicable feed, with no direct zone-to-stop link.
	locations := map[string]ctdf.FareLocation{
		"stage": {FareRecord: ctdf.FareRecord{SourceIdentifier: "bods-feed-17:123"}, Type: ctdf.FareLocationTypeStage, ParentRef: "zone"},
		"zone":  {Type: ctdf.FareLocationTypeZone},
	}
	refs := map[string]bool{}
	addFareEndpointRefs(refs, "stop", ctdf.FareLocationIdentifier("schedule", ctdf.FareLocationTypeStage, "123"), locations)
	if !refs["zone"] {
		t.Errorf("missing zone from endpoint lookup: %v", refs)
	}
}

func TestFareIndependentLegsAvoidCartesianLimit(t *testing.T) {
	p, c := pricingTrip("A", "B", "C")
	for i := 0; i < 17; i++ {
		pricingTicket(c, fmt.Sprintf("A%02d", i), "A", "B", 500+int64(i), ctdf.FareProductTypeSingleRide)
		pricingTicket(c, fmt.Sprintf("B%02d", i), "B", "C", 400+int64(i), ctdf.FareProductTypeSingleRide)
	}
	pricingExpectTotal(t, pricingQuote(p, c), 900)
}

func TestFareRestrictedOffersCannotUndercutEligibleTicket(t *testing.T) {
	p, c := pricingTrip("Cambridge", "Ely")
	pricingTicket(c, "SDS", "Cambridge", "Ely", 590, ctdf.FareProductTypeSingleRide)
	pricingTicket(c, "CDS", "Cambridge", "Ely", 340, ctdf.FareProductTypeSingleRide)
	c.rules[1].RailConditions.RouteCode = "12345"
	c.rules[1].RailConditions.Route = &ctdf.FareRailRoute{Description: "GREATER ANG ONLY"}
	pricingTicket(c, "SOS", "Cambridge", "Ely", 200, ctdf.FareProductTypeSingleRide)
	c.rules[2].RailConditions.TOCSpecificTickets = []ctdf.FareRailTOCTicket{{Direction: "O", TOCType: "M", TOCCode: "LE"}}
	q := pricingQuote(p, c)
	pricingExpectTotal(t, q, 590)
	if len(q.Alternatives) != 1 || q.Alternatives[0].Tickets[0].OfferRef != "SDS" {
		t.Fatalf("ineligible offers %+v", q)
	}
}

func TestFareThroughCoverageRespectsChangesAndSplits(t *testing.T) {
	p, c := pricingTrip("A", "B", "C", "D")
	pricingTicket(c, "SVS", "A", "C", 600, ctdf.FareProductTypeSingleRide)
	pricingTicket(c, "SDS", "C", "D", 400, ctdf.FareProductTypeSingleRide)
	q := pricingQuote(p, c)
	pricingExpectTotal(t, q, 1000)
	if len(q.Alternatives) != 1 {
		t.Fatal(q)
	}
	a := q.Alternatives[0]
	if !a.Split || len(a.Tickets) != 2 || a.Tickets[0].FromLeg != 1 || a.Tickets[0].ToLeg != 2 || a.Tickets[1].FromLeg != 3 {
		t.Fatal(a)
	}
	c.rules[0].RailConditions.Restrictions = []ctdf.FareRailRestriction{{Code: "NO", ChangeAllowed: false}}
	if q := pricingQuote(p, c); q.Price != nil || len(q.Alternatives) != 0 {
		t.Fatalf("forbidden change priced: %+v", q)
	}
}

func TestFareStageDoesNotGuessBetweenFeeds(t *testing.T) {
	locations := map[string]ctdf.FareLocation{
		"one": {StageNumber: "1", SourceNamespace: "bods-feed-1", ParentRef: "a", Type: ctdf.FareLocationTypeStage},
		"two": {StageNumber: "1", SourceNamespace: "bods-feed-2", ParentRef: "b", Type: ctdf.FareLocationTypeStage},
	}
	if got := matchingStageParent("1", "stop", locations); got != "" {
		t.Fatalf("ambiguous parent %q", got)
	}
	c := &fareCatalogue{locations: locations, rules: []ctdf.FareLegRule{
		{FareRecord: ctdf.FareRecord{SourceIdentifier: "bods-feed-1:rule"}, OriginRef: "a", RouteRef: "7"},
		{FareRecord: ctdf.FareRecord{SourceIdentifier: "bods-feed-2:rule"}, OriginRef: "b", RouteRef: "8"},
	}}
	journey := &ctdf.Journey{ServiceRef: "7"}
	ref := ctdf.FareLocationIdentifier("schedule", ctdf.FareLocationTypeStage, "1")
	if got := c.resolveStage(ref, "stop", journey, true); got != "a" {
		t.Fatalf("route 7 resolved %q", got)
	}
	c.rules[1].RouteRef = "7"
	if got := c.resolveStage(ref, "stop", journey, true); got != ref {
		t.Fatalf("ambiguous route resolved %q", got)
	}
}

func TestFareTransferStateDoesNotMultiplyEquivalentTickets(t *testing.T) {
	p, c := pricingTrip("A", "B", "C")
	for i := 0; i < 20; i++ {
		pricingTicket(c, fmt.Sprintf("A%d", i), "A", "B", 500-int64(i), ctdf.FareProductTypeSingleRide)
		pricingTicket(c, fmt.Sprintf("B%d", i), "B", "C", 400-int64(i), ctdf.FareProductTypeSingleRide)
		c.rules[2*i].LegGroupRef = "a"
		c.rules[2*i+1].LegGroupRef = "b"
	}
	c.transferRules = []ctdf.FareTransferRule{{FromLegGroupRef: "a", ToLegGroupRef: "b", TransferType: "0"}}
	q := pricingQuote(p, c)
	pricingExpectTotal(t, q, 481)
	if len(q.Alternatives) != 1 || q.Alternatives[0].Tickets[0].ToLeg != 2 {
		t.Fatal(q)
	}
}

func TestFareTravelWindowIndependentOfSalesWindow(t *testing.T) {
	offer := ctdf.FareOffer{
		SalesValidFrom: pricingTime.Add(-2 * time.Hour), SalesValidTo: pricingTime.Add(-time.Hour),
		UsageValidFrom: pricingTime, UsageValidToExclusive: pricingTime.Add(time.Hour),
	}
	for _, at := range []time.Time{pricingTime.Add(-time.Hour), pricingTime, pricingTime.Add(time.Hour)} {
		if fareOfferValidForProduct(offer, at, ctdf.FareProduct{}, nil) != at.Equal(pricingTime) {
			t.Fatalf("wrong travel eligibility at %v", at)
		}
	}
}

func TestFareVerifiedFreeSingleCanWin(t *testing.T) {
	p, c := pricingTrip("A", "B")
	pricingTicket(c, "free", "A", "B", 0, ctdf.FareProductTypeSingleRide)
	pricingTicket(c, "regular", "A", "B", 250, ctdf.FareProductTypeSingleRide)
	q := pricingQuote(p, c)
	pricingExpectTotal(t, q, 0)
	if len(q.Alternatives) != 2 || q.Alternatives[0].Tickets[0].OfferRef != "free" {
		t.Fatalf("unexpected options %+v", q.Alternatives)
	}
}
