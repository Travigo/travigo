package routes

import (
	"context"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/realtime/journeyperformance"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// Batch by run ID and project just the requested stop occurrences.
type callLookup struct {
	ids        map[string]bool
	projection bson.M
	runs       map[string]journeyperformance.RunPerformance
}

func newCallLookup() callLookup {
	return callLookup{map[string]bool{}, bson.M{}, map[string]journeyperformance.RunPerformance{}}
}

func (q callLookup) add(ref, date, fp string, board, alight int) {
	if len(fp) != 64 || date == "" {
		return
	}
	q.ids[ref+":"+date] = true
	q.projection["observedstops."+journeyperformance.CallKey(board, fp)] = 1
	q.projection["observedstops."+journeyperformance.CallKey(alight, fp)] = 1
}

func (q callLookup) load(ctx context.Context) error {
	if len(q.ids) == 0 {
		return nil
	}
	ids := make([]string, 0, len(q.ids))
	for id := range q.ids {
		ids = append(ids, id)
	}
	cursor, err := database.GetCollection(journeyperformance.CollectionName).Find(ctx, bson.M{"_id": bson.M{"$in": ids}}, options.Find().SetProjection(q.projection))
	if err != nil {
		return err
	}
	defer cursor.Close(ctx)
	for cursor.Next(ctx) {
		var run journeyperformance.RunPerformance
		if err := cursor.Decode(&run); err != nil {
			return err
		}
		q.runs[run.RunID] = run
	}
	return cursor.Err()
}

func (q callLookup) stops(ref, date, fp string, board, alight int) (journeyperformance.ObservedStop, journeyperformance.ObservedStop) {
	run := q.runs[ref+":"+date]
	get := func(i int) journeyperformance.ObservedStop {
		s := run.ObservedStops[journeyperformance.CallKey(i, fp)]
		if s.ScheduleFingerprint != fp || s.CallIndex != i {
			return journeyperformance.ObservedStop{}
		}
		return s
	}
	return get(board), get(alight)
}

func observed(t *journeyperformance.StopTime) bool {
	return t != nil && (t.EvidenceClass == journeyperformance.EvidenceProviderActual || t.EvidenceClass == journeyperformance.EvidenceAtStop)
}

// Compare only paired observations from the same historical trip dates.
// Shift all legs together to preserve overnight changes.
func plannerPerformance(ctx context.Context, plans []ctdf.JourneyPlan, now time.Time) {
	q := newCallLookup()
	fingerprints := make(map[*ctdf.Journey]string)
	for _, plan := range plans {
		for _, leg := range plan.RouteItems {
			if j := leg.Journey; j != nil {
				if fingerprints[j] == "" {
					fingerprints[j] = journeyperformance.ScheduleFingerprint(j)
				}
				for d := 1; d <= 7; d++ {
					q.add(j.PrimaryIdentifier, now.AddDate(0, 0, -d).Format(time.DateOnly), fingerprints[j], leg.JourneyOriginStopIndex, leg.JourneyDestinationStopIndex)
				}
			}
		}
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := q.load(ctx); err != nil {
		return
	}
	for i := range plans {
		q.compare(&plans[i], fingerprints, now)
	}
}

func (q callLookup) compare(plan *ctdf.JourneyPlan, fingerprints map[*ctdf.Journey]string, now time.Time) {
	var perf ctdf.PlanPerformance
	for d := 1; d <= 7; d++ {
		var first time.Time
		var previous *journeyperformance.StopTime
		var walk int
		for _, leg := range plan.RouteItems {
			j := leg.Journey
			if j == nil {
				walk += leg.TotalDurationSeconds
				continue
			}
			date, err := time.Parse(time.DateOnly, leg.ServiceDate)
			if err != nil {
				break
			}
			if first.IsZero() {
				first = date
			}
			day := now.AddDate(0, 0, -d+int(date.Sub(first)/(24*time.Hour)))
			from, to := q.stops(j.PrimaryIdentifier, day.Format(time.DateOnly), fingerprints[j], leg.JourneyOriginStopIndex, leg.JourneyDestinationStopIndex)
			if observed(previous) && observed(from.Departure) {
				perf.Changes++
				if !previous.ActualAt.Add(time.Duration(walk+leg.ChangeSeconds) * time.Second).After(from.Departure.ActualAt) {
					perf.FeasibleChanges++
				}
			}
			previous = to.Arrival
			walk = 0
		}
		if observed(previous) {
			perf.Arrivals++
			if previous.DelaySeconds < 300 {
				perf.OnTime++
			}
		}
	}
	if perf.Arrivals+perf.Changes > 0 {
		plan.Performance = &perf
	}
}
