package ctdf

import "strings"

// NormalizeTicketMachineJourneyCode applies the punctuation normalization
// used by DfT when joining SIRI dated journey references to timetable data.
// Digits and leading zeroes are intentionally preserved.
func NormalizeTicketMachineJourneyCode(value string) string {
	return strings.ReplaceAll(strings.TrimSpace(value), ":", "")
}
