package journeyplanner

import (
	"net/http"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataaggregator/query"
	"github.com/travigo/travigo/pkg/departuregraph"
)

func testReturnPrice(t *testing.T, out, back ctdf.JourneyPlan, catalogues map[string]*fareCatalogue) *ctdf.FareQuote {
	t.Helper()
	out.Fare = calculatePlanFare(out, catalogues, "", "", nil, nil)
	back.Fare = calculatePlanFare(back, catalogues, "", "", nil, nil)
	return roundTripFare(priceDirection(out, false, catalogues, query.JourneyPlan{}), priceDirection(back, true, catalogues, query.JourneyPlan{}))
}

func addDayReturn(c *fareCatalogue, from, to string, price int64) {
	pricingTicket(c, "SDR", from, to, price, ctdf.FareProductTypeReturn)
	c.products["SDR"].RailTicket.Validity = &ctdf.FareTicketValidity{ReturnDays: 1}
}

func TestReturnWithFeederSingles(t *testing.T) {
	out, bus := pricingTrip("home", "station", "city")
	back, rail := pricingTrip("city", "station", "opposite")
	bus.locations["opposite"] = rail.locations["opposite"]
	for _, item := range []*ctdf.JourneyPlanRouteItem{&out.RouteItems[1], &back.RouteItems[0]} {
		item.Journey.DataSource.DatasetID = "rail"
	}
	back.RouteItems[0].StartTime = pricingTime.Add(6 * time.Hour)
	back.RouteItems[0].ArrivalTime = pricingTime.Add(7 * time.Hour)
	back.RouteItems[1].StartTime = pricingTime.Add(8 * time.Hour)
	back.RouteItems[1].ArrivalTime = pricingTime.Add(9 * time.Hour)
	pricingTicket(bus, "bus-out", "home", "station", 300, ctdf.FareProductTypeSingleRide)
	pricingTicket(bus, "bus-back", "station", "opposite", 300, ctdf.FareProductTypeSingleRide)
	pricingTicket(rail, "out", "station", "city", 3190, ctdf.FareProductTypeSingleRide)
	pricingTicket(rail, "back", "city", "station", 3190, ctdf.FareProductTypeSingleRide)
	addDayReturn(rail, "station", "city", 5500)
	catalogues := map[string]*fareCatalogue{"schedule": bus, "rail": rail}
	q := testReturnPrice(t, out, back, catalogues)
	pricingExpectTotal(t, q, 6100)
	if len(q.Alternatives) != 2 || q.Alternatives[1].Price.AmountMinor != 6980 {
		t.Fatalf("missing singles comparison: %+v", q)
	}
	tickets := q.Alternatives[0].Tickets
	if len(tickets) != 3 || tickets[2].FromLeg != 2 || tickets[2].ReturnFromLeg != 1 || tickets[2].ProductType != ctdf.FareProductTypeReturn {
		t.Fatalf("coverage: %+v", tickets)
	}
	bus.rules = bus.rules[:1]
	if q = testReturnPrice(t, out, back, catalogues); q.Price != nil || len(q.Alternatives) > 0 {
		t.Fatalf("unpriced bus: %+v", q)
	}
}

func TestReturnDirectionAndValidity(t *testing.T) {
	out, c := pricingTrip("A", "B")
	back, _ := pricingTrip("B", "A")
	back.RouteItems[0].StartTime = pricingTime.Add(5 * time.Hour)
	back.RouteItems[0].Journey.Calls[0].Departure = ctdf.ServiceTimeAt(back.RouteItems[0].StartTime.Clock())
	catalogues := map[string]*fareCatalogue{"schedule": c}
	pricingTicket(c, "out", "A", "B", 500, ctdf.FareProductTypeSingleRide)
	pricingTicket(c, "back", "B", "A", 500, ctdf.FareProductTypeSingleRide)
	addDayReturn(c, "A", "B", 800)
	price := func(want int64) { t.Helper(); pricingExpectTotal(t, testReturnPrice(t, out, back, catalogues), want) }
	price(800)
	restriction := ctdf.FareRailRestriction{TimeRestrictions: []ctdf.FareRailTimeRestriction{{OutRet: "O", Event: "D", TimetableType: "T", TimeFrom: 16 * 60, TimeTo: 18 * 60}}}
	c.rules[2].RailConditions.Restrictions = []ctdf.FareRailRestriction{restriction}
	price(800)
	restriction.TimeRestrictions[0].OutRet = "R"
	price(1000)
	c.rules[2].RailConditions.Restrictions = nil
	back.RouteItems[0].StartTime = pricingTime.AddDate(0, 0, 1)
	price(1000)
	c.products["SDR"].RailTicket.Validity = &ctdf.FareTicketValidity{ReturnMonths: 1}
	price(800)
	c.products["SDR"].RailTicket.Validity.ReturnAfterDays = 2
	price(1000)
	back.RouteItems[0].StartTime = pricingTime.AddDate(0, 1, 0)
	price(1000)
}

