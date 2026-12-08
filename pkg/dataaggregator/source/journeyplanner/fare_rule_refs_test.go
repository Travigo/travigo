package journeyplanner

import (
	"testing"

	"github.com/travigo/travigo/pkg/ctdf"
)

func TestFareRuleRouteMatchesAnyReference(t *testing.T) {
	rule := ctdf.FareLegRule{RouteRefs: []string{"line-a", "line-b"}}
	if !fareRuleRouteMatches(rule, "line-b", ctdf.Service{}, false) {
		t.Fatal("expected a match on the second route reference")
	}
	if fareRuleRouteMatches(rule, "line-c", ctdf.Service{}, false) {
		t.Fatal("did not expect a match on an unrelated route")
	}
}

func TestFareRuleRouteMatchesLocalIdentifier(t *testing.T) {
	rule := ctdf.FareLegRule{RouteRefs: []string{"feed:Line:16"}}
	if !fareRuleRouteMatches(rule, "other:Line:16", ctdf.Service{}, false) {
		t.Fatal("expected the route matcher to recognise the local line identifier")
	}
}

func TestFareRuleOperatorMatchesAnyReference(t *testing.T) {
	rule := ctdf.FareLegRule{OperatorRefs: []string{"gb-noc-AAA", "gb-noc-BBB"}}
	if !fareRuleOperatorMatches(rule, "gb-noc-BBB") {
		t.Fatal("expected a match on the second operator reference")
	}
	if fareRuleOperatorMatches(rule, "gb-noc-CCC") {
		t.Fatal("did not expect a match on an unrelated operator")
	}
	if fareRuleOperatorMatches(rule, "") {
		t.Fatal("a restricted rule must not match an unknown operator")
	}
}

func TestFareRuleOperatorWithoutRestrictionMatches(t *testing.T) {
	if !fareRuleOperatorMatches(ctdf.FareLegRule{}, "") {
		t.Fatal("an unrestricted rule should match an unknown operator")
	}
}

func TestFareRuleRiderMatchesAnyReference(t *testing.T) {
	catalogue := &fareCatalogue{riders: map[string]ctdf.FareRiderCategory{
		"adult": {FareRecord: ctdf.FareRecord{PrimaryIdentifier: "adult"}, Name: "Adult", UserType: "adult", IsDefault: true},
		"child": {FareRecord: ctdf.FareRecord{PrimaryIdentifier: "child"}, Name: "Child", UserType: "child"},
	}}
	rule := ctdf.FareLegRule{RiderRefs: []string{"adult", "child"}}
	if !fareRuleRiderMatches(catalogue, rule, map[string]bool{"child": true}, false, nil) {
		t.Fatal("expected a match on the selected child rider")
	}
	if fareRuleRiderMatches(catalogue, rule, map[string]bool{"student": true}, false, nil) {
		t.Fatal("did not expect a match on an unrelated rider")
	}
}

func TestFareRuleMediaMatchesAnyReference(t *testing.T) {
	rule := ctdf.FareLegRule{MediaRefs: []string{"paper", "app"}}
	if !fareRuleMediaMatches(rule, "app", map[string]bool{"app": true}) {
		t.Fatal("expected a match on the available app media")
	}
	if fareRuleMediaMatches(rule, "app", map[string]bool{"contactless": true}) {
		t.Fatal("did not expect a match when none of the rule media are available")
	}
	if !fareRuleMediaMatches(rule, "", nil) {
		t.Fatal("an unrequested media should not filter the rule")
	}
}

func TestPreferredFareRuleRefPrefersSelectedReference(t *testing.T) {
	refs := []string{"paper", "app"}
	if got := preferredFareRuleRef(refs, "", map[string]bool{"app": true}); got != "app" {
		t.Fatalf("preferred reference = %q, want app", got)
	}
	if got := preferredFareRuleRef(nil, "single", nil); got != "single" {
		t.Fatalf("fallback reference = %q, want single", got)
	}
}
