package nrod

import (
	"context"
	"fmt"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/realtime/realtimestore"
	"go.mongodb.org/mongo-driver/bson"
)

type TrustActivation struct {
	EventType  string `json:"event_type"`
	TrainID    string `json:"train_id"`
	OperatorID string `json:"toc_id"`

	ScheduleSource              string `json:"schedule_source"`
	TrainFileAddress            string `json:"train_file_address"`
	TrainUID                    string `json:"train_uid"`
	CreationTimestamp           string `json:"creation_timestamp"`
	TrainPlannedOriginTimestamp string `json:"tp_origin_timestamp"`
	TrainPlannedOriginStanox    string `json:"tp_origin_stanox"`
	OriginDepartureTimestamp    string `json:"origin_dep_timestamp"`
	TrainServiceCode            string `json:"train_service_code"`
	D1266RecordNumber           string `json:"d1266_record_number"`
	TrainCallType               string `json:"train_call_type"`
	TrainCallMode               string `json:"train_call_mode"`
	ScheduleType                string `json:"schedule_type"`
	ScheduleOriginStanox        string `json:"sched_origin_stanox"`
	ScheduleWorkingTimetableID  string `json:"schedule_wtt_id"`
	ScheduleStartDate           string `json:"schedule_start_date"`
	ScheduleEndDate             string `json:"schedule_end_date"`
}

func (a *TrustActivation) Process(stompClient *StompClient) {
	now := time.Now()
	datasource := &ctdf.DataSourceReference{
		OriginalFormat: "TrainActivationJSON",
		ProviderName:   "Network Rail",
		ProviderID:     "gb-networkrail",
		DatasetID:      "gb-networkrail-activation",
		Timestamp:      now.String(),
	}

	journeysCollection := database.GetCollection("journeys")

	realtimeJourneyID := fmt.Sprintf("gb-nationalrailrealtime-%s:%s", a.TrainPlannedOriginTimestamp, a.TrainUID)
	snapshot, err := realtimestore.FindForMergeUpdate(context.Background(), realtimeJourneyID)
	if err != nil {
		log.Error().Err(err).Str("realtimejourney", realtimeJourneyID).Msg("Failed to read realtime journey for activation")
		return
	}
	realtimeJourney := snapshot.Journey

	if realtimeJourney == nil {
		// Find the journey for this train
		var journey *ctdf.Journey
		cursor, err := journeysCollection.Find(context.Background(), bson.M{"otheridentifiers.TrainUID": a.TrainUID})
		if err != nil {
			log.Error().Err(err).Str("uid", a.TrainUID).Msg("Failed to find TRUST schedules")
			return
		}
		defer cursor.Close(context.Background())

		journeyDate, _ := time.Parse("2006-01-02", a.TrainPlannedOriginTimestamp)
		journeyPotentials := 0

		for cursor.Next(context.Background()) {
			var potentialJourney ctdf.Journey
			err := cursor.Decode(&potentialJourney)
			if err != nil {
				log.Error().Err(err).Msg("Failed to decode Journey")
				continue
			}
			journeyPotentials += 1

			if potentialJourney.Availability != nil && potentialJourney.Availability.MatchDate(journeyDate) {
				journey = &potentialJourney
			}
		}

		if journey == nil {
			log.Error().Str("uid", a.TrainUID).Str("toc", a.OperatorID).Int("journeypotentials", journeyPotentials).Msg("Failed to find respective Journey for this train")
			return
		}

		journey.GetService()

		// Construct the base realtime journey
		realtimeJourney = &ctdf.RealtimeJourney{
			PrimaryIdentifier: realtimeJourneyID,
			OtherIdentifiers: map[string]string{
				"TrainID":  a.TrainID,
				"TrainUID": a.TrainUID,
			},
			TimeoutDurationMinutes: 181,
			ActivelyTracked:        false,
			CreationDateTime:       now,
			Reliability:            ctdf.RealtimeJourneyReliabilityExternalProvided,

			DataSource: datasource,

			Journey:        journey,
			JourneyRunDate: ctdf.DateOf(journeyDate),
			Service:        journey.Service,

			Stops: map[string]*ctdf.RealtimeJourneyStops{},
		}
	}

	// TODO remove this at some point probably
	if realtimeJourney.OtherIdentifiers == nil {
		realtimeJourney.OtherIdentifiers = map[string]string{}
	}
	realtimeJourney.ModificationDateTime = now
	realtimeJourney.OtherIdentifiers["TrainID"] = a.TrainID
	if realtimeJourney.DataSource == nil {
		realtimeJourney.DataSource = datasource
	}
	realtimeJourney.DataSource.Timestamp = datasource.Timestamp

	snapshot.Journey = realtimeJourney
	if err := realtimestore.SaveRealtimeJourneyMerged(context.Background(), snapshot); err != nil {
		log.Error().Err(err).Str("realtimejourney", realtimeJourneyID).Msg("Failed to save train activation")
		return
	}

	log.Info().
		Str("trainid", a.TrainID).
		Str("trainuid", a.TrainUID).
		Str("realtimejourney", realtimeJourney.PrimaryIdentifier).
		Msg("Train activated")
}
