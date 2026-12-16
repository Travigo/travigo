package siri_lite

import (
	"strings"
	"testing"
)

func TestNormalizePreservesSIRIKeyMatching(t *testing.T) {
	for _, input := range []string{
		"", "ResponseTimestamp", "vehicle-monitoring", "Estimated_Timetable",
		"Vehicle Activity", "ÎLE-de_France", "\tVehicle\u00a0Activity",
	} {
		want := strings.ToLower(strings.NewReplacer("-", "", "_", "", " ", "").Replace(input))
		if got := normalize(input); got != want {
			t.Errorf("normalize(%q) = %q, want %q", input, got, want)
		}
	}
}
