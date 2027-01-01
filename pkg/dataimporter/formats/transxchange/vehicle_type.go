package transxchange

import (
	"strconv"
	"strings"

	"github.com/travigo/travigo/pkg/ctdf"
)

type BoardingEquipment struct {
	LowFloor                 string
	Hoist                    string
	Ramp                     string
	NumberOfSteps            *int
	BoardingHeight           string
	GapToPlatform            string
	WidthOfAccessArea        string
	HeightOfAccessArea       string
	AutomaticDoors           string
	AssistanceNeeded         string
	AssistedBoardingLocation string
}

func (access *BoardingEquipment) apply(p *ctdf.AccessibilityProfile) {
	p.LowFloor = ctdf.ParseAccessibilityStatus(access.LowFloor)
	p.Hoist = ctdf.ParseAccessibilityStatus(access.Hoist)
	p.Ramp = ctdf.ParseAccessibilityStatus(access.Ramp)
	p.NumberOfSteps = access.NumberOfSteps
	p.BoardingHeight = access.BoardingHeight
	p.PlatformGap = access.GapToPlatform
	p.AccessAreaWidth = strings.TrimSpace(access.WidthOfAccessArea)
	p.AccessAreaHeight = strings.TrimSpace(access.HeightOfAccessArea)
	p.AutomaticDoors = ctdf.ParseAccessibilityStatus(access.AutomaticDoors)
	p.AssistanceRequired = access.AssistanceNeeded
	p.AssistedBoardingLocation = access.AssistedBoardingLocation
}

type VehicleType struct {
	ID                   string `xml:"id,attr"`
	WheelchairAccessible string
	VehicleEquipment     struct {
		PassengerInfoEquipment struct {
			AccessibilityInfo []string
		}
		AccessVehicleEquipment     BoardingEquipment
		WheelchairVehicleEquipment struct {
			NumberOfWheelchairAreas *int `xml:"NumberOfWheelChairAreas"`
			BookingRequired         string
			WidthOfAccessArea       string
			HeightOfAccessArea      string
			WheelchairTurningCircle string
		}
	}
}

func (vehicleType *VehicleType) AccessibilityProfile() *ctdf.AccessibilityProfile {
	if vehicleType == nil {
		return nil
	}
	access := vehicleType.VehicleEquipment.AccessVehicleEquipment
	wheelchair := vehicleType.VehicleEquipment.WheelchairVehicleEquipment
	profile := &ctdf.AccessibilityProfile{
		WheelchairAccess:          ctdf.ParseAccessibilityStatus(vehicleType.WheelchairAccessible),
		WheelchairTurningCircle:   wheelchair.WheelchairTurningCircle,
		WheelchairAreas:           wheelchair.NumberOfWheelchairAreas,
		WheelchairBookingRequired: optionalBool(wheelchair.BookingRequired),
	}
	access.apply(profile)
	profile.AccessAreaWidth = firstNonEmptyTxc(profile.AccessAreaWidth, wheelchair.WidthOfAccessArea)
	profile.AccessAreaHeight = firstNonEmptyTxc(profile.AccessAreaHeight, wheelchair.HeightOfAccessArea)
	if profile.WheelchairAccess != "" {
		profile.MobilityImpairedAccess = profile.WheelchairAccess
	}
	for _, feature := range vehicleType.VehicleEquipment.PassengerInfoEquipment.AccessibilityInfo {
		switch strings.ToLower(strings.TrimSpace(feature)) {
		case "audioinformation":
			profile.AudioInformation = ctdf.AccessibilityStatusYes
		case "audioforhearingimpaired":
			profile.AudioForHearingImpaired = ctdf.AccessibilityStatusYes
		case "visualdisplays":
			profile.VisualInformation = ctdf.AccessibilityStatusYes
		case "displaysforvisuallyimpaired":
			profile.VisualForVisuallyImpaired = ctdf.AccessibilityStatusYes
		case "tactileplatformedges", "tactileguidingstrips":
			profile.TactileGuidance = ctdf.AccessibilityStatusYes
		case "largeprinttimetables":
			profile.LargePrintInformation = ctdf.AccessibilityStatusYes
		}
	}
	if profile.IsEmpty() {
		return nil
	}
	return profile
}

func optionalBool(value string) *bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return nil
	}
	return &parsed
}

func firstNonEmptyTxc(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
