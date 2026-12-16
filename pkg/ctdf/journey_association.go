package ctdf

import "time"

// JourneyAssociation groups candidate schedules for one vehicle working.
// Next is true on the main journey; all rules use the main service date,
// even when looking up the previous journey from the associated train.
type JourneyAssociation struct {
	Next        bool
	Location    string `bson:",omitempty"`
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
	Origin             string              `groups:"basic,web-journey,web-journey-realtime" json:",omitempty"`
	Destination        string              `groups:"basic,web-journey,web-journey-realtime" json:",omitempty"`
	ScheduledDeparture *time.Time          `groups:"basic,web-journey,web-journey-realtime" json:",omitempty"`
	Live               *JourneyWorkingLive `groups:"basic,web-journey,web-journey-realtime" json:",omitempty"`
}

type JourneyWorkingLive struct {
	Status     string     `groups:"basic,web-journey,web-journey-realtime"` // cancelled, expected or departed
	Departure  *time.Time `groups:"basic,web-journey,web-journey-realtime" json:",omitempty"`
	ValidUntil time.Time  `groups:"basic,web-journey,web-journey-realtime"`
}

// RemovedJourneyWorking is an explicit live association withdrawal, not a
// train cancellation. Keep the pairing and location so only a matching
// timetable fallback is suppressed.
type RemovedJourneyWorking struct {
	Next        bool      `groups:"basic,web-journey,web-journey-realtime"`
	JourneyRef  string    `groups:"basic,web-journey,web-journey-realtime"`
	JourneyDate string    `groups:"basic,web-journey,web-journey-realtime"`
	Location    string    `groups:"basic,web-journey,web-journey-realtime"`
	ValidUntil  time.Time `groups:"basic,web-journey,web-journey-realtime"`
}
