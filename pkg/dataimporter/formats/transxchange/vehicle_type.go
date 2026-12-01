package transxchange

import (
	"strconv"
	"strings"

	"github.com/travigo/travigo/pkg/ctdf"
)

type VehicleType struct {
	ID                   string `xml:"id,attr"`
	WheelchairAccessible string
	VehicleEquipment     struct {
		PassengerInfoEquipment struct {
			AccessibilityInfo []string
		}
		AccessVehicleEquipment struct {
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
		LowFloor:                  ctdf.ParseAccessibilityStatus(access.LowFloor),
		Hoist:                     ctdf.ParseAccessibilityStatus(access.Hoist),
		Ramp:                      ctdf.ParseAccessibilityStatus(access.Ramp),
		NumberOfSteps:             access.NumberOfSteps,
		BoardingHeight:            access.BoardingHeight,
		PlatformGap:               access.GapToPlatform,
		AccessAreaWidth:           firstNonEmptyTxc(access.WidthOfAccessArea, wheelchair.WidthOfAccessArea),
		AccessAreaHeight:          firstNonEmptyTxc(access.HeightOfAccessArea, wheelchair.HeightOfAccessArea),
		WheelchairTurningCircle:   wheelchair.WheelchairTurningCircle,
		AutomaticDoors:            ctdf.ParseAccessibilityStatus(access.AutomaticDoors),
		AssistanceRequired:        access.AssistanceNeeded,
		AssistedBoardingLocation:  access.AssistedBoardingLocation,
		WheelchairAreas:           wheelchair.NumberOfWheelchairAreas,
		WheelchairBookingRequired: optionalBool(wheelchair.BookingRequired),
	}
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
