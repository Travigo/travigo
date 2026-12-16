package queuewire

import "time"

//go:generate sh generate.sh

//msgp:tuple WireTime VehicleUpdateEvent VehicleLocationUpdate VehicleLocationEventStopUpdate VehicleLocationEventActualStopUpdate ServiceAlertUpdate DataSourceReference Location RealtimeJourneyOccupancy RealtimeJourneyStopOccupancy JourneyDetailedRail RailTrain RailTrainAllocationWindow RailTrainFormation RailTrainFormationWindow RailCarriage RailCarriageToilet AccessibilityProfile

type WireTime struct {
	At     time.Time
	Offset int
}
type VehicleUpdateEvent struct {
	LocalID               string
	MessageType           string
	SourceType            string
	VehicleLocationUpdate *VehicleLocationUpdate
	ServiceAlertUpdate    *ServiceAlertUpdate
	DataSource            *DataSourceReference
	RecordedAt            WireTime
	SubmittedAt           WireTime
}
type VehicleLocationUpdate struct {
	Location                   Location
	Bearing                    float64
	Timeframe                  string
	IdentifyingInformation     map[string]string
	IdentifyingInformationSet  bool
	TripDelaySeconds           *int32
	PositionRecordedAt         *WireTime
	AtStop                     *VehicleLocationEventStopUpdate
	StopUpdates                []VehicleLocationEventStopUpdate
	StopUpdatesSet             bool
	ActualStopUpdates          []VehicleLocationEventActualStopUpdate
	ActualStopUpdatesSet       bool
	Occupancy                  RealtimeJourneyOccupancy
	DetailedRailInformation    *JourneyDetailedRail
	ClearVehicleOccupancy      bool
	ClearRailCarriageOccupancy bool
	VehicleIdentifier          string
	VehicleDataProvider        string
	VehicleRegistration        string
}
type VehicleLocationEventStopUpdate struct {
	StopID                   string
	JourneyStopIndex         int
	HasJourneyStopIndex      bool
	StopSequence             uint32
	HasStopSequence          bool
	Occupancy                *RealtimeJourneyStopOccupancy
	ClearOccupancy           bool
	ClearOccupancyTiming     string
	ClearBoardingRestriction bool
	ArrivalTime              WireTime
	DepartureTime            WireTime
	ExcludeForecast          bool
	ArrivalOffset            int
	DepartureOffset          int
	HasArrivalOffset         bool
	HasDepartureOffset       bool
}
type VehicleLocationEventActualStopUpdate struct {
	StopID         string
	ArrivalTime    WireTime
	DepartureTime  WireTime
	Order          int
	HasOrder       bool
	SourceRevision string
	RevisionAt     WireTime
}
type ServiceAlertUpdate struct {
	Type                          string
	Title                         string
	Description                   string
	ValidFrom                     WireTime
	ValidUntil                    WireTime
	IdentifyingInformation        []map[string]string
	IdentifyingInformationSet     bool
	IdentifyingInformationNilMaps []bool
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
