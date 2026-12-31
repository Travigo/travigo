package journeyplanner

import (
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
)

func TestBuildEffectiveFareSegmentKeepsJoinMetadataTyped(t *testing.T) {
	departure := time.Date(2026, 11, 27, 9, 0, 0, 0, time.UTC)
	dataSource := &ctdf.DataSourceReference{DatasetID: "schedule"}
	first := &ctdf.Journey{
		PrimaryIdentifier: "first",
		DataSource:        dataSource,
		ServiceRef:        "route-a",
		OperatorRef:       "GB-TOC-AAA",
		Calls: []ctdf.JourneyCall{
			{StopRef: "origin", Departure: ctdf.ServiceTimeAt(departure.Clock())},
			{StopRef: "transfer", Arrival: ctdf.ServiceTimeAt(departure.Add(time.Hour).Clock())},
		},
	}
	second := &ctdf.Journey{
		PrimaryIdentifier: "second",
		DataSource:        dataSource,
		ServiceRef:        "route-b",
		OperatorRef:       "GB-TOC-BBB",
		Calls: []ctdf.JourneyCall{
			{StopRef: "transfer", Departure: ctdf.ServiceTimeAt(10, 5, 0)},
			{StopRef: "destination", Arrival: ctdf.ServiceTimeAt(departure.Add(2 * time.Hour).Clock())},
		},
	}
	items := []ctdf.JourneyPlanRouteItem{
		{Journey: first, JourneyOriginStopIndex: 0, JourneyDestinationStopIndex: 1, OriginStopRef: "origin", DestinationStopRef: "transfer", StartTime: departure, ArrivalTime: departure.Add(time.Hour)},
		{Journey: second, JourneyOriginStopIndex: 0, JourneyDestinationStopIndex: 1, OriginStopRef: "transfer", DestinationStopRef: "destination", StartTime: departure.Add(time.Hour + 5*time.Minute), ArrivalTime: departure.Add(2 * time.Hour)},
	}
	catalogue := &fareCatalogue{
		datasetID:       "feed",
		effectiveJoins:  []ctdf.FareEffectiveLegJoin{{FromStopRef: "transfer", ToStopRef: "transfer"}},
		serviceNetworks: map[string][]string{},
	}
	catalogues := map[string]*fareCatalogue{"schedule": catalogue}

	segments, reason := buildEffectiveFareSegments(items, catalogues)
	if reason != "" {
		t.Fatalf("buildEffectiveFareSegments() reason = %q", reason)
	}
	if len(segments) != 1 {
		t.Fatalf("got %d segments, want one joined segment", len(segments))
	}
	segment := segments[0]
	if len(segment.originalItems) != 2 || len(segment.coveredCalls) != 3 {
		t.Fatalf("segment source metadata = %d originals, %d covered calls; want 2 and 3", len(segment.originalItems), len(segment.coveredCalls))
	}
	if len(segment.operatorRefs) != 2 || segment.operatorRefs[0] != "GB-TOC-AAA" || segment.operatorRefs[1] != "GB-TOC-BBB" {
		t.Fatalf("segment operators = %v", segment.operatorRefs)
	}
	for _, toc := range []string{"AAA", "BBB"} {
		if matched, known := fareJourneyContainsTOC(segment, toc); !matched || !known {
			t.Errorf("fareJourneyContainsTOC(%q) = %t, %t, want true, true", toc, matched, known)
		}
	}
	if matched, known := fareJourneyOperatorMatches(segment, []string{"AAA", "BBB"}); !matched || !known {
		t.Errorf("fareJourneyOperatorMatches() = %t, %t, want true, true", matched, known)
	}
	if len(segment.changeCallIndexes) != 1 || segment.changeCallIndexes[0] != 1 {
		t.Fatalf("segment change indexes = %v, want [1]", segment.changeCallIndexes)
	}
	if _, exists := segment.item.Journey.OtherIdentifiers["FareOperatorRefs"]; exists {
		t.Fatal("joined journey encodes operators in OtherIdentifiers")
	}
	if _, exists := segment.item.Journey.OtherIdentifiers["FareChangeCallIndexes"]; exists {
		t.Fatal("joined journey encodes change indexes in OtherIdentifiers")
	}
}

