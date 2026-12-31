package journeyplanner

import (
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
)

func TestMonitorRejectsRestrictedCalls(t *testing.T) {
	day := time.Now().UTC().Format(time.DateOnly)
	at := ctdf.ServiceTimeAt(12, 0, 0)
	j := &ctdf.Journey{DepartureTimezone: "UTC", DepartureTime: at, Calls: []ctdf.JourneyCall{
		{StopRef: "A", Departure: at}, {StopRef: "B", Arrival: at.Add(5 * time.Minute), Departure: at.Add(6 * time.Minute), Activity: []ctdf.JourneyPathItemActivity{"Setdown"}},
		{StopRef: "C", Arrival: at.Add(10 * time.Minute), Departure: at.Add(11 * time.Minute), Activity: []ctdf.JourneyPathItemActivity{"Pickup"}}, {StopRef: "D", Arrival: at.Add(20 * time.Minute)}}}
	for _, leg := range []ctdf.MonitorLeg{{Board: 1, Alight: 3, Origin: "B", Destination: "D", ServiceDate: day}, {Board: 0, Alight: 2, Origin: "A", Destination: "C", ServiceDate: day}} {
		_, err := monitorLeg(j, leg, false)
		if err != ErrInvalidTrip {
			t.Fatalf("accepted %s-%s: %v", leg.Origin, leg.Destination, err)
		}
	}
}

func TestMonitorLegOnDateWithSkippedMidnight(t *testing.T) {
	const date = "2026-09-06"
	j := &ctdf.Journey{
		DepartureTimezone: "America/Santiago",
		Availability:      &ctdf.Availability{Match: []ctdf.AvailabilityRule{{Type: ctdf.AvailabilityDate, Value: date}}},
		Calls:             []ctdf.JourneyCall{{StopRef: "A", Departure: ctdf.ServiceTimeAt(9, 0, 0)}, {StopRef: "B", Arrival: ctdf.ServiceTimeAt(9, 30, 0)}},
	}
	status, err := monitorLeg(j, ctdf.MonitorLeg{Alight: 1, Origin: "A", Destination: "B", ServiceDate: date}, false)
	if err != nil || !status.ScheduledDeparture.Equal(time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)) {
		t.Fatalf("departure %v, error %v", status.ScheduledDeparture, err)
	}
}
