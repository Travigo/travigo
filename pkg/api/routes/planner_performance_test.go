package routes

import (
	"strings"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/realtime/journeyperformance"
)

func TestPerformancePairsObservedCallsAcrossMidnight(t *testing.T) {
	q := newCallLookup()
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	at := now.Add(-36 * time.Hour)
	a, b := &ctdf.Journey{PrimaryIdentifier: "a"}, &ctdf.Journey{PrimaryIdentifier: "b"}
	fp := strings.Repeat("a", 64)
	observed := func(at time.Time) *journeyperformance.StopTime {
		return &journeyperformance.StopTime{EvidenceClass: "provider_actual", ActualAt: at}
	}
	q.runs["a:2026-12-23"] = journeyperformance.RunPerformance{ObservedStops: map[string]journeyperformance.ObservedStop{
		journeyperformance.CallKey(1, fp): {CallIndex: 1, ScheduleFingerprint: fp, Arrival: observed(at)},
	}}
	q.runs["b:2026-12-24"] = journeyperformance.RunPerformance{ObservedStops: map[string]journeyperformance.ObservedStop{
		journeyperformance.CallKey(0, fp): {ScheduleFingerprint: fp, Departure: observed(at.Add(time.Minute))},
		journeyperformance.CallKey(2, fp): {CallIndex: 2, ScheduleFingerprint: fp, Arrival: observed(at.Add(time.Hour))},
	}}
	plan := ctdf.JourneyPlan{RouteItems: []ctdf.JourneyPlanRouteItem{
		{Journey: a, ServiceDate: ctdf.DateOf(now), JourneyDestinationStopIndex: 1},
		{TotalDurationSeconds: 120},
		{Journey: b, ServiceDate: ctdf.DateOf(now.AddDate(0, 0, 1)), JourneyDestinationStopIndex: 2},
	}}
	refs := map[*ctdf.Journey]string{a: fp, b: fp}
	q.compare(&plan, refs, now)
	if plan.Performance == nil || *plan.Performance != (ctdf.PlanPerformance{Changes: 1, Arrivals: 1, OnTime: 1}) {
		t.Fatalf("comparison %+v", plan.Performance)
	}
	q.runs["b:2026-12-24"].ObservedStops[journeyperformance.CallKey(2, fp)].Arrival.EvidenceClass = "forecast"
	refs[a] = strings.Repeat("b", 64)
	plan.Performance = nil
	q.compare(&plan, refs, now)
	if plan.Performance != nil {
		t.Fatal("counted forecast or mismatched route")
	}
}
