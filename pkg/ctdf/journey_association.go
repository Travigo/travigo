package ctdf

import "time"

// JourneyAssociation groups candidate schedules for one vehicle working.
// Next is true on the main journey; all rules use the main service date,
// even when looking up the previous journey from the associated train.
type JourneyAssociation struct {
	Next        bool
	JourneyRefs []string
	Rules       []JourneyAssociationRule
}

type JourneyAssociationRule struct {
	Availability *Availability
	Priority     int  // cancellation > short-term change > permanent
	Continuation bool // false suppresses a lower-priority continuation
	DayOffset    int  // associated service day relative to the main one
}

func (a JourneyAssociation) effectiveOffset(mainDate time.Time) (int, bool) {
	var best JourneyAssociationRule
	for _, rule := range a.Rules {
		if rule.Priority < best.Priority || rule.Availability == nil || !rule.Availability.MatchDate(mainDate) {
			continue
		}
		if rule.Priority > best.Priority {
			best = rule
		} else if !rule.Continuation || rule.DayOffset != best.DayOffset {
			// Equally strong, contradictory rules cannot identify a working.
			best.Continuation = false
		}
	}
	return best.DayOffset, best.Continuation
}

// RelatedServiceDates finds possible dates on the opposite side. There can
// be more than one when an overnight association changes on adjacent days.
func (a JourneyAssociation) RelatedServiceDates(serviceDate time.Time) []time.Time {
	if a.Next {
		if offset, ok := a.effectiveOffset(serviceDate); ok {
			return []time.Time{serviceDate.AddDate(0, 0, offset)}
		}
		return nil
	}
	var dates []time.Time
	for offset := -1; offset <= 1; offset++ {
		main := serviceDate.AddDate(0, 0, -offset)
		if effective, ok := a.effectiveOffset(main); ok && effective == offset {
			dates = append(dates, main)
		}
	}
	return dates
}

// JourneyWorkingSummary is a small on-demand journey detail. The reference
// and service date are carried separately by the existing dated link fields.
type JourneyWorkingSummary struct {
	Origin             string              `groups:"web-journey" json:",omitempty"`
	Destination        string              `groups:"web-journey" json:",omitempty"`
	ScheduledDeparture *time.Time          `groups:"web-journey" json:",omitempty"`
	Live               *JourneyWorkingLive `groups:"web-journey" json:",omitempty"`
}

type JourneyWorkingLive struct {
	Status     string     `groups:"web-journey"` // cancelled, expected or departed
	Departure  *time.Time `groups:"web-journey" json:",omitempty"`
	ValidUntil time.Time  `groups:"web-journey"`
}
