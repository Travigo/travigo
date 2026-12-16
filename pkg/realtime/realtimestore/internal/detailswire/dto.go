package detailswire

import "time"

//go:generate sh generate.sh

//msgp:tuple WireTime StoredRealtimeJourney StoredJourney StoredJourneyCall StoredService StoredOperator StoredRealtimeStop DataSourceReference Location RealtimeJourneyOccupancy RealtimeJourneyStopOccupancy JourneyDetailedBus JourneyDetailedRail RailTrain RailTrainAllocationWindow RailTrainFormation RailTrainFormationWindow RailCarriage RailCarriageToilet AccessibilityProfile CacheLocation RailObservation RailAllocation

type WireTime struct {
	At     time.Time
	Offset int
}
type StoredRealtimeJourney struct {
	PrimaryIdentifier   string
	OtherIdentifiers    map[string]string
	OtherIdentifiersSet bool
	ActivelyTracked     bool

	Service              *StoredService
	JourneyRunDate       WireTime
	SourceTripID         string
	CreationDateTime     WireTime
	ModificationDateTime WireTime

	DataSource                             *DataSourceReference
	VehicleLocation                        *Location
	VehicleLocationDesc                    string
	VehicleBearing                         float64
	DepartedStopRef                        string
	NextStopRef                            string
	NextStopIndex                          int
	Stops                                  map[string]*StoredRealtimeStop
	StopsSet                               bool
	Offset                                 int64
	Reliability                            string
	VehicleRef                             string
	VehicleRefs                            map[string]string
	VehicleRefsSet                         bool
	VehicleRefObservedAt                   map[string]WireTime
	VehicleRefObservedAtSet                bool
	VehicleRegistration                    string
	Cancelled                              bool
	SuppressFromDepartures                 bool
	SuppressFromDepartureDates             []string
	SuppressFromDepartureDatesSet          bool
	ReplacedByJourneyRef                   string
	Occupancy                              *RealtimeJourneyOccupancy
	OccupancyObservedAt                    WireTime
	OccupancyDataSourceID                  string
	OccupancyVehicleID                     string
	DarwinFormationLoadingObservedAt       WireTime
	DarwinFormationLoadingLocationByFID    map[string]string
	DarwinFormationLoadingLocationByFIDSet bool
	DarwinFormationLoadingSummaryFID       string
	DarwinFormationLoadingClearPending     bool
	DetailedBus                            *JourneyDetailedBus
}
type StoredJourney struct {
	PrimaryIdentifier      string
	ServiceRef             string
	Service                *StoredService
	OperatorRef            string
	Operator               *StoredOperator
	DepartureTimezone      string
	TrackRef               string
	DestinationDisplay     string
	ReplacesJourneyRefs    []string
	ReplacesJourneyRefsSet bool
	ScheduleAmendmentRef   string
	Calls                  []StoredJourneyCall
	CallsSet               bool
}
type StoredJourneyCall struct {
	StopRef             string
	FormationID         string
	GTFSStopSequence    int
	HasGTFSStopSequence bool
	Arrival             *WireTime
	Departure           *WireTime
	Platform            string
	Activity            []string
	ActivitySet         bool
	Start               bool
	End                 bool
	Distance            int
	DestinationDisplay  string
	TrackRef            string
	PassingPath         []string
	PassingPathSet      bool
}
type StoredService struct {
	PrimaryIdentifier    string
	ServiceName          string
	OperatorRef          string
	BrandColour          string
	SecondaryBrandColour string
	BrandIcon            string
	BrandDisplayMode     string
	TransportType        string
}
type StoredOperator struct {
	PrimaryIdentifier string
	PrimaryName       string
	TransportType     string
}
type StoredRealtimeStop struct {
	StopRef               string
	JourneyStopIndex      int
	Occupancy             *RealtimeJourneyStopOccupancy
	OccupancyObservedAt   WireTime
	OccupancyDataSourceID string
	OccupancyVehicleID    string
	Platform              string
	ArrivalTime           WireTime
	DepartureTime         WireTime
	TimeType              string
	Cancelled             bool
}
type DataSourceReference struct {
	OriginalFormat string
	ProviderName   string
	ProviderID     string
	DatasetID      string
	Timestamp      string
}
type Location struct {
	Type           string
	Coordinates    []float64
	CoordinatesSet bool
}
type RealtimeJourneyOccupancy struct {
	OccupancyAvailable       bool
	ActualValues             bool
	WheelchairInformation    bool
	SeatedInformation        bool
	TotalPercentageOccupancy int
	Capacity                 int
	SeatedCapacity           int
	WheelchairCapacity       int
	Occupancy                int
	SeatedOccupancy          int
	WheelchairOccupancy      int
}
type RealtimeJourneyStopOccupancy struct {
	Status         string
	Percentage     *int
	PercentageType string
	Timing         string
}
type JourneyDetailedBus struct {
	RegistrationNumber string
	VehicleMake        string
	VehicleColour      string
	PowerType          string
}

