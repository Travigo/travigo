package departuregraph

import (
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/realtime/nationalrail/railutils"
)

func TestDatedAmendmentSearch(t *testing.T) {
	g, d := newDatedPlannerGraph(t)
	today := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	tomorrow := today.AddDate(0, 0, 1)
	dates := []time.Time{today, tomorrow}
	for _, date := range dates {
		datedPlannerTrip(t, d, date, "train", "Europe/London", "cif", datedPlannerLeg("before", "dest", 600, 660))
	}
	d.completeScan(dates)
	search := func(from, to string, date time.Time, want int) []Plan {
		t.Helper()
		result, err := g.Plan(t.Context(), PlanRequest{OriginRefs: []string{from}, DestinationRefs: []string{to}, StartDateTime: date.Add(9 * time.Hour), Count: 3})
		if err != nil || len(result.Plans) != want {
			t.Fatalf("%s to %s on %v: got %+v, %v", from, to, date, result, err)
		}
		return result.Plans
	}
	search("origin", "dest", today, 0)
	j := ctdf.Journey{
		PrimaryIdentifier: "change", ReplacesJourneyRefs: []string{"train"},
		AmendmentStopRefs: []string{"before", "dest"},
		Availability:      &ctdf.Availability{Match: []ctdf.AvailabilityRule{{Type: ctdf.AvailabilityDate, Value: "2026-12-15"}}},
		Calls:             ctdf.JourneyCallsFromLegs(datedPlannerLeg("before", "origin", 605, 615), datedPlannerLeg("origin", "dest", 617, 670)),
	}
	d.publishAmendments(d.indexAmendments([]ctdf.Journey{j}, dates))
	leg := search("origin", "dest", today, 1)[0].Legs[0]
	if leg.JourneyRef != "train" || leg.AmendmentRef != "change" || leg.JourneyOriginStopIndex != 1 || leg.JourneyDestinationStopIndex != 2 || !leg.StartTime.Equal(today.Add(617*time.Minute)) {
		t.Fatalf("wrong amended leg: %+v", leg)
	}
	search("before", "origin", today, 1)
	if got := search("before", "dest", today, 1)[0].Legs[0]; got.AmendmentRef == "" {
		t.Fatal("static run not suppressed")
	}
	search("origin", "dest", tomorrow, 0)
	search("before", "dest", tomorrow, 1)
	d.publishAmendments(d.indexAmendments(nil, dates))
	search("origin", "dest", today, 0)
	if got := search("before", "dest", today, 1)[0].Legs[0]; got.AmendmentRef != "" {
		t.Fatal("static run not restored")
	}
}

func TestTransferToAmendedOvernightRun(t *testing.T) {
	g, d := newDatedPlannerGraph(t)
	date := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	dates := []time.Time{date, date.AddDate(0, 0, 1)}
	datedPlannerTrip(t, d, date, "feeder", "Europe/London", "cif", datedPlannerLeg("before", "origin", 1410, 1435))
	datedPlannerTrip(t, d, date, "train", "Europe/London", "cif", datedPlannerLeg("dest", "origin", 1380, 1410))
	d.completeScan(dates)
	j := ctdf.Journey{
		PrimaryIdentifier: "change", ReplacesJourneyRefs: []string{"train"}, AmendmentStopRefs: []string{"dest", "origin"},
		Availability: &ctdf.Availability{Match: []ctdf.AvailabilityRule{{Type: ctdf.AvailabilityDate, Value: "2026-12-15"}}},
		Calls:        ctdf.JourneyCallsFromLegs(datedPlannerLeg("origin", "dest", 1450, 1480)),
	}
	d.publishAmendments(d.indexAmendments([]ctdf.Journey{j}, dates))
	request := PlanRequest{OriginRefs: []string{"before"}, DestinationRefs: []string{"dest"}, StartDateTime: date.Add(23 * time.Hour), MaxChanges: 1, Count: 1}
	result, err := g.Plan(t.Context(), request)
	if err != nil || len(result.Plans) != 1 || len(result.Plans[0].Legs) != 2 {
		t.Fatalf("transfer missing: %+v %v", result, err)
	}
	leg := result.Plans[0].Legs[1]
	if leg.ServiceDate != "2026-12-15" || leg.AmendmentRef != "change" || !leg.StartTime.Equal(date.Add(1450*time.Minute)) {
		t.Fatalf("wrong overnight leg: %+v", leg)
	}
	request.ExcludedRuns = []DatedJourneyRef{{ServiceDate: leg.ServiceDate, JourneyRef: "train"}}
	if got, err := g.Plan(t.Context(), request); err != nil || len(got.Plans) != 0 {
		t.Fatalf("excluded train returned: %+v %v", got, err)
	}
}

