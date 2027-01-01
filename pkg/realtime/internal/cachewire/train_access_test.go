package cachewire

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/travigo/travigo/pkg/ctdf"
)

func TestTrainAccessTuples(t *testing.T) {
	zero := 0
	legacy := ctdf.AccessibilityProfile{WheelchairAccess: "yes", NumberOfSteps: &zero, Note: "Bay 2"}
	original := Accessibility(legacy)
	old, err := original.MarshalMsg(nil)
	if err != nil {
		t.Fatal(err)
	}
	extended := legacy
	extended.AssistanceTimes = []ctdf.AssistanceDay{{
		Days:         []string{"Saturday"},
		BankHolidays: []string{"holiday\xff"},
		Timebands:    []ctdf.AssistanceTimeband{{StartTime: "11:00", EndTime: "14:00", DayOffset: &zero}},
	}}
	extended.SuitableFor = []string{"Wheelchair", "test\xff\xfe"}

	var decoded TrainAccess
	// Reusing the decoder for an old tuple must clear the previous extra fields.
	for _, want := range []*ctdf.AccessibilityProfile{&extended, &legacy} {
		packed := PackTrainAccess(want)
		raw, err := packed.MarshalMsg(nil)
		if err != nil {
			t.Fatal(err)
		}
		if want == &legacy && !bytes.Equal(raw, old) {
			t.Fatal("changed the original accessibility tuple")
		}
		if len(raw) > packed.Msgsize() {
			t.Fatal("underestimated train access payload")
		}
		rest, err := decoded.UnmarshalMsg(append(raw, 0xc0))
		if err != nil || !bytes.Equal(rest, []byte{0xc0}) {
			t.Fatalf("reading one profile: %v, remainder %x", err, rest)
		}
		a, _ := json.Marshal(want)
		b, _ := json.Marshal(decoded.Profile())
		if !bytes.Equal(a, b) {
			t.Fatalf("profile changed: %s vs %s", a, b)
		}
	}
	if extended.SuitableFor[1] != "test\xff\xfe" || extended.AssistanceTimes[0].BankHolidays[0] != "holiday\xff" {
		t.Fatal("packing changed input slices")
	}
}
