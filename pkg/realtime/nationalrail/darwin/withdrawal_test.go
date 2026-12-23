package darwin

import (
	"encoding/xml"
	"testing"
)

func TestWithdrawnActualTiming(t *testing.T) {
	var timing TrainStatusTiming
	if err := xml.Unmarshal([]byte(`<dep at="12:34" atRemoved="true"/>`), &timing); err != nil {
		t.Fatal(err)
	}
	if got, _ := timing.GetTiming(); !timing.ATRemoved || !got.IsZero() {
		t.Fatal("withdrawn time retained")
	}
	timing.ET = "12:45"
	if got, err := timing.GetTiming(); err != nil || got.Format("15:04") != "12:45" {
		t.Fatal("replacement estimate lost")
	}
}
