package transxchange

import (
	"encoding/xml"
	"fmt"
	"strings"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

// StopAccessibility is a stop assessment, independent of a journey's vehicle.
type StopAccessibility struct {
	MobilityImpairedAccess              string
	WheelchairAccess                    string
	StepFreeAccess                      string
	LiftFreeAccess                      string
	EscalatorFreeAccess                 string
	ServicesAtStopAreNormallyAccessible string
	AudibleSignalsAvailable             string
	VisualSignsAvailable                string
	AssistanceAvailability              string
	AssistanceTimes                     []assistanceDay `xml:"AssistanceTimes>DayType"`
	OperatorRef                         string
	AssistanceBookingPhoneNumber        string
	InfoURL                             string `xml:"InfoUrl"`
	Note                                string

	// The 2.5 schema uses AccessVehicleEquipment. The guide also calls
	// this AccessVehicle (element diagram) and WheelchairUse (stop model).
	AccessVehicleEquipment *stopBoarding
	AccessVehicle          *stopBoarding
	WheelchairUse          *stopBoarding
	Unsupported            []xml.Name `xml:",any"`
}

type stopBoarding struct {
	BoardingEquipment
	HighFloor            string
	HoistOperatingRadius string
	RampBearingCapacity  string
	SuitableFor          string
	GuideDogsAllowed     string
	Unsupported          []xml.Name `xml:",any"`
}

type assistanceDay struct {
	Days         []xml.Name                `xml:",any"`
	Timebands    []ctdf.AssistanceTimeband `xml:"Timeband"`
	BankHolidays struct {
		Days []xml.Name `xml:",any"`
	}
}

func (source assistanceDay) toCTDF() ctdf.AssistanceDay {
	day := ctdf.AssistanceDay{Timebands: source.Timebands}
	for _, name := range source.Days {
		switch name.Local {
		case "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday", "Sunday", "MondayToFriday":
			day.Days = append(day.Days, name.Local)
		default:
			reportUnsupported([]xml.Name{name})
		}
	}
	for _, name := range source.BankHolidays.Days {
		day.BankHolidays = append(day.BankHolidays, name.Local)
	}
	return day
}

func (a *StopAccessibility) ToCTDF() *ctdf.AccessibilityProfile {
	if a == nil {
		return nil
	}
	reportUnsupported(a.Unsupported)
	status, condition := ctdf.ParseAssistanceAvailability(a.AssistanceAvailability)
	p := &ctdf.AccessibilityProfile{
		MobilityImpairedAccess:          stopStatus(a.MobilityImpairedAccess),
		WheelchairAccess:                stopStatus(a.WheelchairAccess),
		StepFreeAccess:                  stopStatus(a.StepFreeAccess),
		LiftFreeAccess:                  stopStatus(a.LiftFreeAccess),
		EscalatorFreeAccess:             stopStatus(a.EscalatorFreeAccess),
		ServicesUsuallyAccessible:       stopStatus(a.ServicesAtStopAreNormallyAccessible),
		AudioInformation:                stopStatus(a.AudibleSignalsAvailable),
		VisualInformation:               stopStatus(a.VisualSignsAvailable),
		AssistanceAvailable:             status,
		AssistanceAvailabilityCondition: condition,
		AssistanceOperatorRef:           strings.TrimSpace(a.OperatorRef),
		AssistanceBookingPhoneNumber:    strings.TrimSpace(a.AssistanceBookingPhoneNumber),
		InformationURL:                  strings.TrimSpace(a.InfoURL),
		Note:                            strings.TrimSpace(a.Note),
	}
	for _, source := range a.AssistanceTimes {
		day := source.toCTDF()
		if len(day.Days)+len(day.Timebands)+len(day.BankHolidays) > 0 {
			p.AssistanceTimes = append(p.AssistanceTimes, day)
		}
	}
	for _, equipment := range []*stopBoarding{a.AccessVehicleEquipment, a.AccessVehicle, a.WheelchairUse} {
		if equipment == nil {
			continue
		}
		reportUnsupported(equipment.Unsupported)
		equipment.apply(p)
		// Blank boarding values must not overwrite another source.
		p.BoardingHeight = strings.TrimSpace(p.BoardingHeight)
		p.PlatformGap = strings.TrimSpace(p.PlatformGap)
		p.AssistanceRequired = strings.TrimSpace(p.AssistanceRequired)
		p.AssistedBoardingLocation = strings.TrimSpace(p.AssistedBoardingLocation)
		p.HighFloor = ctdf.ParseAccessibilityStatus(equipment.HighFloor)
		p.HoistOperatingRadius = strings.TrimSpace(equipment.HoistOperatingRadius)
		p.RampBearingCapacity = strings.TrimSpace(equipment.RampBearingCapacity)
		if fields := strings.Fields(equipment.SuitableFor); len(fields) > 0 {
			p.SuitableFor = fields
		}
		p.GuideDogsAllowed = ctdf.ParseAccessibilityStatus(equipment.GuideDogsAllowed)
		break
	}
	if p.IsEmpty() {
		return nil
	}
	return p
}

func stopStatus(value string) ctdf.AccessibilityStatus {
	// A mode default is not an explicit assessment of this stop.
	if strings.TrimSpace(value) == "useDefaultByType" {
		log.Warn().Msg("TransXChange StopAccessibility: ignoring unsupported mode default useDefaultByType")
		return ""
	}
	return ctdf.ParseAccessibilityStatus(value)
}

func reportUnsupported(names []xml.Name) {
	for _, name := range names {
		log.Warn().Str("element", name.Local).Msg("Unsupported TransXChange StopAccessibility element")
	}
}

// Import assessments separately from stops_raw. An ATCO stop may not have
// arrived yet, and the stop's owner must remain free to replace its record.
func (doc *TransXChange) storeStopAccessibility(source *ctdf.DataSourceReference) error {
	batch := database.NewCollectionBatch(source.GetImportContext(), database.GetCollection(database.StopAccessibilityCollectionName), 1000, 8<<20)
	// Treat imported values as data, even when a field starts with "$".
	literal := func(value any) bson.M { return bson.M{"$literal": value} }
	for _, stop := range doc.StopPoints {
		code := strings.TrimSpace(stop.AtcoCode)
		if code == "" {
			continue
		}
		profile := stop.StopAccessibility.ToCTDF()
		if profile == nil {
			continue
		}
		ref := fmt.Sprintf(ctdf.GBStopIDFormat, code)
		// One row per source and stop. Combine sparse declarations across
		// archive members, starting afresh for a new source snapshot.
		key := bson.D{{Key: "dataset", Value: source.DatasetID}, {Key: "stop", Value: ref}}
		fields, err := bson.Marshal(profile)
		if err != nil {
			return err
		}
		sameImport := bson.M{"$eq": bson.A{"$datasource.timestamp", literal(source.Timestamp)}}
		parts := bson.A{bson.M{"$cond": bson.A{sameImport, "$accessibility", bson.M{}}}}
		if profile.AssistanceAvailable != "" {
			// The condition describes that particular availability value.
			// A new "none" must not retain a prior "Available if booked".
			parts = append(parts, bson.M{"assistanceavailabilitycondition": ""})
		}
		parts = append(parts, literal(bson.Raw(fields)))
		update := mongo.Pipeline{bson.D{{Key: "$set", Value: bson.M{
			"datasource":    literal(source),
			"stopref":       literal(ref),
			"accessibility": bson.M{"$mergeObjects": parts},
		}}}}
		model := mongo.NewUpdateOneModel().SetFilter(bson.M{"_id": key}).SetUpdate(update).SetUpsert(true)
		if err := batch.Add(model, len(fields)+2*len(ref)+len(source.DatasetID)+512); err != nil {
			return err
		}
	}
	return batch.Flush()
}
