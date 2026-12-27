package naptan

import (
	"fmt"
	"strings"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
)

var excludedDescriptorValues = map[string]bool{
	"": true, "-": true, "--": true, "unknown": true, "tba": true, "tbd": true, "n/a": true, "na": true, "none": true, "null": true,
	"not applicable": true, "not known": true, "not provided": true, "not recorded": true, "not specified": true, "unspecified": true,
	"no information": true, "no data": true, "no details": true, "no description": true, "no descriptor": true, "no name": true,
	"not available": true, "not given": true, "not supplied": true, "not stated": true, "not listed": true,
	"not reported": true, "not indicated": true, "not mentioned": true, "not identified": true, "not defined": true,
}

type StopPoint struct {
	CreationDateTime     string `xml:",attr"`
	ModificationDateTime string `xml:",attr"`
	Status               string `xml:",attr"`

	AtcoCode              string
	NaptanCode            string
	AdministrativeAreaRef string

	Descriptor *StopPointDescriptor

	NptgLocalityRef string    `xml:"Place>NptgLocalityRef"`
	LocalityCentre  bool      `xml:"Place>LocalityCentre"`
	Location        *Location `xml:"Place>Location"`

	StopClassification StopClassification
	StopAccessibility  *StopAccessibility

	StopAreas []StopPointStopAreaRef `xml:"StopAreas>StopAreaRef"`
}

type StopAccessibility struct {
	MobilityImpairedAccess              string
	WheelchairAccess                    string
	StepFreeAccess                      string
	LiftFreeAccess                      string
	EscalatorFreeAccess                 string
	AssistanceAvailability              string
	AssistenceService                   string
	ServicesAtStopAreNormallyAccessible string
	AudibleSignalsAvailable             string
	VisualSignsAvailable                string
	GuideDogsAllowed                    string
	InformationURL                      string `xml:"Info"`
	InfoURL                             string `xml:"InfoUrl"`
	LegacyInfoURL                       string `xml:"InfoIrl"`
	Note                                string
	AccessibilityNote                   string

	AccessVehicle struct {
		LowFloor                 string
		Hoist                    string
		Ramp                     string
		NumberOfSteps            *int
		BoardingHeight           string
		GapToPlatform            string
		HeightOfAccessArea       string
		AutomaticDoors           string
		AssistanceNeeded         string
		AssistedBoardingLocation string
	} `xml:"AccessVehicle"`
}

type StopClassification struct {
	StopType string

	OnStreet struct {
		Bus *BusStopClassification
	}

	OffStreet struct {
		Bus   *BusStopClassification
		Rail  *RailStopClassification
		Coach *CoachStopClassification
		Metro *MetroStopClassification
	}
}

type BusStopClassification struct {
	BusStopType string
	Bearing     string `xml:"MarkedPoint>Bearing>CompassPoint"`
}

type RailStopClassification struct {
	AnnotatedRailRef struct {
		TiplocRef   string
		CrsRef      string
		StationName string
	}
}

type CoachStopClassification struct {
}

type MetroStopClassification struct {
}

type StopPointDescriptor struct {
	CommonName      string
	ShortCommonName string
	Landmark        string
	Street          string
	Indicator       string
}

type StopPointStopAreaRef struct {
	CreationDateTime     string `xml:",attr"`
	ModificationDateTime string `xml:",attr"`
	Status               string `xml:",attr"`

	StopAreaCode string `xml:",chardata"`
}