type JourneyDetailedRail struct {
	Trains                  []RailTrain
	TrainsSet               bool
	Formations              []RailTrainFormation
	FormationsSet           bool
	Seating                 []string
	SeatingSet              bool
	SleeperAvailable        bool
	Sleepers                []string
	SleepersSet             bool
	ReservationRequired     bool
	ReservationBikeRequired bool
	ReservationRecommended  bool
	CateringAvailable       bool
	CateringDescription     string
	ReplacementBus          bool
}

type RailTrain struct {
	ID                   string
	Position             int
	AllocationSequence   int
	ValidFrom            string
	ValidUntil           string
	ValidFromStopRef     string
	ValidUntilStopRef    string
	AllocationWindows    []RailTrainAllocationWindow
	AllocationWindowsSet bool
	Reversed             bool
	VehicleType          string
	VehicleTypeName      string
	PowerType            string
	FleetID              string
	TrainLength          int
	Carriages            []RailCarriage
	CarriagesSet         bool
	SpeedKMH             int
	AirConditioning      bool
	WiFi                 bool
	Toilets              bool
	PowerPlugs           bool
	USBPlugs             bool
	DisabledAccess       bool
	BicycleSpaces        bool
	Accessibility        *AccessibilityProfile
}

type RailTrainAllocationWindow struct {
	AllocationSequence int
	Position           int
	ValidFrom          string
	ValidUntil         string
	ValidFromStopRef   string
	ValidUntilStopRef  string
	Reversed           bool
}

type RailTrainFormation struct {
	Trains               []RailTrain
	TrainsSet            bool
	AllocationWindows    []RailTrainFormationWindow
	AllocationWindowsSet bool
}

type RailTrainFormationWindow struct {
	ValidFrom         string
	ValidUntil        string
	ValidFromStopRef  string
	ValidUntilStopRef string
}

type RailCarriage struct {
	ID                    string
	Label                 string
	CarriageType          string
	VehicleRole           string
	SeatingClasses        []string
	SeatingClassesSet     bool
	Toilets               []RailCarriageToilet
	ToiletsSet            bool
	CarriageID            string
	VehicleID             string
	VehiclePosition       int
	SpecificType          string
	Livery                string
	LengthMM              int
	SeatCount             int
	Occupancy             int
	OccupancyStatus       string
	OccupancyObservedAt   WireTime
	OccupancyDataSourceID string
	OccupancyVehicleID    string
}

type RailCarriageToilet struct {
	Type   string
	Status string
}

type AccessibilityProfile struct {
	MobilityImpairedAccess          string
	WheelchairAccess                string
	StepFreeAccess                  string
	LiftFreeAccess                  string
	EscalatorFreeAccess             string
	ServicesUsuallyAccessible       string
	LowFloor                        string
	Ramp                            string
	Hoist                           string
	AssistanceAvailable             string
	AssistanceAvailabilityCondition string
	AssistanceRequired              string
	AssistedBoardingLocation        string
	AudioInformation                string
	AudioForHearingImpaired         string
	VisualInformation               string
	VisualForVisuallyImpaired       string
	TactileGuidance                 string
	LargePrintInformation           string
	GuideDogsAllowed                string
	AutomaticDoors                  string
	WheelchairAreas                 *int
	WheelchairBookingRequired       *bool
	NumberOfSteps                   *int
	BoardingHeight                  string
	PlatformGap                     string
	AccessAreaWidth                 string
	AccessAreaHeight                string
	WheelchairTurningCircle         string
	Note                            string
	InformationURL                  string
}

type RailObservation struct {
	ObservedAt     WireTime
	Source         string
	Confidence     string
	SignallingArea string
	BerthID        string
}
type CacheLocation struct {
	Location             Location
	Position             *RailObservation
	Bearing              float64
	ObservedAt           WireTime
	ObservedAtUnixMillis int64
}
type RailAllocation struct {
	Rail                                  JourneyDetailedRail
	Enriched                              bool
	ObservedAt                            *WireTime
	ObservedAtUnixMillis                  int64
	ReceivedAtUnixMillis                  int64
	ReceivedAtOrder                       string
	ProviderObservedAtWatermarkUnixMillis int64
}