func TestCalculatePlanFareUsesEachSegmentSalesValidityDate(t *testing.T) {
	firstDeparture := time.Date(2026, 11, 27, 23, 0, 0, 0, time.UTC)
	secondDeparture := time.Date(2026, 11, 28, 1, 0, 0, 0, time.UTC)
	dataSource := &ctdf.DataSourceReference{DatasetID: "schedule"}
	makeItem := func(id, origin, destination string, departure time.Time) ctdf.JourneyPlanRouteItem {
		arrival := departure.Add(time.Hour)
		journey := &ctdf.Journey{
			PrimaryIdentifier: id,
			DataSource:        dataSource,
			ServiceRef:        id + "-service",
			Calls: []ctdf.JourneyCall{
				{StopRef: origin, Departure: ctdf.ServiceTimeAt(departure.Clock())},
				{StopRef: destination, Arrival: ctdf.ServiceTimeAt(arrival.Clock())},
			},
		}
		return ctdf.JourneyPlanRouteItem{
			Journey: journey, JourneyOriginStopIndex: 0, JourneyDestinationStopIndex: 1,
			OriginStopRef: origin, DestinationStopRef: destination,
			StartTime: departure, ArrivalTime: arrival,
		}
	}
	items := []ctdf.JourneyPlanRouteItem{
		makeItem("first", "origin", "change", firstDeparture),
		makeItem("second", "change", "destination", secondDeparture),
	}
	offer := ctdf.FareOffer{
		PrimaryIdentifier:     "offer",
		ProductRef:            "product",
		Price:                 ctdf.FareMoney{Currency: "GBP", Exponent: 2, AmountMinor: 500},
		SalesValidFrom:        secondDeparture,
		SalesValidToExclusive: secondDeparture.Add(time.Hour),
	}
	catalogue := &fareCatalogue{
		datasetID: "feed",
		rules:     []ctdf.FareLegRule{{ProductRefs: []string{"product"}, OfferRefs: []string{"offer"}}},
		products: map[string]ctdf.FareProduct{
			"product": {Name: "Single", Type: ctdf.FareProductTypeSingleRide, Class: ctdf.FareClassStandard},
		},
		offers:          map[string]ctdf.FareOffer{"offer": offer},
		serviceNetworks: map[string][]string{},
		services:        map[string]ctdf.Service{},
	}
	plan := ctdf.JourneyPlan{RouteItems: items, StartTime: firstDeparture, ArrivalTime: secondDeparture.Add(time.Hour)}
	quote := calculatePlanFare(plan, map[string]*fareCatalogue{"schedule": catalogue}, "", "", nil, nil)
	if len(quote.Components) != 2 {
		t.Fatalf("got %d fare components, want two", len(quote.Components))
	}
	if len(quote.Components[0].Alternatives) != 0 {
		t.Fatal("first segment incorrectly used the second segment's sales window")
	}
	if len(quote.Components[1].Alternatives) != 1 {
		t.Fatalf("second segment alternatives = %d, want one valid fare", len(quote.Components[1].Alternatives))
	}
}

func TestFareCoveredCallsKeepBothSidesOfPathGap(t *testing.T) {
	journey := &ctdf.Journey{Calls: []ctdf.JourneyCall{
		{StopRef: "before"}, {StopRef: "board"}, {StopRef: "gap-end", End: true},
		{StopRef: "gap-start", Start: true}, {StopRef: "alight"}, {StopRef: "after"},
	}}
	item := ctdf.JourneyPlanRouteItem{Journey: journey, OriginStopRef: "board", DestinationStopRef: "alight", JourneyOriginStopIndex: 1, JourneyDestinationStopIndex: 3}
	calls := fareItemCoveredCalls(item)
	want := []string{"board", "gap-end", "gap-start", "alight"}
	if len(calls) != len(want) {
		t.Fatalf("got %d covered calls, want %d", len(calls), len(want))
	}
	for i, ref := range want {
		if calls[i].StopRef != ref {
			t.Errorf("covered call %d = %q, want %q", i, calls[i].StopRef, ref)
		}
	}
}
