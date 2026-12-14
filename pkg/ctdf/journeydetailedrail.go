package ctdf

import "time"

type JourneyDetailedRail struct {
	Trains []RailTrain `groups:"detailed,web-journey,web-journey-realtime"`
	// Formations are derived for API responses from the persisted train windows.
	Formations []RailTrainFormation `groups:"detailed,web-journey,web-journey-realtime" bson:",omitempty"`

	Seating []JourneyDetailedRailSeating `groups:"detailed,web-journey,web-journey-realtime"`

	SleeperAvailable bool                         `groups:"detailed,web-journey,web-journey-realtime"`
	Sleepers         []JourneyDetailedRailSeating `groups:"detailed,web-journey,web-journey-realtime"`

	ReservationRequired     bool `groups:"detailed,web-journey,web-journey-realtime"`
	ReservationBikeRequired bool `groups:"detailed,web-journey,web-journey-realtime"`
	ReservationRecommended  bool `groups:"detailed,web-journey,web-journey-realtime"`

	CateringAvailable   bool   `groups:"detailed,web-journey,web-journey-realtime"`
	CateringDescription string `groups:"detailed,web-journey,web-journey-realtime"`

	ReplacementBus bool `groups:"detailed,web-journey,web-journey-realtime,departureboard-cache"`
}

type RailTrain struct {
	ID       string `groups:"basic,web-journey,web-journey-realtime"`
	Position int    `groups:"detailed,web-journey,web-journey-realtime"`

	AllocationSequence int `groups:"detailed,web-journey,web-journey-realtime"`
	// Keep each provider allocation window available to journey views. One
	// physical train can have several allocations when a journey crosses a stop
	// where the consist could change. The time fields preserve the source
	// boundary; stop refs identify the corresponding journey calls. The
	// top-level validity fields mirror the first window for older consumers.
	ValidFrom         string                      `groups:"detailed,web-journey,web-journey-realtime"`
	ValidUntil        string                      `groups:"detailed,web-journey,web-journey-realtime"`
	ValidFromStopRef  string                      `groups:"detailed,web-journey,web-journey-realtime"`
	ValidUntilStopRef string                      `groups:"detailed,web-journey,web-journey-realtime"`
	AllocationWindows []RailTrainAllocationWindow `groups:"detailed,web-journey,web-journey-realtime" bson:",omitempty"`
	Reversed          bool                        `groups:"detailed,web-journey,web-journey-realtime"`

	VehicleType     string `groups:"detailed,web-journey,web-journey-realtime"`
	VehicleTypeName string `groups:"detailed,web-journey,web-journey-realtime"`
	PowerType       string `groups:"detailed,web-journey,web-journey-realtime"`

	FleetID string `groups:"detailed,web-journey,web-journey-realtime"`

	TrainLength int            `groups:"detailed,web-journey,web-journey-realtime"`
	Carriages   []RailCarriage `groups:"detailed,web-journey,web-journey-realtime"`

	SpeedKMH int `groups:"detailed,web-journey,web-journey-realtime"`

	AirConditioning bool `groups:"detailed,web-journey,web-journey-realtime"`

	WiFi           bool                  `groups:"detailed,web-journey,web-journey-realtime"`
	Toilets        bool                  `groups:"detailed,web-journey,web-journey-realtime"`
	PowerPlugs     bool                  `groups:"detailed,web-journey,web-journey-realtime"`
	USBPlugs       bool                  `groups:"detailed,web-journey,web-journey-realtime"`
	DisabledAccess bool                  `groups:"detailed,web-journey,web-journey-realtime"`
	BicycleSpaces  bool                  `groups:"detailed,web-journey,web-journey-realtime"`
	Accessibility  *AccessibilityProfile `groups:"detailed,web-journey,web-journey-realtime" bson:",omitempty"`
}

// RailTrainAllocationWindow records when and where this formation is allocated
// to the journey. LINX supplies the time boundaries; stop refs are resolved
// against scheduled calls when an endpoint falls within a minute of a call.
type RailTrainAllocationWindow struct {
	AllocationSequence int    `groups:"detailed,web-journey,web-journey-realtime"`
	Position           int    `groups:"detailed,web-journey,web-journey-realtime"`
	ValidFrom          string `groups:"detailed,web-journey,web-journey-realtime"`
	ValidUntil         string `groups:"detailed,web-journey,web-journey-realtime"`
	ValidFromStopRef   string `groups:"detailed,web-journey,web-journey-realtime"`
	ValidUntilStopRef  string `groups:"detailed,web-journey,web-journey-realtime"`
	Reversed           bool   `groups:"detailed,web-journey,web-journey-realtime"`
}

