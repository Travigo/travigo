package ctdf

import "strings"

// AccessibilityStatus describes one known accessibility characteristic. An
// empty value means that the source did not provide information.
type AccessibilityStatus string

const (
	AccessibilityStatusYes           AccessibilityStatus = "yes"
	AccessibilityStatusNo            AccessibilityStatus = "no"
	AccessibilityStatusPartial       AccessibilityStatus = "partial"
	AccessibilityStatusUnknown       AccessibilityStatus = "unknown"
	AccessibilityStatusNotApplicable AccessibilityStatus = "not_applicable"
)

// AssistanceDay keeps a source day group with its own opening times. An
// omitted timeband does not imply that assistance is available all day.
type AssistanceDay struct {
	Days         []string             `groups:"detailed,web-stop-detail" bson:",omitempty" json:",omitempty"`
	BankHolidays []string             `groups:"detailed,web-stop-detail" bson:",omitempty" json:",omitempty"`
	Timebands    []AssistanceTimeband `groups:"detailed,web-stop-detail" bson:",omitempty" json:",omitempty"`
}

// AssistanceTimeband keeps local times as supplied, including any zone and
// explicit offset of the end time relative to the start day.
type AssistanceTimeband struct {
	StartTime string `groups:"detailed,web-stop-detail" bson:",omitempty"`
	EndTime   string `groups:"detailed,web-stop-detail" bson:",omitempty"`
	DayOffset *int   `groups:"detailed,web-stop-detail" bson:",omitempty" json:",omitempty"`
}

