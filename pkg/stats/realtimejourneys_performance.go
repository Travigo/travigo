package stats

import (
	"context"
	"sort"

	"github.com/travigo/travigo/pkg/realtime/journeyperformance"
)

// OnTimeThresholdCount reports the number and share of terminal arrivals no
// more than the named number of minutes late. Early arrivals qualify.
type OnTimeThresholdCount struct {
	Count      int64    `json:"count"`
	Percentage *float64 `json:"percentage"`
}

// RealtimeJourneyPunctuality summarizes one level of terminal arrival evidence.
type RealtimeJourneyPunctuality struct {
	SampleCount         int64                `json:"sampleCount"`
	Within2Minutes      OnTimeThresholdCount `json:"within2Minutes"`
	Within5Minutes      OnTimeThresholdCount `json:"within5Minutes"`
	Within10Minutes     OnTimeThresholdCount `json:"within10Minutes"`
	AverageDelaySeconds *float64             `json:"averageDelaySeconds"`
}

// RealtimeJourneyRunPerformance is one recorded run, including partial stop
// observations that can support later stop-level delay estimates.
type RealtimeJourneyRunPerformance struct {
	RunID            string                            `json:"runId"`
	JourneyID        string                            `json:"journeyId"`
	ServiceID        string                            `json:"serviceId,omitempty"`
	ServiceDate      string                            `json:"serviceDate"`
	TerminalObserved bool                              `json:"terminalObserved"`
	TerminalArrival  *journeyperformance.StopTime      `json:"terminalArrival,omitempty"`
	ObservedStops    []journeyperformance.ObservedStop `json:"observedStops"`
}

// RealtimeJourneyPerformance returns recent terminal punctuality and the
// underlying stop observations and estimates for a service.
type RealtimeJourneyPerformance struct {
	ServiceID       string                          `json:"serviceId"`
	JourneyID       string                          `json:"journeyId,omitempty"`
	From            string                          `json:"from"`
	To              string                          `json:"to"`
	Scope           string                          `json:"scope"`
	TerminalArrival RealtimeJourneyPunctuality      `json:"terminalArrival"`
	ObservedAtStop  RealtimeJourneyPunctuality      `json:"observedAtStop"`
	GPSEstimate     RealtimeJourneyPunctuality      `json:"gpsEstimate"`
	Forecast        RealtimeJourneyPunctuality      `json:"forecast"`
	RecentRuns      []RealtimeJourneyRunPerformance `json:"recentRuns"`
}

// GetRealtimeJourneyPerformance reads the recent persisted results for one
// service. Each run contributes to at most one terminal evidence class.
func GetRealtimeJourneyPerformance(ctx context.Context, serviceID, journeyID, from, to string, limit int64) (RealtimeJourneyPerformance, error) {
	summaries, err := journeyperformance.GetTerminalArrivalSummaries(ctx, serviceID, journeyID, from, to)
	if err != nil {
		return RealtimeJourneyPerformance{}, err
	}
	runs, err := journeyperformance.GetRecentRuns(ctx, serviceID, journeyID, from, to, limit)
	if err != nil {
		return RealtimeJourneyPerformance{}, err
	}

	result := RealtimeJourneyPerformance{
		ServiceID: serviceID, JourneyID: journeyID, From: from, To: to, Scope: "terminal-arrival-by-evidence",
		TerminalArrival: punctuality(summaries[journeyperformance.EvidenceProviderActual]),
		ObservedAtStop:  punctuality(summaries[journeyperformance.EvidenceAtStop]),
		GPSEstimate:     punctuality(summaries[journeyperformance.EvidenceGPS]),
		Forecast:        punctuality(summaries[journeyperformance.EvidenceForecast]),
		RecentRuns:      make([]RealtimeJourneyRunPerformance, 0, len(runs)),
	}
	for _, run := range runs {
		observedStops := make([]journeyperformance.ObservedStop, 0, len(run.ObservedStops))
		for _, stop := range run.ObservedStops {
			observedStops = append(observedStops, stop)
		}
		sort.Slice(observedStops, func(i, j int) bool { return observedStops[i].CallIndex < observedStops[j].CallIndex })
		if result.ServiceID == "" {
			result.ServiceID = run.ServiceID
		}
		result.RecentRuns = append(result.RecentRuns, RealtimeJourneyRunPerformance{
			RunID: run.RunID, JourneyID: run.JourneyID, ServiceID: run.ServiceID, ServiceDate: run.ServiceDate,
			TerminalObserved: run.TerminalArrival != nil && run.TerminalArrival.EvidenceClass == journeyperformance.EvidenceProviderActual,
			TerminalArrival:  run.TerminalArrival, ObservedStops: observedStops,
		})
	}
	return result, nil
}

func GetRealtimeJourneyPerformanceTimezone(ctx context.Context, serviceID, journeyID string) (string, error) {
	return journeyperformance.GetServiceTimezone(ctx, serviceID, journeyID)
}

func thresholdCount(count, sampleCount int64) OnTimeThresholdCount {
	result := OnTimeThresholdCount{Count: count}
	if sampleCount == 0 {
		return result
	}
	percentage := float64(count) * 100 / float64(sampleCount)
	result.Percentage = &percentage
	return result
}

func punctuality(summary journeyperformance.TerminalArrivalSummary) RealtimeJourneyPunctuality {
	var averageDelay *float64
	if summary.SampleCount > 0 {
		averageDelay = &summary.AverageDelaySeconds
	}
	return RealtimeJourneyPunctuality{
		SampleCount:         summary.SampleCount,
		Within2Minutes:      thresholdCount(summary.Within2MinutesCount, summary.SampleCount),
		Within5Minutes:      thresholdCount(summary.Within5MinutesCount, summary.SampleCount),
		Within10Minutes:     thresholdCount(summary.Within10MinutesCount, summary.SampleCount),
		AverageDelaySeconds: averageDelay,
	}
}