func TestReturnOnlyAndCheaperSingles(t *testing.T) {
	out, c := pricingTrip("A", "B")
	back, _ := pricingTrip("B", "A")
	back.RouteItems[0].StartTime = pricingTime.Add(5 * time.Hour)
	catalogues := map[string]*fareCatalogue{"schedule": c}
	addDayReturn(c, "A", "B", 800)
	pricingExpectTotal(t, testReturnPrice(t, out, back, catalogues), 800)
	pricingTicket(c, "there", "A", "B", 300, ctdf.FareProductTypeSingleRide)
	pricingTicket(c, "home", "B", "A", 300, ctdf.FareProductTypeSingleRide)
	q := testReturnPrice(t, out, back, catalogues)
	pricingExpectTotal(t, q, 600)
	if len(q.Alternatives) != 2 || q.Alternatives[1].Price.AmountMinor != 800 {
		t.Fatalf("missing return: %+v", q)
	}
}

func TestReturnQueryReversesCoordinateAndStop(t *testing.T) {
	transport := &graphRequestTransport{}
	source := Source{JourneyGraph: departuregraph.NewClient("http://graph", &http.Client{Transport: transport})}
	_, err := source.JourneyPlanQuery(query.JourneyPlan{OriginLocation: &ctdf.Location{Coordinates: []float64{0.18, 52.19}}, DestinationStop: &ctdf.Stop{PrimaryIdentifier: "city"}, StartDateTime: pricingTime, ReturnDateTime: pricingTime.Add(5 * time.Hour), MaxChanges: 2})
	r := transport.request
	if err != nil || len(r.OriginRefs) != 1 || r.OriginRefs[0] != "city" || r.DestinationLocation == nil || r.DestinationLocation.Longitude != 0.18 || !r.StartDateTime.Equal(pricingTime.Add(5*time.Hour)) || r.MaxChanges != 2 {
		t.Fatalf("return request: %+v, %v", r, err)
	}
	result := &ctdf.JourneyPlanResults{JourneyPlans: []ctdf.JourneyPlan{{ArrivalTime: pricingTime}}, ReturnJourneyPlans: []ctdf.JourneyPlan{{StartTime: pricingTime.Add(-time.Minute)}, {StartTime: pricingTime.Add(time.Minute)}}}
	if err := priceRoundTrips(t.Context(), result, query.JourneyPlan{}); err != nil || len(result.RoundTrips) != 1 || result.RoundTrips[0].ReturnIndex != 1 || result.RoundTrips[0].Fare != nil {
		t.Fatalf("pairs: %+v", result.RoundTrips)
	}
}

func TestReturnTrainAndOperatorRestrictions(t *testing.T) {
	out, c := pricingTrip("A", "B")
	back, _ := pricingTrip("B", "A")
	back.RouteItems[0].StartTime = pricingTime.Add(6 * time.Hour)
	back.RouteItems[0].Journey.OtherIdentifiers = map[string]string{"TrainUID": "BACK"}
	catalogues := map[string]*fareCatalogue{"schedule": c}
	addDayReturn(c, "A", "B", 800)
	conditions := c.rules[0].RailConditions
	conditions.Restrictions = []ctdf.FareRailRestriction{{ReturnMode: "P", TrainRestrictions: []ctdf.FareRailTrainRestriction{{OutRet: "R", TrainUID: "BACK"}}}}
	pricingExpectTotal(t, testReturnPrice(t, out, back, catalogues), 800)
	conditions.Restrictions[0].ReturnMode = "N"
	if q := testReturnPrice(t, out, back, catalogues); q.Price != nil {
		t.Fatal("negative inbound train restriction ignored")
	}
	conditions.Restrictions = nil
	conditions.TOCSpecificTickets = []ctdf.FareRailTOCTicket{{Direction: "R", TOCType: "M", TOCCode: "TL"}}
	if q := testReturnPrice(t, out, back, catalogues); q.Price != nil {
		t.Fatal("wrong inbound operator")
	}
	back.RouteItems[0].Journey.OperatorRef = "gb-toc-TL"
	pricingExpectTotal(t, testReturnPrice(t, out, back, catalogues), 800)
}

