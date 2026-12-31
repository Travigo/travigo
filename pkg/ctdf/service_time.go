package ctdf

import (
	"fmt"
	"iter"
	"strings"
	"time"
)

// ServiceTime is a timetable offset, including hours beyond 24. Its zero
// value is missing. NewServiceTime(0) is a valid midnight.
type ServiceTime struct {
	offset time.Duration
	valid  bool
}

func NewServiceTime(offset time.Duration) ServiceTime {
	return ServiceTime{offset: offset, valid: true}
}

// ServiceTimeAt accepts service hours beyond 23, e.g. 25:30 is on day two.
func ServiceTimeAt(hour, minute, second int) ServiceTime {
	return NewServiceTime(time.Duration(hour)*time.Hour + time.Duration(minute)*time.Minute + time.Duration(second)*time.Second)
}

// ParseClock reads a provider's local clock with no date or zone.
func ParseClock(layout, value string) (ServiceTime, error) {
	t, err := time.Parse(layout, value)
	if err != nil {
		return ServiceTime{}, err
	}
	return ServiceTimeAt(t.Clock()).Add(time.Duration(t.Nanosecond())), nil
}

func (t ServiceTime) IsZero() bool          { return !t.valid }
func (t ServiceTime) Offset() time.Duration { return t.offset }
func (t ServiceTime) Hour() int             { return int(t.offset / time.Hour % 24) }
func (t ServiceTime) Minute() int           { return int(t.offset / time.Minute % 60) }
func (t ServiceTime) Second() int           { return int(t.offset / time.Second % 60) }

func (t ServiceTime) Equal(other ServiceTime) bool { return t == other }
func (t ServiceTime) Before(other ServiceTime) bool {
	return t.valid && other.valid && t.offset < other.offset
}
func (t ServiceTime) After(other ServiceTime) bool        { return other.Before(t) }
func (t ServiceTime) Sub(other ServiceTime) time.Duration { return t.offset - other.offset }

func (t ServiceTime) Add(delta time.Duration) ServiceTime {
	if t.valid {
		t.offset += delta
	}
	return t
}

func (t ServiceTime) String() string {
	if !t.valid {
		return ""
	}
	clock := fmt.Sprintf("%02d:%02d:%02d", t.offset/time.Hour, t.Minute(), t.Second())
	if fraction := t.offset % time.Second; fraction != 0 {
		clock += strings.TrimRight(fmt.Sprintf(".%09d", fraction), "0")
	}
	return clock
}

// ServiceDate is the calendar label of the run in the timetable's timezone.
// It has no UTC offset. DateOf preserves the input's calendar fields.
type ServiceDate struct {
	year  int
	month time.Month
	day   int
}

func DateOf(t time.Time) ServiceDate {
	if t.IsZero() {
		return ServiceDate{}
	}
	year, month, day := t.Date()
	return ServiceDate{year, month, day}
}

func ParseServiceDate(value string) (ServiceDate, error) {
	t, err := time.Parse(time.DateOnly, value)
	return DateOf(t), err
}

func (d ServiceDate) IsZero() bool { return d == ServiceDate{} }

func (d ServiceDate) Before(other ServiceDate) bool {
	if d.year != other.year {
		return d.year < other.year
	}
	if d.month != other.month {
		return d.month < other.month
	}
	return d.day < other.day
}

func (d ServiceDate) String() string {
	if d.IsZero() {
		return ""
	}
	return fmt.Sprintf("%04d-%02d-%02d", d.year, d.month, d.day)
}

// AddDays moves between calendar labels, even when local midnight is skipped.
func (d ServiceDate) AddDays(days int) ServiceDate {
	if days == 0 || d.IsZero() {
		return d
	}
	return DateOf(time.Date(d.year, d.month, d.day+days, 0, 0, 0, 0, time.UTC))
}

// Midnight returns the start of the local date. A clock change at midnight
// can make time.Date return the previous evening instead.
func (d ServiceDate) Midnight(loc *time.Location) time.Time {
	if d.IsZero() {
		return time.Time{}
	}
	start := time.Date(d.year, d.month, d.day, 0, 0, 0, 0, loc)
	if DateOf(start) == d {
		return start
	}
	_, next := start.ZoneBounds()
	if DateOf(next) == d {
		return next
	}
	return time.Time{} // The entire civil date was skipped.
}

type ClockConvention uint8

const (
	LocalClock ClockConvention = iota // CIF, Darwin, TransXChange and NeTEx
	GTFSClock                         // elapsed time since local noon minus 12 hours
)

func (j *Journey) ClockConvention() ClockConvention {
	if j != nil && j.DataSource != nil && j.DataSource.OriginalFormat == "gtfs-schedule" {
		return GTFSClock
	}
	return LocalClock
}