// RailTrainFormation groups the units that operate together on one or more
// journey sections. Identical full formations share one entry and retain all
// of their separate validity windows.
type RailTrainFormation struct {
	Trains            []RailTrain                `groups:"detailed,web-journey,web-journey-realtime"`
	AllocationWindows []RailTrainFormationWindow `groups:"detailed,web-journey,web-journey-realtime"`
}

type RailTrainFormationWindow struct {
	ValidFrom         string `groups:"detailed,web-journey,web-journey-realtime"`
	ValidUntil        string `groups:"detailed,web-journey,web-journey-realtime"`
	ValidFromStopRef  string `groups:"detailed,web-journey,web-journey-realtime"`
	ValidUntilStopRef string `groups:"detailed,web-journey,web-journey-realtime"`
}

type JourneyDetailedRailSeating string

const (
	JourneyDetailedRailSeatingFirst    JourneyDetailedRailSeating = "First"
	JourneyDetailedRailSeatingStandard JourneyDetailedRailSeating = "Standard"
	JourneyDetailedRailSeatingUnknown  JourneyDetailedRailSeating = "Unknown"
)

type RailCarriageVehicleRole string

const (
	RailCarriageVehicleRolePassenger RailCarriageVehicleRole = "Passenger"
	RailCarriageVehicleRolePowerCar  RailCarriageVehicleRole = "PowerCar"
	RailCarriageVehicleRoleUnknown   RailCarriageVehicleRole = "Unknown"
)

func (carriage RailCarriage) CountsTowardsTrainLength() bool {
	return carriage.VehicleRole != RailCarriageVehicleRolePowerCar
}

type RailCarriage struct {
	ID             string                       `groups:"basic,web-journey,web-journey-realtime"`
	Label          string                       `groups:"basic,web-journey,web-journey-realtime"`
	CarriageType   string                       `groups:"basic,web-journey,web-journey-realtime"`
	VehicleRole    RailCarriageVehicleRole      `groups:"basic,web-journey,web-journey-realtime"`
	SeatingClasses []JourneyDetailedRailSeating `groups:"basic,web-journey,web-journey-realtime"`
	Toilets        []RailCarriageToilet         `groups:"basic,web-journey,web-journey-realtime"`

	CarriageID      string `groups:"detailed,web-journey,web-journey-realtime"`
	VehicleID       string `groups:"detailed,web-journey,web-journey-realtime"`
	VehiclePosition int    `groups:"detailed,web-journey,web-journey-realtime"`
	SpecificType    string `groups:"detailed,web-journey,web-journey-realtime"`
	Livery          string `groups:"detailed,web-journey,web-journey-realtime"`
	LengthMM        int    `groups:"detailed,web-journey,web-journey-realtime"`
	SeatCount       int    `groups:"detailed,web-journey,web-journey-realtime"`

	Occupancy       int    `groups:"basic,web-journey,web-journey-realtime"`
	OccupancyStatus string `groups:"basic,web-journey,web-journey-realtime"`

	OccupancyObservedAt   time.Time `json:",omitempty" bson:"-" groups:"internal"`
	OccupancyDataSourceID string    `json:",omitempty" bson:"-" groups:"internal"`
	OccupancyVehicleID    string    `json:",omitempty" bson:"-" groups:"internal"`
}

type RailCarriageToilet struct {
	Type   string `groups:"basic,web-journey,web-journey-realtime"`
	Status string `groups:"basic,web-journey,web-journey-realtime"`
}

type JourneyDetailedBus struct {
	RegistrationNumber string `groups:"detailed,web-journey,web-journey-realtime"`
	VehicleMake        string `groups:"detailed,web-journey,web-journey-realtime"`
	VehicleColour      string `groups:"detailed,web-journey,web-journey-realtime"`
	PowerType          string `groups:"detailed,web-journey,web-journey-realtime"`
}