// AccessibilityProfile contains the accessibility details that recur across
// stop, timetable and vehicle formats. Status values preserve unknown and
// partial reports instead of converting them to booleans.
type AccessibilityProfile struct {
	MobilityImpairedAccess    AccessibilityStatus `groups:"detailed,web-stop-summary,web-stop-detail,web-journey,web-journey-realtime,web-planner" bson:",omitempty"`
	WheelchairAccess          AccessibilityStatus `groups:"detailed,web-stop-summary,web-stop-detail,web-journey,web-journey-realtime,web-planner" bson:",omitempty"`
	StepFreeAccess            AccessibilityStatus `groups:"detailed,web-stop-summary,web-stop-detail,web-journey,web-journey-realtime,web-planner" bson:",omitempty"`
	LiftFreeAccess            AccessibilityStatus `groups:"detailed,web-stop-summary,web-stop-detail,web-journey,web-journey-realtime,web-planner" bson:",omitempty"`
	EscalatorFreeAccess       AccessibilityStatus `groups:"detailed,web-stop-summary,web-stop-detail,web-journey,web-journey-realtime,web-planner" bson:",omitempty"`
	ServicesUsuallyAccessible AccessibilityStatus `groups:"detailed,web-stop-summary,web-stop-detail,web-journey,web-journey-realtime,web-planner" bson:",omitempty"`

	LowFloor                        AccessibilityStatus `groups:"detailed,web-stop-detail,web-journey,web-journey-realtime,web-planner" bson:",omitempty"`
	Ramp                            AccessibilityStatus `groups:"detailed,web-stop-detail,web-journey,web-journey-realtime,web-planner" bson:",omitempty"`
	Hoist                           AccessibilityStatus `groups:"detailed,web-stop-detail,web-journey,web-journey-realtime,web-planner" bson:",omitempty"`
	AssistanceAvailable             AccessibilityStatus `groups:"detailed,web-stop-summary,web-stop-detail,web-journey,web-journey-realtime,web-planner" bson:",omitempty"`
	AssistanceAvailabilityCondition string              `groups:"detailed,web-stop-detail,web-journey,web-journey-realtime,web-planner" bson:",omitempty"`
	AssistanceTimes                 []AssistanceDay     `groups:"detailed,web-stop-detail" bson:",omitempty" json:",omitempty"`
	AssistanceOperatorRef           string              `groups:"detailed,web-stop-detail" bson:",omitempty" json:",omitempty"`
	AssistanceBookingPhoneNumber    string              `groups:"detailed,web-stop-detail" bson:",omitempty" json:",omitempty"`
	AssistanceRequired              string              `groups:"detailed,web-stop-detail,web-journey,web-journey-realtime,web-planner" bson:",omitempty"`
	AssistedBoardingLocation        string              `groups:"detailed,web-stop-detail,web-journey,web-journey-realtime,web-planner" bson:",omitempty"`

	AudioInformation          AccessibilityStatus `groups:"detailed,web-stop-detail,web-journey,web-journey-realtime,web-planner" bson:",omitempty"`
	AudioForHearingImpaired   AccessibilityStatus `groups:"detailed,web-stop-detail,web-journey,web-journey-realtime,web-planner" bson:",omitempty"`
	VisualInformation         AccessibilityStatus `groups:"detailed,web-stop-detail,web-journey,web-journey-realtime,web-planner" bson:",omitempty"`
	VisualForVisuallyImpaired AccessibilityStatus `groups:"detailed,web-stop-detail,web-journey,web-journey-realtime,web-planner" bson:",omitempty"`
	TactileGuidance           AccessibilityStatus `groups:"detailed,web-stop-detail,web-journey,web-journey-realtime,web-planner" bson:",omitempty"`
	LargePrintInformation     AccessibilityStatus `groups:"detailed,web-stop-detail,web-journey,web-journey-realtime,web-planner" bson:",omitempty"`
	GuideDogsAllowed          AccessibilityStatus `groups:"detailed,web-stop-detail,web-journey,web-journey-realtime,web-planner" bson:",omitempty"`
	AutomaticDoors            AccessibilityStatus `groups:"detailed,web-stop-detail,web-journey,web-journey-realtime,web-planner" bson:",omitempty"`

	HighFloor            AccessibilityStatus `groups:"detailed,web-stop-detail" bson:",omitempty" json:",omitempty"`
	HoistOperatingRadius string              `groups:"detailed,web-stop-detail" bson:",omitempty" json:",omitempty"`
	RampBearingCapacity  string              `groups:"detailed,web-stop-detail" bson:",omitempty" json:",omitempty"`
	SuitableFor          []string            `groups:"detailed,web-stop-detail" bson:",omitempty" json:",omitempty"`

	WheelchairAreas           *int   `groups:"detailed,web-journey,web-journey-realtime,web-planner" bson:",omitempty"`
	WheelchairBookingRequired *bool  `groups:"detailed,web-journey,web-journey-realtime,web-planner" bson:",omitempty"`
	NumberOfSteps             *int   `groups:"detailed,web-stop-detail,web-journey,web-journey-realtime,web-planner" bson:",omitempty"`
	BoardingHeight            string `groups:"detailed,web-stop-detail,web-journey,web-journey-realtime,web-planner" bson:",omitempty"`
	PlatformGap               string `groups:"detailed,web-stop-detail,web-journey,web-journey-realtime,web-planner" bson:",omitempty"`
	AccessAreaWidth           string `groups:"detailed,web-stop-detail,web-journey,web-journey-realtime,web-planner" bson:",omitempty"`
	AccessAreaHeight          string `groups:"detailed,web-stop-detail,web-journey,web-journey-realtime,web-planner" bson:",omitempty"`
	WheelchairTurningCircle   string `groups:"detailed,web-journey,web-journey-realtime,web-planner" bson:",omitempty"`
	Note                      string `groups:"detailed,web-stop-detail,web-journey,web-journey-realtime,web-planner" bson:",omitempty"`
	InformationURL            string `groups:"detailed,web-stop-detail,web-journey,web-journey-realtime,web-planner" bson:",omitempty"`
}

// ParseAccessibilityStatus maps the common boolean and limitation-status
// spellings used by GTFS, NaPTAN, NeTEx and TransXChange into CTDF values.
func ParseAccessibilityStatus(value string) AccessibilityStatus {
	normalized := strings.ToLower(strings.TrimSpace(value))
	normalized = strings.NewReplacer("_", "", "-", "", " ", "").Replace(normalized)
	switch normalized {
	case "":
		return ""
	case "true", "1", "yes", "y", "accessible", "available", "full", "suitable", "designated", "permissive":
		return AccessibilityStatusYes
	case "false", "0", "no", "n", "notaccessible", "inaccessible", "unavailable", "unsuitable", "none":
		return AccessibilityStatusNo
	case "partial", "partially", "limited":
		return AccessibilityStatusPartial
	case "unknown", "notknown", "notprovided", "notrecorded", "notspecified", "notstated", "noinformation":
		return AccessibilityStatusUnknown
	case "notapplicable", "na":
		return AccessibilityStatusNotApplicable
	default:
		return AccessibilityStatusUnknown
	}
}

