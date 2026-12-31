package linxconsist

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/realtime/realtimestore"
	"go.mongodb.org/mongo-driver/bson"
)

func ProcessMessage(ctx context.Context, messageBytes []byte, toc string) error {
	message := PassengerTrainConsistMessage{}
	decoder := xml.NewDecoder(bytes.NewReader(messageBytes))
	if err := decoder.Decode(&message); err != nil {
		return fmt.Errorf("decode passenger train consist message: %w", err)
	}

	return ProcessPassengerTrainConsist(ctx, message, toc)
}

func ProcessPassengerTrainConsist(ctx context.Context, message PassengerTrainConsistMessage, toc string) error {
	now := time.Now()
	identifier := ParseTrainIdentifier(message)

	if identifier.TrainUID == "" || identifier.StartDate == "" {
		return fmt.Errorf("missing usable train identifier in LINX core %q", identifier.Core)
	}

	datasource := &ctdf.DataSourceReference{
		OriginalFormat: "LinxPassengerTrainConsistXML",
		ProviderName:   "Network Rail",
		ProviderID:     "gb-networkrail",
		DatasetID:      "gb-networkrail-linx-s506",
		Timestamp:      now.String(),
	}

	realtimeJourneyID := fmt.Sprintf("gb-nationalrailrealtime-%s:%s", identifier.StartDate, identifier.TrainUID)
	// Performance Review [Set J] [PR110] [P2] (realtime): This read fetches the full runtime path,
	// location, description, allocation and loading, including rail enrichment,
	// before replacing Trains. Use a narrow existence/mapping/allocation read that
	// preserves needed formation metadata and the allocation TTL; batch independent
	// reads. Distinguish Redis failures from absence so outages do not trigger the
	// static MongoDB reconstruction path for every incoming consist.
	snapshot, err := realtimestore.FindForMergeUpdate(ctx, realtimeJourneyID)
	if err != nil {
		return err
	}
	realtimeJourney := snapshot.Journey
	realtimeJourneyCreated := false

	if realtimeJourney == nil {
		realtimeJourney, err = createRealtimeJourney(ctx, realtimeJourneyID, identifier, datasource, now)
		if err != nil {
			return err
		}
		realtimeJourneyCreated = true
	}

	if realtimeJourney.OtherIdentifiers == nil {
		realtimeJourney.OtherIdentifiers = map[string]string{}
	}
	realtimeJourney.OtherIdentifiers["TrainUID"] = identifier.TrainUID
	realtimeJourney.OtherIdentifiers["LinxCore"] = identifier.Core
	realtimeJourney.OtherIdentifiers["LinxHeadcode"] = identifier.Headcode
	realtimeJourney.OtherIdentifiers["LinxWorkingTimetableHour"] = identifier.WorkingTimetableHour
	realtimeJourney.OtherIdentifiers["LinxResponsibleRU"] = message.ResponsibleRU
	realtimeJourney.OtherIdentifiers["LinxTOC"] = toc
	realtimeJourney.OtherIdentifiers["LinxConsistMessageIdentifier"] = message.MessageHeader.MessageReference.MessageIdentifier
	if identifier.OperationalTrainNumber != "" {
		realtimeJourney.OtherIdentifiers["OperationalTrainNumber"] = identifier.OperationalTrainNumber
	}

	if realtimeJourneyCreated {
		realtimeJourney.ModificationDateTime = now
		if realtimeJourney.DataSource == nil {
			realtimeJourney.DataSource = datasource
		}
		realtimeJourney.DataSource.Timestamp = datasource.Timestamp
		snapshot.Journey = realtimeJourney
		if err := realtimestore.SaveRealtimeJourneyMerged(ctx, snapshot); err != nil {
			if !errors.Is(err, realtimestore.ErrRealtimeJourneyConflict) {
				return err
			}
			snapshot, err = realtimestore.FindForMergeUpdate(ctx, realtimeJourneyID)
			if err != nil {
				return err
			}
			if snapshot.Journey == nil {
				return realtimestore.ErrRealtimeJourneyConflict
			}
			realtimeJourney = snapshot.Journey
			if realtimeJourney.OtherIdentifiers == nil {
				realtimeJourney.OtherIdentifiers = map[string]string{}
			}
			realtimeJourney.OtherIdentifiers["TrainUID"] = identifier.TrainUID
			realtimeJourney.OtherIdentifiers["LinxCore"] = identifier.Core
			realtimeJourney.OtherIdentifiers["LinxHeadcode"] = identifier.Headcode
			realtimeJourney.OtherIdentifiers["LinxWorkingTimetableHour"] = identifier.WorkingTimetableHour
			realtimeJourney.OtherIdentifiers["LinxResponsibleRU"] = message.ResponsibleRU
			realtimeJourney.OtherIdentifiers["LinxTOC"] = toc
			realtimeJourney.OtherIdentifiers["LinxConsistMessageIdentifier"] = message.MessageHeader.MessageReference.MessageIdentifier
			if identifier.OperationalTrainNumber != "" {
				realtimeJourney.OtherIdentifiers["OperationalTrainNumber"] = identifier.OperationalTrainNumber
			}
			if err := realtimestore.SaveRealtimeJourneyMappings(ctx, realtimeJourney); err != nil {
				return err
			}
		}
	} else if err := realtimestore.SaveRealtimeJourneyMappings(ctx, realtimeJourney); err != nil {
		return err
	}
	trains := BuildRailTrains(message)
	runDate := realtimeJourney.JourneyRunDate.Midnight(time.UTC)
	if runDate.IsZero() {
		runDate, _ = time.Parse("2006-01-02", identifier.StartDate)
	}
	addRailAllocationStopRefs(trains, realtimeJourney.Journey, runDate)
	trains = realtimestore.NormalizeRailTrainAllocations(trains)
	realtimeJourney.DetailedRailInformation.Trains = trains

	if err := realtimestore.UpdateRailDetailedAllocation(ctx, realtimeJourney.PrimaryIdentifier, realtimeJourney.DetailedRailInformation); err != nil {
		return err
	}

	log.Info().
		Str("realtimejourney", realtimeJourney.PrimaryIdentifier).
		Str("trainuid", identifier.TrainUID).
		Str("core", identifier.Core).
		Int("trains", len(realtimeJourney.DetailedRailInformation.Trains)).
		Int("carriages", railCarriageCount(realtimeJourney.DetailedRailInformation.Trains)).
		Msg("Updated LINX passenger train consist")

	return nil
}

