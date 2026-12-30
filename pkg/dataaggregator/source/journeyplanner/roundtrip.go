package journeyplanner

import (
	"context"
	"slices"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataaggregator/query"
)

func (s Source) roundTrip(q query.JourneyPlan) (*ctdf.JourneyPlanResults, error) {
	out := q
	out.IncludeFares = false
	back := out
	back.OriginStop, back.DestinationStop = out.DestinationStop, out.OriginStop
	back.OriginLocation, back.DestinationLocation = out.DestinationLocation, out.OriginLocation
	back.StartDateTime, back.ArrivalByDateTime = q.ReturnDateTime, q.ReturnArrivalBy
	result, err := s.planDirection(out)
	if err != nil {
		return nil, err
	}
	if back.ArrivalByDateTime.IsZero() {
		back.StartDateTime = returnSearchStart(back.StartDateTime, result.JourneyPlans)
	}
	inbound, err := s.planDirection(back)
	if err != nil {
		return nil, err
	}
	result.ReturnJourneyPlans = inbound.JourneyPlans
	result.ReturnSearchTruncated = inbound.SearchTruncated
	ctx := q.Context
	if ctx == nil {
		ctx = context.Background()
	}
	return result, priceRoundTrips(ctx, result, q)
}

// Apply the arrival bound before the graph limits the number of departures.
func returnSearchStart(requested time.Time, plans []ctdf.JourneyPlan) time.Time {
	var earliest time.Time
	for _, plan := range plans {
		if earliest.IsZero() || plan.ArrivalTime.Before(earliest) {
			earliest = plan.ArrivalTime
		}
	}
	if earliest.After(requested) {
		return earliest
	}
	return requested
}

func priceRoundTrips(ctx context.Context, result *ctdf.JourneyPlanResults, q query.JourneyPlan) error {
	n := len(result.JourneyPlans)
	var directions []fareDirection
	if q.IncludeFares {
		// Load both directions in one batch. A fare timeout must not discard
		// verified journey options when the timetable search succeeded.
		fareCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		plans := slices.Concat(result.JourneyPlans, result.ReturnJourneyPlans)
		catalogues := addFareQuotes(fareCtx, plans, q.FareRider, q.FareMedia, q.FareAge, q.FareCards)
		result.JourneyPlans, result.ReturnJourneyPlans = plans[:n:n], plans[n:]
		for i, plan := range plans {
			if err := ctx.Err(); err != nil {
				return err
			}
			if fareCtx.Err() != nil {
				directions = nil
				break
			}
			directions = append(directions, priceDirection(plan, i >= n, catalogues, q))
		}
	}
	for i, out := range result.JourneyPlans {
		for j, back := range result.ReturnJourneyPlans {
			if back.StartTime.Before(out.ArrivalTime) {
				continue
			}
			pair := ctdf.RoundTrip{OutwardIndex: i, ReturnIndex: j}
			if q.IncludeFares && len(directions) == 0 {
				pair.Fare = unavailableFare("The fare lookup timed out.")
			} else if q.IncludeFares {
				pair.Fare = roundTripFare(directions[i], directions[n+j])
			}
			result.RoundTrips = append(result.RoundTrips, pair)
		}
	}
	return nil
}
