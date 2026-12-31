package gtfs

import (
	"errors"
	"testing"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
)

func TestAppendServiceRouteKeepsDistinctNamedEndpoints(t *testing.T) {
	service := &ctdf.Service{}
	seen := map[routeEndpointPair]struct{}{}

	appendServiceRoute(service, seen, "Bournemouth", "Wimborne")
	appendServiceRoute(service, seen, "Bournemouth", "Wimborne")
	appendServiceRoute(service, seen, "Wimborne", "Bournemouth")
	appendServiceRoute(service, seen, "", "Bournemouth")

	if len(service.Routes) != 2 {
		t.Fatalf("routes = %+v, want two distinct directional endpoint pairs", service.Routes)
	}
	if service.Routes[0].Origin != "Bournemouth" || service.Routes[0].Destination != "Wimborne" {
		t.Fatalf("first route = %+v", service.Routes[0])
	}
	if service.Routes[1].Origin != "Wimborne" || service.Routes[1].Destination != "Bournemouth" {
		t.Fatalf("second route = %+v", service.Routes[1])
	}
}

func TestJourneyScheduleRequiresEitherCalendar(t *testing.T) {
	var g Schedule
	_, err := g.Import(datasets.DataSet{SupportedObjects: datasets.SupportedObjects{Journeys: true}}, nil)
	if !errors.Is(err, ErrInvalidSchedule) {
		t.Fatalf("missing calendars: %v", err)
	}
	for _, name := range []string{"calendar.txt", "calendar_dates.txt"} {
		g.fileMap = map[string]string{name: "file"}
		if !g.hasCalendar() {
			t.Errorf("%s alone should be valid", name)
		}
	}
}

func TestIgnoreGTFSRouteScopedAgencyAndRoute(t *testing.T) {
	ignore := datasets.IgnoreObjectServiceJourney{
		ByOperator:    []string{"legacy-operator"},
		ByAgencyName:  []string{"Nysse/VR"},
		ByAgencyRoute: map[string]map[string]string{"Shared Operator": {"21901": "14"}},
	}
	for _, tt := range []struct {
		operator, agency, route, name string
		want                          bool
	}{
		{"legacy-operator", "Different", "1", "1", true},
		{"new-national-id", "Nysse/VR", "99", "1", true},
		{"shared", "Shared Operator", "21901", "14", true},
		{"shared", "Shared Operator", "21902", "14", false},
		{"shared", "Shared Operator", "21901", "15", false},
		{"other", "Other Operator", "21901", "14", false},
		{"shared", "Shared Operator", "outside-city", "Airport", false},
	} {
		if got := ignoreGTFSRoute(ignore, tt.operator, tt.agency, tt.route, tt.name); got != tt.want {
			t.Errorf("ignore %+v = %v, want %v", tt, got, tt.want)
		}
	}
}
