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
