package ctdf

import "time"

type JourneyPlanRouteItemType string

const (
	JourneyPlanRouteItemTypeJourney  JourneyPlanRouteItemType = "Journey"
	JourneyPlanRouteItemTypeTransfer JourneyPlanRouteItemType = "Transfer"
)

// RoundTrip links compatible plans by their zero-based positions in the two
// result lists. Fare covers both directions, including any shared tickets.
type RoundTrip struct {
	OutwardIndex int        `groups:"basic,web-planner"`
	ReturnIndex  int        `groups:"basic,web-planner"`
	Fare         *FareQuote `groups:"basic,web-planner" json:",omitempty"`
}

type JourneyPlanResults struct {
	ReturnJourneyPlans    []JourneyPlan `groups:"basic,web-planner" json:",omitempty"`
	RoundTrips            []RoundTrip   `groups:"basic,web-planner" json:",omitempty"`
	ReturnSearchTruncated bool          `groups:"basic,web-planner" json:",omitempty"`

	JourneyPlans []JourneyPlan `groups:"basic,detailed,web-planner"`

	OriginStop      Stop `groups:"basic,detailed,web-planner"`
	DestinationStop Stop `groups:"basic,detailed,web-planner"`

	SearchTruncated       bool   `groups:"basic,detailed,web-planner"`
	SearchTruncatedReason string `groups:"basic,detailed,web-planner" json:",omitempty"`
	ExpandedLabels        int    `groups:"detailed,web-planner" json:",omitempty"`
	SearchDurationMillis  int64  `groups:"detailed,web-planner" json:",omitempty"`
	FirstPlanMillis       int64  `groups:"detailed,web-planner" json:",omitempty"`
}

type PlanPerformance struct {
	Arrivals        int `groups:"web-planner"`
	OnTime          int `groups:"web-planner"`
	Changes         int `groups:"web-planner"`
	FeasibleChanges int `groups:"web-planner"`
}

type JourneyPlan struct {
	Performance *PlanPerformance       `groups:"web-planner" json:",omitempty" bson:"-"`
	RouteItems  []JourneyPlanRouteItem `groups:"basic,detailed,web-planner"`
	Fare        *FareQuote             `groups:"basic,web-planner" json:",omitempty"`

	StartTime   time.Time     `groups:"basic,detailed,web-planner"`
	ArrivalTime time.Time     `groups:"basic,detailed,web-planner"`
	Duration    time.Duration `groups:"basic,detailed,web-planner"`
}

type JourneyPlanRouteItem struct {
	Type JourneyPlanRouteItemType `groups:"basic,detailed,web-planner"`

	Journey *Journey `groups:"basic,detailed,web-planner" json:",omitempty"`

	ServiceDate                 ServiceDate              `groups:"basic,detailed,web-planner" json:",omitzero"`
	JourneyType                 DepartureBoardRecordType `groups:"basic,detailed,web-planner" json:",omitempty"`
	TransferType                StopTransferType         `groups:"basic,detailed,web-planner" json:",omitempty"`
	AmendedPath                 bool                     `groups:"web-planner" bson:"-" json:",omitempty"`
	JourneyOriginStopIndex      int                      `groups:"web-planner" bson:"-"`
	JourneyDestinationStopIndex int                      `groups:"web-planner" bson:"-"`
	ChangeSeconds               int                      `groups:"web-planner" bson:"-"`

	OriginStopRef      string `groups:"basic,detailed,web-planner"`
	DestinationStopRef string `groups:"basic,detailed,web-planner"`
	OriginStop         *Stop  `groups:"web-planner" bson:"-" json:",omitempty"`
	DestinationStop    *Stop  `groups:"web-planner" bson:"-" json:",omitempty"`

	StartTime            time.Time `groups:"basic,detailed,web-planner"`
	ArrivalTime          time.Time `groups:"basic,detailed,web-planner"`
	ScheduledStartTime   time.Time `groups:"web-planner" bson:"-"`
	ScheduledArrivalTime time.Time `json:"-" bson:"-"`

	DistanceMetres           int `groups:"basic,detailed,web-planner" json:",omitempty"`
	WalkDurationSeconds      int `groups:"basic,detailed,web-planner" json:",omitempty"`
	MinChangeDurationSeconds int `groups:"basic,detailed,web-planner" json:",omitempty"`
	TotalDurationSeconds     int `groups:"basic,detailed,web-planner" json:",omitempty"`
}
