package vehicletracker

import (
	"encoding/json"
	"testing"
)

func TestRealtimeIdentificationEventKeepsSiriLookupReferences(t *testing.T) {
	event := RealtimeIdentifyFailureElasticEvent{
		ServiceNameRef:                 "line-ref",
		VehicleJourneyRef:              "vehicle-journey-ref",
		DatedVehicleJourneyRef:         "dated-journey-ref",
		TicketMachineJourneyCode:       "ticket-machine-code",
		BlockRef:                       "block-ref",
		OriginRef:                      "origin-ref",
		DestinationRef:                 "destination-ref",
		DirectionRef:                   "outbound",
		OriginAimedDepartureTime:       "2026-11-30T09:00:00Z",
		OriginAimedDepartureTimeStatus: siriAimedDepartureTimeStatus("2026-11-30T09:00:00Z"),
		FramedVehicleJourneyDate:       "2026-11-30",
	}

	encoded, err := json.Marshal(event)
	if err != nil {
		t.Fatalf("marshal identification event: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("unmarshal identification event: %v", err)
	}

	want := map[string]string{
		"ServiceNameRef":                 "line-ref",
		"VehicleJourneyRef":              "vehicle-journey-ref",
		"DatedVehicleJourneyRef":         "dated-journey-ref",
		"TicketMachineJourneyCode":       "ticket-machine-code",
		"BlockRef":                       "block-ref",
		"OriginRef":                      "origin-ref",
		"DestinationRef":                 "destination-ref",
		"DirectionRef":                   "outbound",
		"OriginAimedDepartureTime":       "2026-11-30T09:00:00Z",
		"OriginAimedDepartureTimeStatus": "valid",
		"FramedVehicleJourneyDate":       "2026-11-30",
	}
	for key, value := range want {
		if got, ok := decoded[key].(string); !ok || got != value {
			t.Errorf("%s = %v, want %q", key, decoded[key], value)
		}
	}
}

func TestSiriAimedDepartureDiagnosticStatus(t *testing.T) {
	for _, test := range []struct{ input, want string }{
		{"", "missing"},
		{"   ", "missing"},
		{"2026-11-30T09:00:00+00:00", "valid"},
		{"bad-time", "invalid"},
	} {
		if got := siriAimedDepartureTimeStatus(test.input); got != test.want {
			t.Errorf("siriAimedDepartureTimeStatus(%q) = %q, want %q", test.input, got, test.want)
		}
	}
}
