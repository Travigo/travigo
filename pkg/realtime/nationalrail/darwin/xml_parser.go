package darwin

import (
	"encoding/xml"
	"io"
	"time"

	"github.com/rs/zerolog/log"
	"golang.org/x/net/html/charset"
)

func ParseXMLFile(reader io.Reader) (PushPortData, error) {
	pushPortData := PushPortData{}

	d := xml.NewDecoder(reader)
	d.CharsetReader = charset.NewReaderLabel
	for {
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return PushPortData{}, err
		}

		switch ty := tok.(type) {
		case xml.StartElement:
			switch ty.Name.Local {
			case "Pport":
				for _, attribute := range ty.Attr {
					if attribute.Name.Local != "ts" {
						continue
					}
					pushPortData.GeneratedAt = parsePushPortTimestamp(attribute.Value)
				}
			case "TS":
				var trainStatus TrainStatus

				if err = d.DecodeElement(&trainStatus, &ty); err != nil {
					log.Fatal().Msgf("Error decoding item: %s", err)
				} else {
					pushPortData.TrainStatuses = append(pushPortData.TrainStatuses, trainStatus)
				}
			case "schedule":
				var schedule Schedule

				if err = d.DecodeElement(&schedule, &ty); err != nil {
					log.Fatal().Msgf("Error decoding item: %s", err)
				} else {
					pushPortData.Schedules = append(pushPortData.Schedules, schedule)
				}
			case "association", "Association":
				var record association
				if err := d.DecodeElement(&record, &ty); err != nil {
					return PushPortData{}, err
				}
				pushPortData.Associations = append(pushPortData.Associations, record)
			case "formationLoading":
				var formationLoading FormationLoading

				if err = d.DecodeElement(&formationLoading, &ty); err != nil {
					log.Fatal().Msgf("Error decoding item: %s", err)
				} else {
					pushPortData.FormationLoadings = append(pushPortData.FormationLoadings, formationLoading)
				}
			case "OW":
				var stationMessage StationMessage

				if err = d.DecodeElement(&stationMessage, &ty); err != nil {
					log.Fatal().Msgf("Error decoding item: %s", err)
				} else {
					pushPortData.StationMessages = append(pushPortData.StationMessages, stationMessage)
				}
			case "trainAlert":
				var trainAlert TrainAlert

				if err = d.DecodeElement(&trainAlert, &ty); err != nil {
					log.Fatal().Msgf("Error decoding item: %s", err)
				} else {
					pushPortData.TrainAlerts = append(pushPortData.TrainAlerts, trainAlert)
				}
			case "scheduleFormations":
				var scheduleFormation ScheduleFormations

				if err = d.DecodeElement(&scheduleFormation, &ty); err != nil {
					log.Fatal().Msgf("Error decoding item: %s", err)
				} else {
					pushPortData.ScheduleFormations = append(pushPortData.ScheduleFormations, scheduleFormation)
				}
			}
		}
	}

	return pushPortData, nil
}

// Untagged Darwin feed timestamps are local UK time (RDG P75301004
// §5.1.1). Honor a numeric offset when a feed provides one.
var darwinFeedLocation, _ = time.LoadLocation("Europe/London")

func parsePushPortTimestamp(value string) time.Time {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.9999999Z0700"} {
		if date, err := time.Parse(layout, value); err == nil {
			return date
		}
	}
	if darwinFeedLocation != nil {
		if date, err := time.ParseInLocation("2006-01-02T15:04:05", value, darwinFeedLocation); err == nil {
			return date
		}
	}
	return time.Time{}
}