// Resolve applies the clock convention only after both the service date and
// operating timezone are known. Local clocks roll by calendar days across DST.
func (d ServiceDate) Resolve(t ServiceTime, loc *time.Location, convention ClockConvention) time.Time {
	if d.IsZero() || t.IsZero() || loc == nil {
		return time.Time{}
	}
	if convention == GTFSClock {
		return time.Date(d.year, d.month, d.day, 12, 0, 0, 0, loc).Add(t.offset - 12*time.Hour)
	}
	return time.Date(d.year, d.month, d.day, int(t.offset/time.Hour), t.Minute(), t.Second(), int(t.offset%time.Second), loc)
}

// ScheduleLocation keeps the selected service date even when the stop and
// journey are in different zones. Most callers already have the right zone.
func (j *Journey) ScheduleLocation(fallback *time.Location) *time.Location {
	if j != nil && j.DepartureTimezone != "" && j.DepartureTimezone != fallback.String() {
		if loc, err := time.LoadLocation(j.DepartureTimezone); err == nil {
			return loc
		}
	}
	return fallback
}

// AfterRollover unwraps a local clock after a previous visit. Count days on
// the timetable before resolving either clock, since a day can be 23 or 25h.
func (t ServiceTime) AfterRollover(previous ServiceTime) ServiceTime {
	if !t.Before(previous) {
		return t
	}
	const day = 24 * time.Hour
	return t.Add((1 + (previous.offset-t.offset-1)/day) * day)
}

// Nearest resolves a date-less local prediction around a dated call. At
// midnight a late departure can belong to the next civil day.
func (t ServiceTime) Nearest(reference time.Time) time.Time {
	if reference.IsZero() || t.IsZero() {
		return time.Time{}
	}
	day := DateOf(reference)
	_, refOffset := reference.Zone()
	var closest time.Time
	for _, days := range []int{0, -1, 1} {
		at := day.AddDays(days).Resolve(t, reference.Location(), LocalClock)
		// A repeated hour can be on either side of midnight. Check the
		// reference offset only if it produces the same local clock.
		if _, offset := at.Zone(); offset != refOffset {
			other := at.Add(time.Duration(offset-refOffset) * time.Second)
			if _, actual := other.Zone(); actual == refOffset && other.Sub(reference).Abs() < at.Sub(reference).Abs() {
				at = other
			}
		}
		if closest.IsZero() || at.Sub(reference).Abs() < closest.Sub(reference).Abs() {
			closest = at
		}
	}
	return closest
}

// ScheduledDepartureOnServiceDate resolves the journey's origin departure.
func ScheduledDepartureOnServiceDate(j *Journey, serviceDate time.Time) time.Time {
	return DateOf(serviceDate).Resolve(j.DepartureTime, j.ScheduleLocation(serviceDate.Location()), j.ClockConvention())
}

// VisitScheduledLegs keeps calls and dated times aligned even across gaps.
func VisitScheduledLegs(journey *Journey, serviceDate time.Time, visit func(*JourneyCall, *JourneyCall, time.Time, time.Time) bool) {
	day := DateOf(serviceDate)
	loc := journey.ScheduleLocation(serviceDate.Location())
	convention := journey.ClockConvention()
	var previous ServiceTime
	resolve := func(clock ServiceTime) time.Time {
		if clock.IsZero() {
			return time.Time{}
		}
		previous = clock.AfterRollover(previous)
		return day.Resolve(previous, loc, convention)
	}
	for origin, destination := range journey.LegCalls() {
		if origin.Start {
			resolve(origin.Arrival)
		}
		departure := resolve(origin.Departure)
		arrival := resolve(destination.Arrival)
		if !visit(origin, destination, departure, arrival) {
			return
		}
	}
}

// ScheduledTimeOnServiceDate resolves path times that are stored as
// clock times and may wrap at midnight even when the feed did not encode the
// following day as an hour value above 24. Keep the path's clock sequence
// monotonic so an after-midnight call belongs to the date the train started.
func ScheduledTimeOnServiceDate(journey *Journey, pathIndex int, serviceDate time.Time, boardType BoardType) time.Time {
	if journey == nil || pathIndex < 0 {
		return time.Time{}
	}
	index := 0
	for departure, arrival := range ScheduledLegTimesOnServiceDate(journey, serviceDate) {
		if index == pathIndex {
			if boardType.IsArrival() {
				return arrival
			}
			return departure
		}
		index++
	}
	return time.Time{}
}

// ScheduledLegTimesOnServiceDate yields departure and arrival times in leg
// order, preserving day rollovers across the whole journey.
func ScheduledLegTimesOnServiceDate(journey *Journey, serviceDate time.Time) iter.Seq2[time.Time, time.Time] {
	return func(yield func(time.Time, time.Time) bool) {
		VisitScheduledLegs(journey, serviceDate, func(_, _ *JourneyCall, departure, arrival time.Time) bool {
			return yield(departure, arrival)
		})
	}
}
