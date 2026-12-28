package gtfs

import (
	"testing"

	"github.com/travigo/travigo/pkg/ctdf"
)

func TestConvertTransportTypeTrolleybus(t *testing.T) {
	for _, code := range []int{11, 800} {
		if got := convertTransportType(code); got != ctdf.TransportTypeBus {
			t.Errorf("convertTransportType(%d) = %q, want bus", code, got)
		}
	}
}

func TestConvertTransportTypeExtendedWaterTransport(t *testing.T) {
	tests := []struct {
		routeType int
		want      ctdf.TransportType
	}{
		{routeType: 4, want: ctdf.TransportTypeFerry},
		{routeType: 1000, want: ctdf.TransportTypeFerry},
		{routeType: 1004, want: ctdf.TransportTypeFerry},
		{routeType: 1008, want: ctdf.TransportTypeFerry},
		{routeType: 1013, want: ctdf.TransportTypeFerry},
		{routeType: 1014, want: ctdf.TransportTypeFerry},
		{routeType: 1021, want: ctdf.TransportTypeFerry},
		{routeType: 1200, want: ctdf.TransportTypeFerry},
		{routeType: 1022, want: ctdf.TransportTypeUnknown},
	}

	for _, test := range tests {
		if got := convertTransportType(test.routeType); got != test.want {
			t.Errorf("convertTransportType(%d) = %q, want %q", test.routeType, got, test.want)
		}
	}
}
