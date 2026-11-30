package gtfs

import (
	"strings"
	"testing"

	"github.com/travigo/travigo/pkg/ctdf"
)

func TestTripCSVReadsDfTJourneyCodeExtensions(t *testing.T) {
	decoder, err := newGTFSCSVDecoder[Trip](strings.NewReader("route_id,service_id,trip_id,direction_id,vehicle_journey_code,ticket_machine_journey_code\nr,s,t,0,VJ123,00042:1\n"))
	if err != nil {
		t.Fatal(err)
	}
	trip, err := decoder.Read()
	if err != nil {
		t.Fatal(err)
	}
	if trip.DirectionID != "0" || trip.VehicleJourneyCode != "VJ123" || trip.TicketMachineJourneyCode != "00042:1" {
		t.Fatalf("read direction=%q vehicle=%q ticket-machine=%q", trip.DirectionID, trip.VehicleJourneyCode, trip.TicketMachineJourneyCode)
	}
}

func TestFrequencyJourneyCloneRetainsInternalRealtimeIdentifiers(t *testing.T) {
	journey := &ctdf.Journey{RealtimeIdentifiers: map[string]string{"TicketMachineJourneyCodeNormalized": "000421"}}
	clone := cloneJourneyWithTimeShift(journey, 0)
	if clone.RealtimeIdentifiers["TicketMachineJourneyCodeNormalized"] != "000421" {
		t.Fatalf("frequency clone lost normalized ticket-machine code: %#v", clone.RealtimeIdentifiers)
	}
	clone.RealtimeIdentifiers["TicketMachineJourneyCodeNormalized"] = "changed"
	if journey.RealtimeIdentifiers["TicketMachineJourneyCodeNormalized"] != "000421" {
		t.Fatal("frequency clone shares mutable realtime identifier map")
	}
}
