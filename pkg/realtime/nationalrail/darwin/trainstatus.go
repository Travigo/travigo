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

func (t *TrainStatusTiming) GetTiming() (time.Time, error) {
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
		return time.Time{}, errors.New("Cannot find time")
	}

	statusTime, err := time.Parse("15:04", statusTimeString)
	return statusTime, err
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
	clock, err := time.Parse("15:04", raw)
	if err != nil {
		return journeyperformance.Observation{}, false
	}
	loc, err := time.LoadLocation("Europe/London")
	if err != nil {
		return journeyperformance.Observation{}, false
	}
	local := recorded.In(loc)
	at := time.Date(local.Year(), local.Month(), local.Day(), clock.Hour(), clock.Minute(), 0, 0, loc)
	if at.Sub(local) > 12*time.Hour {
		at = at.AddDate(0, 0, -1)
	} else if local.Sub(at) > 12*time.Hour {
		at = at.AddDate(0, 0, 1)
	}
	if actual {
		if at.After(recorded.Add(time.Minute)) {
			return journeyperformance.Observation{}, false
		}
		return journeyperformance.NewActualObservation(run, index, journeyperformance.EventArrival, at, "Darwin", dataset, "reported_actual", "", recorded, recorded)
	}
	return journeyperformance.NewArrivalEstimate(run, index, at, recorded, "Darwin", dataset, journeyperformance.EvidenceForecast)
}
