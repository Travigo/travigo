package nrod

import (
	"context"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/realtime/nationalrail/railutils"
	"github.com/travigo/travigo/pkg/realtime/realtimestore"
)

type TrustReinstatement struct {
	EventType  string `json:"event_type"`
	TrainID    string `json:"train_id"`
	OperatorID string `json:"toc_id"`
}

func (r *TrustReinstatement) Process(stompClient *StompClient) {
	now := time.Now()
	lookup, err := realtimestore.FindByMapping(context.Background(), "TrainID", r.TrainID)
	if err != nil {
		log.Error().Err(err).Str("trainid", r.TrainID).Msg("Failed to resolve reinstatement")
		return
	}
	if lookup == nil {
		log.Debug().Str("trainid", r.TrainID).Str("toc", r.OperatorID).Msg("Could not find Realtime Journey for train reinstatement")
		return
	}
	snapshot, err := realtimestore.FindForMergeUpdate(context.Background(), lookup.PrimaryIdentifier)
	if err != nil || snapshot == nil || snapshot.Journey == nil {
		if err != nil {
			log.Error().Err(err).Str("trainid", r.TrainID).Msg("Failed to read realtime journey for reinstatement")
		}
		return
	}
	realtimeJourney := snapshot.Journey

	realtimeJourney.ModificationDateTime = now
	realtimeJourney.ActivelyTracked = true
	realtimeJourney.Cancelled = false

	if err := realtimestore.SaveRealtimeJourneyMerged(context.Background(), snapshot); err != nil {
		log.Error().Err(err).Str("trainid", r.TrainID).Msg("Failed to save train reinstatement")
		return
	}

	if realtimeJourney.Journey == nil || realtimeJourney.Journey.PrimaryIdentifier == "" || realtimeJourney.JourneyRunDate.IsZero() {
		log.Warn().Str("trainid", r.TrainID).Msg("Reinstatement missing scheduled journey or service date")
		return
	}
	id := railutils.CancellationAlertID(realtimeJourney.JourneyRunDate.Format("2006-01-02"), realtimeJourney.Journey.PrimaryIdentifier)
	if err := railutils.DeleteServiceAlert(id); err != nil {
		return
	}

	log.Info().
		Str("trainid", r.TrainID).
		Str("realtimejourney", realtimeJourney.PrimaryIdentifier).
		Msg("Train reinstated")
}