func (orig *StopPoint) ToCTDF() *ctdf.Stop {
	creationTime, _ := time.Parse(DateTimeFormat, orig.CreationDateTime)
	modificationTime, _ := time.Parse(DateTimeFormat, orig.ModificationDateTime)

	var TransportTypes []ctdf.TransportType

	switch orig.StopClassification.StopType {
	case "BCT", "BCS", "BCQ": // busCoachTramStopOnStreet, busCoachTramStationBay, busCoachTramStationVariableBay
		if orig.StopClassification.OnStreet.Bus != nil || orig.StopClassification.OffStreet.Bus != nil {
			TransportTypes = append(TransportTypes, ctdf.TransportTypeBus)
		}

		if orig.StopClassification.OffStreet.Coach != nil {
			TransportTypes = append(TransportTypes, ctdf.TransportTypeCoach)
		}

		if orig.StopClassification.OffStreet.Metro != nil {
			TransportTypes = append(TransportTypes, ctdf.TransportTypeMetro)
		}
	case "BST", "BCE", "BCP": // busCoachAccess, busCoachStationEntrance, busCoachPrivate
		TransportTypes = []ctdf.TransportType{
			ctdf.TransportTypeBus,
			ctdf.TransportTypeCoach,
		}
	case "RPL", "RPLY": // railPlatform
		TransportTypes = []ctdf.TransportType{
			ctdf.TransportTypeRail,
		}
	case "RLY": // railAccess
		TransportTypes = []ctdf.TransportType{
			ctdf.TransportTypeRail,
		}
	case "RSE": // railStationEntrance
		TransportTypes = []ctdf.TransportType{
			ctdf.TransportTypeRail,
		}
	case "PLT": // tramMetroOrUndergroundPlatform
		if orig.StopClassification.OffStreet.Rail != nil {
			TransportTypes = append(TransportTypes, ctdf.TransportTypeRail)
		} else {
			TransportTypes = []ctdf.TransportType{
				ctdf.TransportTypeTram,
				ctdf.TransportTypeMetro,
			}
		}
	case "MET": // tramMetroOrUndergroundAccess
		TransportTypes = []ctdf.TransportType{
			ctdf.TransportTypeRail,
			ctdf.TransportTypeMetro,
		}
	case "TMU": // tramMetroOrUndergroundEntrance
		TransportTypes = []ctdf.TransportType{
			ctdf.TransportTypeRail,
			ctdf.TransportTypeMetro,
		}
	case "FER": // ferryOrPortAccess
		TransportTypes = []ctdf.TransportType{
			ctdf.TransportTypeFerry,
		}
	case "FTD": // ferryTerminalDockEntrance
		TransportTypes = []ctdf.TransportType{
			ctdf.TransportTypeFerry,
		}
	case "TXR": // taxiRank
		TransportTypes = []ctdf.TransportType{
			ctdf.TransportTypeTaxi,
		}
	case "STR": // sharedTaxiRank
		TransportTypes = []ctdf.TransportType{
			ctdf.TransportTypeTaxi,
		}
	case "AIR": // airportEntrance
		TransportTypes = []ctdf.TransportType{
			ctdf.TransportTypeAirport,
		}
	case "GAT": // airAccessArea
		TransportTypes = []ctdf.TransportType{
			ctdf.TransportTypeAirport,
		}
	default:
		TransportTypes = []ctdf.TransportType{
			ctdf.TransportTypeUnknown,
		}
	}

	descriptor := make([]string, 0, 2)

	if !excludedDescriptorValues[strings.ToLower(orig.Descriptor.Indicator)] {
		descriptor = append(descriptor, orig.Descriptor.Indicator)
	}
	if !excludedDescriptorValues[strings.ToLower(orig.Descriptor.Landmark)] {
		descriptor = append(descriptor, orig.Descriptor.Landmark)
	}

	primaryIdentifier := fmt.Sprintf(ctdf.GBStopIDFormat, orig.AtcoCode)
	ctdfStop := ctdf.Stop{
		PrimaryIdentifier: primaryIdentifier,
		OtherIdentifiers:  make([]string, 0, 4),
		PrimaryName:       orig.Descriptor.CommonName,
		Descriptor:        strings.Join(descriptor, " "),

		CreationDateTime:     creationTime,
		ModificationDateTime: modificationTime,
		TransportTypes:       TransportTypes,
		Location: &ctdf.Location{
			Type:        "Point",
			Coordinates: []float64{orig.Location.Longitude, orig.Location.Latitude},
		},

		Active:   strings.EqualFold(orig.Status, "active"),
		Timezone: "Europe/London",
	}
	if bus := orig.StopClassification.OnStreet.Bus; bus != nil {
		ctdfStop.Bearing = strings.ToUpper(strings.TrimSpace(bus.Bearing))
	}
	if stationStopTypes[orig.StopClassification.StopType] {
		ctdfStop.LocationType = "1"
	}
	ctdfStop.Accessibility = orig.StopAccessibility.ToCTDF()

	if orig.AtcoCode != "" {
		ctdfStop.OtherIdentifiers = append(ctdfStop.OtherIdentifiers, fmt.Sprintf("gb-atco-%s", orig.AtcoCode))
	}
	if orig.NaptanCode != "" {
		ctdfStop.OtherIdentifiers = append(ctdfStop.OtherIdentifiers, fmt.Sprintf("gb-naptan-%s", orig.NaptanCode))
	}
	if orig.StopClassification.OffStreet.Rail != nil && orig.StopClassification.OffStreet.Rail.AnnotatedRailRef.TiplocRef != "" {
		ctdfStop.OtherIdentifiers = append(ctdfStop.OtherIdentifiers, fmt.Sprintf("gb-tiploc-%s", orig.StopClassification.OffStreet.Rail.AnnotatedRailRef.TiplocRef))
	}
	if orig.StopClassification.OffStreet.Rail != nil && orig.StopClassification.OffStreet.Rail.AnnotatedRailRef.CrsRef != "" {
		ctdfStop.OtherIdentifiers = append(ctdfStop.OtherIdentifiers, fmt.Sprintf("gb-crs-%s", orig.StopClassification.OffStreet.Rail.AnnotatedRailRef.CrsRef))
	}

	ctdfStop.Associations = make([]*ctdf.Association, 0, len(orig.StopAreas))
	if orig.NptgLocalityRef != "" {
		ctdfStop.Associations = append(ctdfStop.Associations, &ctdf.Association{Type: "locality", AssociatedIdentifier: "gb-nptg-" + orig.NptgLocalityRef})
	}
	for i := 0; i < len(orig.StopAreas); i++ {
		stopArea := orig.StopAreas[i]

		ctdfStop.Associations = append(ctdfStop.Associations, &ctdf.Association{
			Type:                 "stop_group",
			AssociatedIdentifier: fmt.Sprintf(ctdf.StopGroupIDFormat, stopArea.StopAreaCode),
		})
	}

	return &ctdfStop
}

