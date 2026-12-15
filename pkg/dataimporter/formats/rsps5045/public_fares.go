package rsps5045

import (
	"strings"
	"time"
)

// A deliberately small allowlist of Standard walk-up National Rail products.
// See nationalrail.co.uk/ticket-types/tickets/<code>/ for the product terms.
// Provider-specific walk-up products can be added after verifying their terms.
func publicWalkUpTicketCode(code string) bool {
	switch code {
	case "SOS", "SOR", "SDS", "SDR", // Anytime
		"SVS", "SVR", "CDS", "CDR", // Off-Peak
		"SSS", "SSR", "SOG", "SOL", "SOA", "SOB": // Super Off-Peak
		return true
	default:
		return false
	}
}

func publicWalkUpTicket(code string, class, kind, reservation byte) bool {
	return publicWalkUpTicketCode(code) && class == '2' && (kind == 'S' || kind == 'R') &&
		(reservation == 'N' || reservation == ' ')
}

func publicRailcardCode(code string) bool {
	switch code {
	case "YNG", "TST", "TSU", "SRN", "FAM", "DIS", "2TR", "VET", "NEW", "NGC":
		return true
	default:
		return false
	}
}

func publicFlowFare(flow flowRecord, fare fareRow) bool {
	// RSPS5045 NS_DISC_IND 2 and 3 denote private settlement.
	// The adjacent publication flag is obsolete and must not be used.
	switch strings.TrimSpace(flow.DiscountFlag) {
	case "", "0", "1":
	default:
		return false
	}
	// Drop nominal/sentinel rail prices. This is not a general fare minimum
	// and must not be applied to GTFS, NeTEx or public PAYG fare products.
	return flow.StatusCode == "000" && publicWalkUpTicketCode(fare.TicketCode) && fare.AmountPence > 10
}

// Skip unsupported codes in the raw replay snapshot too. Only use fields
// that are part of the record identity, so a later delta cannot make an
// omitted row eligible by changing a separate field. Expanding the
// allowlist requires a fresh full baseline before applying changes.
func excludedPublicFareSnapshotRow(file, recordType string, raw string) bool {
	field := func(start, end int) string { return strings.TrimSpace(raw[start:end]) }
	switch file {
	case "TTY":
		return len(raw) >= 4 && !publicWalkUpTicketCode(field(1, 4))
	case "FFL":
		return recordType == "T" && len(raw) >= 12 && !publicWalkUpTicketCode(field(9, 12))
	case "RLC":
		return len(raw) >= 3 && !publicRailcardCode(field(0, 3))
	case "RCM":
		return len(raw) >= 6 && (!publicRailcardCode(field(0, 3)) || !publicWalkUpTicketCode(field(3, 6)))
	}
	return false
}

// TAP entries can be historical. Do not drop a walk-up flow for a condition
// that cannot apply during its effective period.
func requiresAdvancePurchase(records []advancePurchaseRecord, restriction string, from, to time.Time) bool {
	for _, record := range records {
		condition := record.Condition
		if (!from.IsZero() && !condition.ValidTo.IsZero() && condition.ValidTo.Before(from)) ||
			(!to.IsZero() && !condition.ValidFrom.IsZero() && condition.ValidFrom.After(to)) {
			continue
		}
		if rspsRestrictionFlagApplies(condition.RestrictionFlag, condition.RestrictionCode, restriction) {
			return true
		}
	}
	return false
}