func railCarriageCount(trains []ctdf.RailTrain) int {
	count := 0
	for _, train := range trains {
		count += len(train.Carriages)
	}
	return count
}

func createRealtimeJourney(ctx context.Context, realtimeJourneyID string, identifier LinxTrainIdentifier, datasource *ctdf.DataSourceReference, now time.Time) (*ctdf.RealtimeJourney, error) {
	journeysCollection := database.GetCollection("journeys")
	cursor, err := journeysCollection.Find(ctx, bson.M{"otheridentifiers.TrainUID": identifier.TrainUID})
	if err != nil {
		return nil, fmt.Errorf("find journey by train uid: %w", err)
	}
	defer cursor.Close(ctx)

	journeyDate, err := time.Parse("2006-01-02", identifier.StartDate)
	if err != nil {
		return nil, fmt.Errorf("parse LINX start date %q: %w", identifier.StartDate, err)
	}

	var journey *ctdf.Journey
	journeyPotentials := 0
	for cursor.Next(ctx) {
		var potentialJourney ctdf.Journey
		if err := cursor.Decode(&potentialJourney); err != nil {
			log.Error().Err(err).Msg("Failed to decode Journey")
			continue
		}
		journeyPotentials += 1

		if potentialJourney.Availability != nil && potentialJourney.Availability.MatchDate(journeyDate) {
			journey = &potentialJourney
			break
		}
	}

	if journey == nil {
		return nil, fmt.Errorf("failed to find journey for train uid %s on %s from %d candidates", identifier.TrainUID, identifier.StartDate, journeyPotentials)
	}

	journey.GetService()

	return &ctdf.RealtimeJourney{
		PrimaryIdentifier:      realtimeJourneyID,
		OtherIdentifiers:       map[string]string{},
		TimeoutDurationMinutes: 181,
		ActivelyTracked:        false,
		CreationDateTime:       now,
		ModificationDateTime:   now,
		Reliability:            ctdf.RealtimeJourneyReliabilityExternalProvided,
		DataSource:             datasource,
		Journey:                journey,
		JourneyRunDate:         ctdf.DateOf(journeyDate),
		Service:                journey.Service,
		Stops:                  map[string]*ctdf.RealtimeJourneyStops{},
	}, nil
}
