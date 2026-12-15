package rsps5045

import "testing"

func TestPublicWalkUpTicket(t *testing.T) {
	for _, tt := range []struct {
		code                     string
		class, kind, reservation byte
		want                     bool
	}{
		{"SDS", '2', 'S', 'N', true},
		{"CDR", '2', 'R', ' ', true},
		{"SOB", '2', 'R', 'N', true},
		{"NPA", '2', 'S', 'N', false},
		{"SDS", '2', 'S', 'B', false},
		{"SDS", '1', 'S', 'N', false},
		{"SDS", '2', 'N', 'N', false},
	} {
		if got := publicWalkUpTicket(tt.code, tt.class, tt.kind, tt.reservation); got != tt.want {
			t.Errorf("%+v: got %v", tt, got)
		}
	}
}

func TestPublicFlowFare(t *testing.T) {
	for _, tt := range []struct {
		status, flag, ticket string
		pence                int64
		want                 bool
	}{
		{"000", "0", "SDS", 2100, true},
		{"000", "1", "SDS", 2100, true},
		{"000", "2", "SDS", 2100, false},
		{"000", "3", "SDS", 2100, false},
		{"003", "0", "SDS", 2100, false},
		{"000", "0", "SDS", 10, false},
		{"000", "0", "NPA", 2100, false},
	} {
		if got := publicFlowFare(flowRecord{StatusCode: tt.status, DiscountFlag: tt.flag}, fareRow{TicketCode: tt.ticket, AmountPence: tt.pence}); got != tt.want {
			t.Errorf("%+v: got %v", tt, got)
		}
	}
}

func TestExcludedSnapshotRecords(t *testing.T) {
	for _, tt := range []struct {
		file, kind, raw string
		skip            bool
	}{
		{"TTY", "R", "RNPA", true},
		{"TTY", "R", "RSDS", false},
		{"FFL", "T", "IT0000001NPA", true},
		{"FFL", "T", "AT0000001SDS", false},
		{"FFL", "F", "IF0000001XXX", false},
		{"RLC", "", "YNG", false},
		{"RLC", "", "PRV", true},
		{"RCM", "", "YNGSDS", false},
		{"RCM", "", "YNGNPA", true},
		{"RCM", "", "PRVSDS", true},
	} {
		if got := excludedPublicFareSnapshotRow(tt.file, tt.kind, tt.raw); got != tt.skip {
			t.Errorf("%+v: got %v", tt, got)
		}
	}
}
