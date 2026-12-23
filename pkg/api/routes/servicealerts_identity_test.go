package routes

import (
	"testing"

	"github.com/travigo/travigo/pkg/ctdf"
)

func TestAlertDedupPreservesTargets(t *testing.T) {
	a := &ctdf.ServiceAlert{Title: "Diversion", MatchedIdentifiers: []string{"a", "b"}}
	b := &ctdf.ServiceAlert{Title: "Diversion", MatchedIdentifiers: []string{"c"}}
	duplicate := &ctdf.ServiceAlert{Title: "Diversion", MatchedIdentifiers: []string{"b", "a"}}
	result := filterIdenticalServiceAlerts([]*ctdf.ServiceAlert{a, b, duplicate})
	if len(result) != 2 || result[1] != b {
		t.Fatalf("lost target or retained duplicate: %v", result)
	}
}
