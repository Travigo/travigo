package transxchange

import (
	"encoding/xml"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/travigo/travigo/pkg/ctdf"
)

func readStopFixture(t *testing.T, name string) *StopPoint {
	t.Helper()
	file, err := os.Open("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var doc TransXChange
	if err := doc.ParseFile(file); err != nil {
		t.Fatal(err)
	}
	if len(doc.StopPoints) != 1 || doc.StopPoints[0].AtcoCode != "9990TEST0001" {
		t.Fatalf("unexpected stops: %+v", doc.StopPoints)
	}
	return doc.StopPoints[0]
}

func TestStopAccessibilityProfile(t *testing.T) {
	stop := readStopFixture(t, "stop-accessibility-2.5.xml")
	zero, one := 0, 1
	want := &ctdf.AccessibilityProfile{
		MobilityImpairedAccess: "partial", WheelchairAccess: "no", StepFreeAccess: "yes",
		LiftFreeAccess: "unknown", AudioInformation: "yes", ServicesUsuallyAccessible: "yes",
		AssistanceAvailable: "partial", AssistanceAvailabilityCondition: "Available at certain times",
		AssistanceOperatorRef: "DEMO", AssistanceBookingPhoneNumber: "01632960000",
		AssistanceTimes: []ctdf.AssistanceDay{
			{Days: []string{"MondayToFriday"}, Timebands: []ctdf.AssistanceTimeband{{StartTime: "09:00:00", EndTime: "16:00:00"}}},
			{Days: []string{"Saturday"}, Timebands: []ctdf.AssistanceTimeband{{StartTime: "21:00:00", EndTime: "01:00:00", DayOffset: &one}}},
		},
		InformationURL: "https://example.org/access", Note: "Meet at bay 2.",
		LowFloor: "yes", Hoist: "no", Ramp: "yes", NumberOfSteps: &zero, BoardingHeight: "0.20",
		PlatformGap: "0.05", AccessAreaWidth: "1.25", AutomaticDoors: "no", GuideDogsAllowed: "yes",
		AssistanceRequired: "rampRequired", AssistedBoardingLocation: "boardOnlyAtSpecifiedPositions",
	}
	if got := stop.StopAccessibility.ToCTDF(); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestStopAssistanceDayTypes(t *testing.T) {
	var assessment StopAccessibility
	if err := xml.Unmarshal([]byte(`<StopAccessibility>
      <AssistanceTimes>
        <DayType><Monday/><Thursday/>
          <Timeband><StartTime>08:00:00Z</StartTime><EndTime>12:00:00Z</EndTime><DayOffset>0</DayOffset></Timeband>
          <Timeband><StartTime>14:00:00Z</StartTime><EndTime>18:00:00Z</EndTime></Timeband>
        </DayType>
        <DayType><BankHolidays><AllBankHolidays/></BankHolidays></DayType>
        <DayType/>
      </AssistanceTimes>
    </StopAccessibility>`), &assessment); err != nil {
		t.Fatal(err)
	}
	zero := 0
	want := []ctdf.AssistanceDay{
		{Days: []string{"Monday", "Thursday"}, Timebands: []ctdf.AssistanceTimeband{
			{StartTime: "08:00:00Z", EndTime: "12:00:00Z", DayOffset: &zero},
			{StartTime: "14:00:00Z", EndTime: "18:00:00Z"},
		}},
		{BankHolidays: []string{"AllBankHolidays"}},
	}
	if p := assessment.ToCTDF(); p == nil || p.AssistanceAvailable != "" || !reflect.DeepEqual(p.AssistanceTimes, want) {
		t.Fatalf("unexpected hours or inferred availability: %+v", p)
	}
}

func TestStopBoardingEquipment(t *testing.T) {
	for _, element := range []string{"AccessVehicleEquipment", "AccessVehicle", "WheelchairUse"} {
		var a StopAccessibility
		body := `<StopAccessibility><AssistanceAvailability>availableIfBooked</AssistanceAvailability>
        <equipment><HighFloor>0</HighFloor><HoistOperatingRadius>1.23</HoistOperatingRadius>
        <RampBearingCapacity>300</RampBearingCapacity><HeightOfAccessArea>1.95</HeightOfAccessArea>
        <SuitableFor>wheelchair  walkingFrame</SuitableFor></equipment></StopAccessibility>`
		if err := xml.Unmarshal([]byte(strings.ReplaceAll(body, "equipment", element)), &a); err != nil {
			t.Fatal(err)
		}
		p := a.ToCTDF()
		if p == nil || p.AssistanceAvailable != "yes" || p.AssistanceAvailabilityCondition != "Available if booked" ||
			p.HighFloor != "no" || p.HoistOperatingRadius != "1.23" || p.RampBearingCapacity != "300" ||
			p.AccessAreaHeight != "1.95" || !reflect.DeepEqual(p.SuitableFor, []string{"wheelchair", "walkingFrame"}) {
			t.Errorf("%s: %+v", element, p)
		}
	}
}

func TestNoStopAssessment(t *testing.T) {
	stop := readStopFixture(t, "stop-without-accessibility-2.4.xml")
	if stop.CommonName != "Example Square" || stop.StopAccessibility.ToCTDF() != nil {
		t.Fatalf("unexpected 2.4 stop: %+v", stop)
	}
	var a StopAccessibility
	if err := xml.Unmarshal([]byte(`<StopAccessibility><MobilityImpairedAccess>useDefaultByType</MobilityImpairedAccess><Note>  </Note><AccessVehicleEquipmentRef>r1</AccessVehicleEquipmentRef></StopAccessibility>`), &a); err != nil {
		t.Fatal(err)
	}
	if len(a.Unsupported) != 1 || a.Unsupported[0].Local != "AccessVehicleEquipmentRef" || a.ToCTDF() != nil {
		t.Fatalf("expected an unresolved reference without an assessment: %+v", a)
	}
	var blank StopAccessibility
	if err := xml.Unmarshal([]byte(`<StopAccessibility><AccessVehicleEquipment>
        <BoardingHeight> </BoardingHeight><GapToPlatform>  </GapToPlatform>
        <AssistanceNeeded> </AssistanceNeeded><AssistedBoardingLocation>  </AssistedBoardingLocation>
    </AccessVehicleEquipment></StopAccessibility>`), &blank); err != nil {
		t.Fatal(err)
	}
	if got := blank.ToCTDF(); got != nil {
		t.Fatalf("blank boarding fields would override another assessment: %+v", got)
	}
}
