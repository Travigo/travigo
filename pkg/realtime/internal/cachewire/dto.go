package cachewire

import "github.com/travigo/travigo/pkg/ctdf"

//go:generate sh generate.sh

//msgp:shim ctdf.AccessibilityStatus as:string using:string/ctdf.AccessibilityStatus
//msgp:shim ctdf.AccessibilityPathwayMode as:string using:string/ctdf.AccessibilityPathwayMode
//msgp:shim ctdf.TransportType as:string using:string/ctdf.TransportType
//msgp:tuple RailStop DataSource Location Accessibility Pathway Association Platform Entrance DarwinIdentity StopServices StopService ServiceRoute StopAccess AssistanceDay AssistanceTimeband

// RailStop preserves the JSON-visible fields of a BSON-backed CTDF stop.
// A populated Services relation follows the v1 tuple as a v2 suffix.
type RailStop struct {
	PrimaryIdentifier     string
	OtherIdentifiers      []string
	CreationDateTime      string
	ModificationDateTime  string
	DataSource            *DataSource
	PrimaryName           string
	Descriptor            string
	Website               string
	LocationType          string
	PlatformCode          string
	WheelchairBoarding    string
	Accessibility         *Accessibility
	AccessibilityPathways []Pathway
	TransportTypes        []ctdf.TransportType
	Timezone              string
	Location              *Location
	Active                bool
	Associations          []*Association
	Platforms             []*Platform
	Entrances             []*Entrance
	Present               uint8
}

const (
	IdentifiersPresent uint8 = 1 << iota
	PathwaysPresent
	TransportTypesPresent
	ServicesPresent
	AssociationsPresent
	PlatformsPresent
	EntrancesPresent
)

type DataSource struct {
	OriginalFormat string
	ProviderName   string
	ProviderID     string
	DatasetID      string
	Timestamp      string
}

type Location struct {
	Type               string
	Coordinates        []float64
	CoordinatesPresent bool
}

// Match CTDF field names and types so conversion cannot omit a field.
// Fields marked msg:"-" travel in the optional StopAccess suffix.
type Accessibility struct {
	MobilityImpairedAccess          ctdf.AccessibilityStatus
	WheelchairAccess                ctdf.AccessibilityStatus
	StepFreeAccess                  ctdf.AccessibilityStatus
	LiftFreeAccess                  ctdf.AccessibilityStatus
	EscalatorFreeAccess             ctdf.AccessibilityStatus
	ServicesUsuallyAccessible       ctdf.AccessibilityStatus
	LowFloor                        ctdf.AccessibilityStatus
	Ramp                            ctdf.AccessibilityStatus
	Hoist                           ctdf.AccessibilityStatus
	AssistanceAvailable             ctdf.AccessibilityStatus
	AssistanceAvailabilityCondition string
	AssistanceTimes                 []ctdf.AssistanceDay `msg:"-"`
	AssistanceOperatorRef           string               `msg:"-"`
	AssistanceBookingPhoneNumber    string               `msg:"-"`
	AssistanceRequired              string
	AssistedBoardingLocation        string
	AudioInformation                ctdf.AccessibilityStatus
	AudioForHearingImpaired         ctdf.AccessibilityStatus
	VisualInformation               ctdf.AccessibilityStatus
	VisualForVisuallyImpaired       ctdf.AccessibilityStatus
	TactileGuidance                 ctdf.AccessibilityStatus
	LargePrintInformation           ctdf.AccessibilityStatus
	GuideDogsAllowed                ctdf.AccessibilityStatus
	AutomaticDoors                  ctdf.AccessibilityStatus
	HighFloor                       ctdf.AccessibilityStatus `msg:"-"`
	HoistOperatingRadius            string                   `msg:"-"`
	RampBearingCapacity             string                   `msg:"-"`
	SuitableFor                     []string                 `msg:"-"`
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

// Match CTDF field names and types so conversion cannot omit a field.
type Pathway struct {
	Identifier           string
	FromStopRef          string
	ToStopRef            string
	Mode                 ctdf.AccessibilityPathwayMode
	Bidirectional        bool
	LengthMetres         float64
	TraversalTimeSeconds int
	StairCount           int
	MaximumSlope         float64
	MinimumWidthMetres   float64
	SignpostedAs         string
	ReversedSignpostedAs string
}

type Association struct {
	Type                 string
	AssociatedIdentifier string
}

type Platform struct {
	PrimaryIdentifier string
	PrimaryName       string
	Location          *Location
	Accessibility     *Accessibility
}

type Entrance struct {
	PrimaryIdentifier string
	PrimaryName       string
	Location          *Location
}

// DarwinIdentity is an ordered tuple used by the cross-format comparator in
// Darwin's Lua. Changing field order requires a new wire version.
type DarwinIdentity struct {
	Ref  string
	Date string
	RID  string
	UID  string
}

// StopServices is present only in TVRS v2. Keep the v1 RailStop tuple stable.
type StopServices struct{ Services []*StopService }
type StopService struct {
	PrimaryIdentifier                                              string
	OtherIdentifiers                                               []string
	CreationDateTime, ModificationDateTime                         string
	DataSource                                                     *DataSource
	ServiceName, Description, Website, NetworkRef, OperatorRef     string
	Routes                                                         []ServiceRoute
	BrandColour, SecondaryBrandColour, BrandIcon, BrandDisplayMode string
	StopNameOverrides                                              map[string]string
	TransportType                                                  ctdf.TransportType
	IdentifiersSet, RoutesSet, OverridesSet                        bool
}
type ServiceRoute struct{ Origin, Destination, Description string }

// StopAccess carries the optional fields beyond the original accessibility tuple.
// Keep the existing Accessibility tuple and its 31 fields byte-compatible.
type StopAccess struct {
	AssistanceTimes              []AssistanceDay
	AssistanceOperatorRef        string
	AssistanceBookingPhoneNumber string
	HighFloor                    ctdf.AccessibilityStatus
	HoistOperatingRadius         string
	RampBearingCapacity          string
	SuitableFor                  []string
}

type AssistanceDay struct {
	Days         []string
	BankHolidays []string
	Timebands    []AssistanceTimeband
}

type AssistanceTimeband struct {
	StartTime string
	EndTime   string
	DayOffset *int
}
