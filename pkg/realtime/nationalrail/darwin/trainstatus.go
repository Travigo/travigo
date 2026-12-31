package darwin

import (
	"errors"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/realtime/journeyperformance"
)

type TrainStatus struct {
	RID string `xml:"rid,attr"`
	UID string `xml:"uid,attr"`
	SSD string `xml:"ssd,attr"`

	LateReason string

	Locations []TrainStatusLocation `xml:"Location"`
}

type TrainStatusLocation struct {
	TPL string `xml:"tpl,attr"`
	WTD string `xml:"wtd,attr"`
	PTD string `xml:"ptd,attr"`

	Departure *TrainStatusTiming   `xml:"dep"`
	Arrival   *TrainStatusTiming   `xml:"arr"`
	Pass      *TrainStatusTiming   `xml:"pass"`
	Platform  *TrainStatusPlatform `xml:"plat"`
}

type TrainStatusTiming struct {
	AT        string `xml:"at,attr"`
	ATMIN     string `xml:"atmin,attr"`
	ATRemoved bool   `xml:"atRemoved,attr"`

	ET    string `xml:"et,attr"`
	ETMIN string `xml:"etmin,attr"`

	SRC     string `xml:"src,attr"`
	SRCINST string `xml:"srcInst,attr"`

	Delayed string `xml:"delayed,attr"`
}

func (t *TrainStatusTiming) GetTiming() (ctdf.ServiceTime, error) {
	var statusTimeString string

	if t.ET != "" {
		statusTimeString = t.ET
	}
	if t.ETMIN != "" {
		statusTimeString = t.ETMIN
	}

	if !t.ATRemoved && t.AT != "" {
		statusTimeString = t.AT
	}
	if !t.ATRemoved && t.ATMIN != "" {
		statusTimeString = t.ATMIN
	}

	if statusTimeString == "" {
		return ctdf.ServiceTime{}, errors.New("missing Darwin time")
	}

	return ctdf.ParseClock("15:04", statusTimeString)
}

type TrainStatusPlatform struct {
	// TODO: Decode Darwin platform suppression attributes correctly and honour Location>suppr.
	PLATSRC    string `xml:"platsrc"`
	PLATSUP    string `xml:"platsup"`
	CISPLATSUP string `xml:"cisPlatsup"`
	CONF       string `xml:"conf"`

	Name string `xml:",chardata"`
}

// Darwin supplies local clock readings. Resolve around the feed timestamp,
// including arrivals after midnight on the previous service date.
func darwinArrival(run *ctdf.RealtimeJourney, index int, timing *TrainStatusTiming, recorded time.Time, dataset string) (journeyperformance.Observation, bool) {
	actual := !timing.ATRemoved && timing.AT != ""
	if !actual && (timing.ET == "" || timing.ATMIN != "") {
		return journeyperformance.Observation{}, false
	}
	if !actual && index != run.Journey.LegCount() {
		return journeyperformance.Observation{}, false
	}
	raw := timing.AT
	if !actual {
		raw = timing.ET
	}
	clock, err := ctdf.ParseClock("15:04", raw)
	if err != nil || darwinFeedLocation == nil || recorded.IsZero() {
		return journeyperformance.Observation{}, false
	}
	at := clock.Nearest(recorded.In(darwinFeedLocation))
	if actual {
		if at.After(recorded.Add(time.Minute)) {
			return journeyperformance.Observation{}, false
		}
		return journeyperformance.NewActualObservation(run, index, journeyperformance.EventArrival, at, "Darwin", dataset, "reported_actual", "", recorded, recorded)
	}
	return journeyperformance.NewArrivalEstimate(run, index, at, recorded, "Darwin", dataset, journeyperformance.EvidenceForecast)
}

// Actuals are closest to the report. Estimates are closest to the dated
// timetable call, which may be on the next day of an overnight run.
func (t *TrainStatusTiming) instant(run *ctdf.RealtimeJourney, index int, side ctdf.BoardType, recorded time.Time) (time.Time, error) {
	clock, err := t.GetTiming()
	if err != nil {
		return time.Time{}, err
	}
	if darwinFeedLocation == nil {
		return time.Time{}, errors.New("missing Darwin timezone")
	}
	reference := recorded.In(darwinFeedLocation)
	actual := !t.ATRemoved && (t.AT != "" || t.ATMIN != "")
	if !actual || recorded.IsZero() {
		if side.IsArrival() {
			index--
		}
		day := run.JourneyRunDate.Midnight(darwinFeedLocation)
		if scheduled := ctdf.ScheduledTimeOnServiceDate(run.Journey, index, day, side); !scheduled.IsZero() {
			reference = scheduled
		}
	}
	return clock.Nearest(reference), nil
}