func TestBusReturnMatchesZonesAndLocalDay(t *testing.T) {
	out, c := pricingTrip("A", "B")
	back, _ := pricingTrip("B2", "A2")
	c.locations["A"] = ctdf.FareLocation{StopRefs: []string{"A", "A2"}}
	c.locations["B"] = ctdf.FareLocation{StopRefs: []string{"B", "B2"}}
	pricingTicket(c, "bus", "A", "B", 500, ctdf.FareProductTypeReturn)
	product := c.products["bus"]
	product.RailTicket = nil
	c.products["bus"] = product
	c.rules[0].RailConditions = nil
	c.rules[0].OperatorRef = "gb-toc-XC"
	back.RouteItems[0].StartTime = pricingTime.Add(4 * time.Hour)
	catalogues := map[string]*fareCatalogue{"schedule": c}
	pricingExpectTotal(t, testReturnPrice(t, out, back, catalogues), 500)
	back.RouteItems[0].StartTime = pricingTime.AddDate(0, 0, 1)
	if q := testReturnPrice(t, out, back, catalogues); q.Price != nil {
		t.Fatal("extended a bus return without period validity")
	}
}

func TestReturnSearchStartsAfterEarliestArrival(t *testing.T) {
	arrival := pricingTime.Add(28 * time.Minute)
	plans := []ctdf.JourneyPlan{{ArrivalTime: arrival.Add(time.Hour)}, {ArrivalTime: arrival}}
	for _, requested := range []time.Time{pricingTime, arrival, arrival.Add(time.Hour)} {
		got := returnSearchStart(requested, plans)
		if got.Before(arrival) || got.Before(requested) || (got.After(arrival) && got.After(requested)) {
			t.Fatalf("requested %v, earliest arrival %v, got %v", requested, arrival, got)
		}
	}
}

func TestReturnRailcardMinimumOnOneDirection(t *testing.T) {
	out, c := pricingTrip("A", "B")
	back, _ := pricingTrip("B", "A")
	back.RouteItems[0].StartTime = pricingTime.Add(5 * time.Hour)
	back.RouteItems[0].Journey.Calls[0].Departure = ctdf.ServiceTimeAt(back.RouteItems[0].StartTime.Clock())
	addDayReturn(c, "A", "B", 10000)
	c.products["SDR"].RailTicket.DiscountCategory = "02"
	c.railStatusDiscounts = []ctdf.FareRailStatusDiscount{{StatusCode: "003", DiscountCategory: "02", Indicator: "0", PercentageTenths: 300, ClassMarkers: "YYYY"}}
	c.railcardMinimumFares = []ctdf.FareRailcardMinimumFare{{RailcardCode: "EXM", TicketCode: "SDR", AmountPence: 8000}}
	card := ctdf.FareRiderCategory{Name: "Example", UserType: "railcard", RailcardCode: "EXM", AdultStatusCode: "003"}
	c.riders = map[string]ctdf.FareRiderCategory{"card": card}
	q := query.JourneyPlan{FareCards: []ctdf.FareCardSelection{{DatasetID: c.datasetID, SourceIdentifier: fareCardStableIdentifier(card)}}}
	catalogues := map[string]*fareCatalogue{"schedule": c}
	for _, dir := range []string{"O", "R"} {
		c.rules[0].RailConditions.Restrictions = []ctdf.FareRailRestriction{{TimeRestrictions: []ctdf.FareRailTimeRestriction{{Sequence: "1", OutRet: dir, TimeFrom: 11 * 60, TimeTo: 18 * 60, Event: "D", TimetableType: "T", MinimumFare: true}}}}
		quote := roundTripFare(priceDirection(out, false, catalogues, q), priceDirection(back, true, catalogues, q))
		pricingExpectTotal(t, quote, 8000)
	}
}
