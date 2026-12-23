package siri_sx

import (
	"crypto/sha256"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/adjust/rmq/v5"
	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"github.com/travigo/travigo/pkg/realtime/vehicletracker"
	"golang.org/x/net/html/charset"
)

type SiriSX struct {
	reader io.Reader
	queue  rmq.Queue
}

func (s *SiriSX) SetupRealtimeQueue(queue rmq.Queue) {
	s.queue = queue
}

func (s *SiriSX) ParseFile(reader io.Reader) error {
	s.reader = reader

	return nil
}

func (s *SiriSX) Import(dataset datasets.DataSet, datasource *ctdf.DataSourceReference) (datasets.DataImportReport, error) {
	if !dataset.SupportedObjects.ServiceAlerts {
		return datasets.DataImportReport{}, errors.New("This format requires servicealerts to be enabled")
	}

	var retrievedRecords int64
	var submittedRecords int64
	var invalid error
	var sawRoot bool

	d := xml.NewDecoder(s.reader)
	d.CharsetReader = charset.NewReaderLabel
	for {
		tok, err := d.Token()
		if err == io.EOF {
			// EOF means we're done.
			break
		} else if err != nil {
			return datasets.DataImportReport{}, err
		}

		switch ty := tok.(type) {
		case xml.StartElement:
			sawRoot = true
			if ty.Name.Local == "PtSituationElement" {
				var situationElement SituationElement

				if err = d.DecodeElement(&situationElement, &ty); err != nil {
					return datasets.DataImportReport{}, err
				} else {
					retrievedRecords += 1

					successfullyPublished, err := SubmitToProcessQueue(s.queue, &situationElement, dataset, datasource)
					if err != nil {
						var parseErr *time.ParseError
						if errors.As(err, &parseErr) {
							invalid = err
							continue
						}
						return datasets.DataImportReport{}, err
					}

					if successfullyPublished {
						submittedRecords += 1
					}
				}
			}
		}
	}

	if !sawRoot {
		return datasets.DataImportReport{}, errors.New("empty SIRI-SX XML document")
	}
	log.Info().Int64("retrieved", retrievedRecords).Int64("submitted", submittedRecords).Msgf("Parsed latest Siri-SX response")

	return datasets.DataImportReport{}, invalid
}

func SubmitToProcessQueue(queue rmq.Queue, situationElement *SituationElement, dataset datasets.DataSet, datasource *ctdf.DataSourceReference) (bool, error) {
	datasource.OriginalFormat = "siri-sx"

	currentTime := time.Now()

	var validityPeriodStart time.Time
	if start := situationElement.ValidityPeriod.StartTime; start != "" {
		parsed, err := time.Parse(time.RFC3339, start)
		if err != nil {
			return false, fmt.Errorf("SIRI-SX start time: %w", err)
		}
		validityPeriodStart = parsed
	}
	// Open-ended situations are renewed by each snapshot. Bound their lifetime
	// so a disappeared feed cannot leave a permanent disruption.
	validityPeriodEnd := currentTime.Add(24 * time.Hour)
	if end := situationElement.ValidityPeriod.EndTime; end != "" {
		parsed, err := time.Parse(time.RFC3339, end)
		if err != nil {
			return false, fmt.Errorf("SIRI-SX end time: %w", err)
		}
		validityPeriodEnd = parsed
	}
	closed := strings.EqualFold(situationElement.Progress, "closed")
	if closed {
		validityPeriodEnd = currentTime
	} else if !validityPeriodEnd.After(currentTime) {
		return false, nil
	}
	versionedAtTime := currentTime
	if raw := situationElement.VersionedAtTime; raw != "" {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return false, fmt.Errorf("SIRI-SX version time: %w", err)
		}
		versionedAtTime = parsed
	}
	alertType := ctdf.ServiceAlertTypeInformation
	if len(situationElement.Consequence) > 0 && situationElement.Consequence[0].Severity == "severe" {
		alertType = ctdf.ServiceAlertTypeWarning
	}

	identifyingInformationCount := 0
	for _, consequence := range situationElement.Consequence {
		for _, network := range consequence.AffectedNetworks {
			identifyingInformationCount += len(network.AffectedLine)
		}
		identifyingInformationCount += len(consequence.AffectedStopPoints)
	}

	identifyingInformation := make([]map[string]string, 0, identifyingInformationCount)
	for _, consequence := range situationElement.Consequence {
		for _, network := range consequence.AffectedNetworks {
			for _, line := range network.AffectedLine {
				identifyingInformation = append(identifyingInformation, map[string]string{
					"LineRef":          line.LineRef,
					"PublishedLineRef": line.PublishedLineRef,
					"OperatorRef":      line.OperatorRef,
					"LinkedDataset":    "gb-dft-bods-gtfs-schedule-*", // not always going to be true in future
				})
			}
		}

		for _, stopPoint := range consequence.AffectedStopPoints {
			identifyingInformation = append(identifyingInformation, map[string]string{
				"StopPointRef":  stopPoint.StopPointRef,
				"LinkedDataset": "gb-dft-naptan", // not always going to be true in future
			})
		}
	}

	title := situationElement.Summary
	description := situationElement.Description

	// A revision can change both the affected stops and the text.
	identity := []string{situationElement.ParticipantRef, situationElement.SituationNumber}
	if strings.TrimSpace(situationElement.SituationNumber) == "" {
		targets := make([]string, 0, len(identifyingInformation))
		for _, ref := range identifyingInformation {
			encoded, _ := json.Marshal(ref)
			targets = append(targets, string(encoded))
		}
		slices.Sort(targets)
		identity = append(identity, string(alertType), title, description, situationElement.ValidityPeriod.StartTime, situationElement.ValidityPeriod.EndTime)
		identity = append(identity, slices.Compact(targets)...)
	}
	encoded, _ := json.Marshal(identity)
	localID := fmt.Sprintf("%s-servicealert-%x", dataset.Identifier, sha256.Sum256(encoded))
	updateEvent := vehicletracker.VehicleUpdateEvent{
		MessageType: vehicletracker.VehicleUpdateEventTypeServiceAlert,
		LocalID:     localID,

		ServiceAlertUpdate: &vehicletracker.ServiceAlertUpdate{
			Type:        alertType,
			Title:       title,
			Description: description,
			ValidFrom:   validityPeriodStart,
			ValidUntil:  validityPeriodEnd,

			IdentifyingInformation: identifyingInformation,
		},

		SourceType: "siri-sx",
		DataSource: datasource,
		RecordedAt: versionedAtTime,
	}

	updateEvent.SubmittedAt = time.Now()
	payload, err := vehicletracker.EncodeRealtimeQueueEvent(&updateEvent)
	if err != nil {
		return false, fmt.Errorf("encode SIRI-SX alert %s: %w", updateEvent.LocalID, err)
	}
	if err := queue.PublishBytes(payload); err != nil {
		return false, fmt.Errorf("publish SIRI-SX alert %s: %w", updateEvent.LocalID, err)
	}
	return true, nil
}