func TestAmendedBoardingExcludesOnlyTheCancelledVisit(t *testing.T) {
	g, d := newDatedPlannerGraph(t)
	date := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	dates := []time.Time{date}
	datedPlannerTrip(t, d, date, "train", "Europe/London", "cif", datedPlannerLeg("origin", "dest", 600, 640))
	d.completeScan(dates)
	j := ctdf.Journey{
		PrimaryIdentifier: "change", ReplacesJourneyRefs: []string{"train"}, AmendmentStopRefs: []string{"origin", "dest"},
		Availability: &ctdf.Availability{Match: []ctdf.AvailabilityRule{{Type: ctdf.AvailabilityDate, Value: "2026-12-15"}}},
		Calls:        ctdf.JourneyCallsFromLegs(datedPlannerLeg("origin", "before", 600, 610), datedPlannerLeg("before", "origin", 610, 619), datedPlannerLeg("origin", "dest", 620, 640)),
	}
	d.publishAmendments(d.indexAmendments([]ctdf.Journey{j}, dates))
	req := PlanRequest{OriginRefs: []string{"origin"}, DestinationRefs: []string{"dest"}, StartDateTime: date.Add(595 * time.Minute), Count: 1,
		ExcludedBoardings: []AmendedBoarding{{AmendmentRef: "change", Index: 0}}}
	result, err := g.Plan(t.Context(), req)
	if err != nil || len(result.Plans) != 1 {
		t.Fatalf("missing later call: %+v %v", result, err)
	}
	if got := result.Plans[0].Legs[0]; got.JourneyOriginStopIndex != 2 || !got.StartTime.Equal(date.Add(620*time.Minute)) {
		t.Fatalf("wrong visit: %+v", got)
	}
}

func TestVSTPOverridesDarwinOnlyOnReplacementDates(t *testing.T) {
	g, d := newDatedPlannerGraph(t)
	first := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	dates := []time.Time{first, first.AddDate(0, 0, 1), first.AddDate(0, 0, 2)}
	for i, date := range dates {
		datedPlannerTrip(t, d, date, "train", "Europe/London", "cif", datedPlannerLeg("origin", "dest", 600, 640))
		if i > 0 {
			datedPlannerTrip(t, d, date, "replacement", "Europe/London", "cif", datedPlannerLeg("origin", "dest", 610, 650))
		}
	}
	d.completeScan(dates)
	darwin := ctdf.Journey{PrimaryIdentifier: "change", ReplacesJourneyRefs: []string{"train"}, AmendmentStopRefs: []string{"origin", "dest"},
		Availability: &ctdf.Availability{Match: []ctdf.AvailabilityRule{{Type: ctdf.AvailabilityMatchAll}}},
		Calls:        ctdf.JourneyCallsFromLegs(datedPlannerLeg("origin", "before", 605, 620), datedPlannerLeg("before", "dest", 621, 645))}
	replacement := ctdf.Journey{PrimaryIdentifier: "replacement", DataSource: &ctdf.DataSourceReference{DatasetID: railutils.VSTPDataset},
		ReplacesJourneyRefs: []string{"other", "train"}, Availability: &ctdf.Availability{Match: []ctdf.AvailabilityRule{
			{Type: ctdf.AvailabilityDate, Value: "2026-12-16"}, {Type: ctdf.AvailabilityDate, Value: "2026-12-17"},
		}}}
	d.publishAmendments(d.indexAmendments([]ctdf.Journey{darwin, replacement}, dates))
	for i, date := range dates {
		result, err := g.Plan(t.Context(), PlanRequest{OriginRefs: []string{"origin"}, DestinationRefs: []string{"dest"}, StartDateTime: date.Add(9 * time.Hour), Count: 3})
		if err != nil || len(result.Plans) != 1 {
			t.Fatalf("%s: %+v %v", date, result, err)
		}
		leg := result.Plans[0].Legs[0]
		if i == 0 && leg.AmendmentRef != "change" || i > 0 && leg.JourneyRef != "replacement" {
			t.Fatalf("wrong train on %v: %+v", date, leg)
		}
	}
}