// ParseAssistanceAvailability preserves the timing and booking conditions shared
// by NaPTAN and TransXChange.
func ParseAssistanceAvailability(value string) (AccessibilityStatus, string) {
	normalized := strings.ToLower(strings.NewReplacer("_", "", "-", "", " ", "").Replace(strings.TrimSpace(value)))
	switch normalized {
	case "availableifbooked":
		return AccessibilityStatusYes, "Available if booked"
	case "availableatcertaintimes":
		return AccessibilityStatusPartial, "Available at certain times"
	default:
		return ParseAccessibilityStatus(value), ""
	}
}

// IsEmpty reports whether a profile has any accessibility information.
func (profile *AccessibilityProfile) IsEmpty() bool {
	if profile == nil {
		return true
	}
	return profile.MobilityImpairedAccess == "" && profile.WheelchairAccess == "" && profile.StepFreeAccess == "" &&
		profile.LiftFreeAccess == "" && profile.EscalatorFreeAccess == "" && profile.ServicesUsuallyAccessible == "" &&
		profile.LowFloor == "" && profile.Ramp == "" && profile.Hoist == "" && profile.AssistanceAvailable == "" &&
		len(profile.AssistanceTimes) == 0 && profile.AssistanceOperatorRef == "" && profile.AssistanceBookingPhoneNumber == "" &&
		profile.HighFloor == "" && profile.HoistOperatingRadius == "" && profile.RampBearingCapacity == "" && len(profile.SuitableFor) == 0 &&
		profile.AssistanceAvailabilityCondition == "" && profile.AssistanceRequired == "" && profile.AssistedBoardingLocation == "" && profile.AudioInformation == "" &&
		profile.AudioForHearingImpaired == "" && profile.VisualInformation == "" && profile.VisualForVisuallyImpaired == "" &&
		profile.TactileGuidance == "" && profile.LargePrintInformation == "" && profile.GuideDogsAllowed == "" &&
		profile.AutomaticDoors == "" && profile.WheelchairAreas == nil && profile.WheelchairBookingRequired == nil &&
		profile.NumberOfSteps == nil && profile.BoardingHeight == "" && profile.PlatformGap == "" &&
		profile.AccessAreaWidth == "" && profile.AccessAreaHeight == "" && profile.WheelchairTurningCircle == "" &&
		profile.Note == "" && profile.InformationURL == ""
}

// AccessibilityPathway is one directional edge in an indoor station access
// graph, such as a walkway, staircase or elevator.
type AccessibilityPathway struct {
	Identifier           string                   `groups:"detailed,web-stop-detail" bson:",omitempty"`
	FromStopRef          string                   `groups:"detailed,web-stop-detail" bson:",omitempty"`
	ToStopRef            string                   `groups:"detailed,web-stop-detail" bson:",omitempty"`
	Mode                 AccessibilityPathwayMode `groups:"detailed,web-stop-detail" bson:",omitempty"`
	Bidirectional        bool                     `groups:"detailed,web-stop-detail" bson:",omitempty"`
	LengthMetres         float64                  `groups:"detailed,web-stop-detail" bson:",omitempty"`
	TraversalTimeSeconds int                      `groups:"detailed,web-stop-detail" bson:",omitempty"`
	StairCount           int                      `groups:"detailed,web-stop-detail" bson:",omitempty"`
	MaximumSlope         float64                  `groups:"detailed,web-stop-detail" bson:",omitempty"`
	MinimumWidthMetres   float64                  `groups:"detailed,web-stop-detail" bson:",omitempty"`
	SignpostedAs         string                   `groups:"detailed,web-stop-detail" bson:",omitempty"`
	ReversedSignpostedAs string                   `groups:"detailed,web-stop-detail" bson:",omitempty"`
}

type AccessibilityPathwayMode string

const (
	AccessibilityPathwayWalkway        AccessibilityPathwayMode = "walkway"
	AccessibilityPathwayStairs         AccessibilityPathwayMode = "stairs"
	AccessibilityPathwayMovingSidewalk AccessibilityPathwayMode = "moving_sidewalk"
	AccessibilityPathwayEscalator      AccessibilityPathwayMode = "escalator"
	AccessibilityPathwayElevator       AccessibilityPathwayMode = "elevator"
	AccessibilityPathwayFareGate       AccessibilityPathwayMode = "fare_gate"
	AccessibilityPathwayExitGate       AccessibilityPathwayMode = "exit_gate"
)
