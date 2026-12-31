package query

import (
	"context"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
)

type JourneyPlan struct {
	Context             context.Context
	OriginStop          *ctdf.Stop
	OriginLocation      *ctdf.Location
	DestinationStop     *ctdf.Stop
	DestinationLocation *ctdf.Location
	Count               int
	EarliestArrival     bool
	IncludeFares        bool
	FareRider           string
	FareMedia           string
	FareAge             *int
	FareCards           []ctdf.FareCardSelection
	StartDateTime       time.Time
	ArrivalByDateTime   time.Time
	ReturnDateTime      time.Time
	ReturnArrivalBy     time.Time

	MaxChanges                int
	MaxJourneyDuration        time.Duration
	MaxTransferDistanceMetres int
	OriginLocationStopCount   int
	MaxExpandedLabels         int
	MaxSearchDuration         time.Duration

	// ExcludedJourneyRefs is the caller-supplied list of timetable journey exclusions.
	ExcludedJourneyRefs []string
}