func (accessibility *StopAccessibility) ToCTDF() *ctdf.AccessibilityProfile {
	if accessibility == nil {
		return nil
	}

	assistanceStatus, assistanceCondition := naptanAssistanceStatus(firstNonEmptyNaptan(accessibility.AssistanceAvailability, accessibility.AssistenceService))
	profile := &ctdf.AccessibilityProfile{
		MobilityImpairedAccess:          ctdf.ParseAccessibilityStatus(accessibility.MobilityImpairedAccess),
		WheelchairAccess:                ctdf.ParseAccessibilityStatus(accessibility.WheelchairAccess),
		StepFreeAccess:                  ctdf.ParseAccessibilityStatus(accessibility.StepFreeAccess),
		LiftFreeAccess:                  ctdf.ParseAccessibilityStatus(accessibility.LiftFreeAccess),
		EscalatorFreeAccess:             ctdf.ParseAccessibilityStatus(accessibility.EscalatorFreeAccess),
		ServicesUsuallyAccessible:       ctdf.ParseAccessibilityStatus(accessibility.ServicesAtStopAreNormallyAccessible),
		AssistanceAvailable:             assistanceStatus,
		AssistanceAvailabilityCondition: assistanceCondition,
		AudioInformation:                ctdf.ParseAccessibilityStatus(accessibility.AudibleSignalsAvailable),
		VisualInformation:               ctdf.ParseAccessibilityStatus(accessibility.VisualSignsAvailable),
		GuideDogsAllowed:                ctdf.ParseAccessibilityStatus(accessibility.GuideDogsAllowed),
		LowFloor:                        ctdf.ParseAccessibilityStatus(accessibility.AccessVehicle.LowFloor),
		Hoist:                           ctdf.ParseAccessibilityStatus(accessibility.AccessVehicle.Hoist),
		Ramp:                            ctdf.ParseAccessibilityStatus(accessibility.AccessVehicle.Ramp),
		NumberOfSteps:                   accessibility.AccessVehicle.NumberOfSteps,
		BoardingHeight:                  accessibility.AccessVehicle.BoardingHeight,
		PlatformGap:                     accessibility.AccessVehicle.GapToPlatform,
		AutomaticDoors:                  ctdf.ParseAccessibilityStatus(accessibility.AccessVehicle.AutomaticDoors),
		AssistanceRequired:              accessibility.AccessVehicle.AssistanceNeeded,
		AssistedBoardingLocation:        accessibility.AccessVehicle.AssistedBoardingLocation,
		InformationURL:                  firstNonEmptyNaptan(accessibility.InformationURL, accessibility.InfoURL, accessibility.LegacyInfoURL),
		Note:                            firstNonEmptyNaptan(accessibility.Note, accessibility.AccessibilityNote),
	}
	if profile.IsEmpty() {
		return nil
	}
	return profile
}

func naptanAssistanceStatus(value string) (ctdf.AccessibilityStatus, string) {
	normalized := strings.ToLower(strings.NewReplacer("_", "", "-", "", " ", "").Replace(strings.TrimSpace(value)))
	switch normalized {
	case "availableifbooked":
		return ctdf.AccessibilityStatusYes, "Available if booked"
	case "availableatcertaintimes":
		return ctdf.AccessibilityStatusPartial, "Available at certain times"
	default:
		return ctdf.ParseAccessibilityStatus(value), ""
	}
}

func firstNonEmptyNaptan(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
