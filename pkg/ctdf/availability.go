package ctdf

import (
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

type Availability struct {
	Match          []AvailabilityRule `groups:"basic,departureboard-cache"` // Must match at least one
	MatchSecondary []AvailabilityRule `groups:"basic,departureboard-cache"` // Must match at least one if exists
	Condition      []AvailabilityRule `groups:"basic,departureboard-cache"` // Must match all
	Exclude        []AvailabilityRule `groups:"basic,departureboard-cache"` // Must not match one
}

func (availability *Availability) MatchDate(dateTime time.Time) bool {
	matchHit := false
	matchSecondaryHit := false
	conditionHit := true
	excludeHit := false

	// Parse all the Match - if any are true then mark the matchHit as true
	for _, rule := range availability.Match {
		if checkRule(&rule, dateTime) {
			matchHit = true
		}
	}
	// Parse all the MatchSecondary - if any are true then mark the matchSecondaryHit as true
	for _, rule := range availability.MatchSecondary {
		if checkRule(&rule, dateTime) {
			matchSecondaryHit = true
		}
	}
	// Parse all the Condition - if any are false then mark the conditionHit as false
	for _, rule := range availability.Condition {
		if !checkRule(&rule, dateTime) {
			conditionHit = false
		}
	}
	// Parse all the Exclude - if any are true then mark the excludeHit as true
	for _, rule := range availability.Exclude {
		if checkRule(&rule, dateTime) {
			excludeHit = true
		}
	}

	// If theres nothing in MatchSecondary then just set it as true
	if len(availability.MatchSecondary) == 0 {
		matchSecondaryHit = true
	}

	return matchHit && matchSecondaryHit && conditionHit && !excludeHit
}

type AvailabilityRule struct {
	Type        AvailabilityRecordType `groups:"basic,departureboard-cache"`
	Value       string                 `groups:"basic,departureboard-cache"`
	Description string                 `groups:"basic,departureboard-cache"`
}

type AvailabilityRecordType string

const (
	AvailabilityDayOfWeek AvailabilityRecordType = "DayOfWeek"
	AvailabilityDate      AvailabilityRecordType = "Date"
	AvailabilityDateRange AvailabilityRecordType = "DateRange"
	AvailabilityMatchAll  AvailabilityRecordType = "MatchAll"
)

const YearMonthDayFormat = "2006-01-02"

var daysOfWeek = []string{"Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"}

// parsedDateCache memoises YearMonthDayFormat parses. checkRule is called once
// per rule per journey during departure board generation (hundreds of thousands
// of times, concurrently), and rule values repeat heavily, so caching the parse
// avoids re-parsing the same date strings over and over.
var parsedDateCache sync.Map // string -> ServiceDate

func parseYearMonthDay(value string) ServiceDate {
	if cached, ok := parsedDateCache.Load(value); ok {
		return cached.(ServiceDate)
	}

	parsed, _ := ParseServiceDate(value)
	parsedDateCache.Store(value, parsed)
	return parsed
}

func checkRule(rule *AvailabilityRule, dateTime time.Time) bool {
	switch rule.Type {
	case AvailabilityDayOfWeek:
		return rule.Value == daysOfWeek[dateTime.Weekday()]
	case AvailabilityDate:
		return DateOf(dateTime) == parseYearMonthDay(rule.Value)
	case AvailabilityDateRange:
		start, end, ok := strings.Cut(rule.Value, ":")
		day := DateOf(dateTime)
		return ok && (start == "" || !day.Before(parseYearMonthDay(start))) &&
			(end == "" || !parseYearMonthDay(end).Before(day))
	case AvailabilityMatchAll:
		return true
	case "":
		// Some imported records contain a zero-value placeholder rule. It has
		// never matched a date, so preserve that behaviour without flooding the
		// logs during full journey scans.
		return false
	default:
		log.Error().Msgf("Cannot parse rule type %s", rule.Type)
		return false
	}
}
