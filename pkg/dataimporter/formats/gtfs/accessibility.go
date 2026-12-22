package gtfs

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

func gtfsAccessibilityStatus(value string) ctdf.AccessibilityStatus {
	switch value {
	case "1":
		return ctdf.AccessibilityStatusYes
	case "2":
		return ctdf.AccessibilityStatusNo
	default:
		// GTFS 0 and an empty value both mean that the publisher supplied no
		// accessibility information (a child stop may inherit from its parent).
		return ""
	}
}

func gtfsInheritedWheelchairStatus(stopID string, stops map[string]Stop) ctdf.AccessibilityStatus {
	visited := map[string]bool{}
	for stopID != "" && !visited[stopID] {
		visited[stopID] = true
		stop, exists := stops[stopID]
		if !exists {
			return ""
		}
		if status := gtfsAccessibilityStatus(stop.Wheelchair); status != "" {
			return status
		}
		stopID = stop.Parent
	}
	return ""
}

func gtfsStationForStop(stopID string, stops map[string]Stop) string {
	visited := map[string]bool{}
	for stopID != "" && !visited[stopID] {
		visited[stopID] = true
		stop, exists := stops[stopID]
		if !exists {
			return ""
		}
		if stop.Type == "1" {
			return stopID
		}
		stopID = stop.Parent
	}
	return ""
}

func gtfsPathwayMode(value int8) ctdf.AccessibilityPathwayMode {
	switch value {
	case 1:
		return ctdf.AccessibilityPathwayWalkway
	case 2:
		return ctdf.AccessibilityPathwayStairs
	case 3:
		return ctdf.AccessibilityPathwayMovingSidewalk
	case 4:
		return ctdf.AccessibilityPathwayEscalator
	case 5:
		return ctdf.AccessibilityPathwayElevator
	case 6:
		return ctdf.AccessibilityPathwayFareGate
	case 7:
		return ctdf.AccessibilityPathwayExitGate
	default:
		return ""
	}
}

func (g *Schedule) importAccessibilityPathways(dataset datasets.DataSet, stops map[string]Stop) error {
	if _, exists := g.fileMap["pathways.txt"]; !exists {
		return nil
	}

	pathwaysByStation := make(map[string][]ctdf.AccessibilityPathway)
	if err := importObject[Pathway](g, "pathways.txt", "accessibility pathways", false, func(pathway Pathway) (any, string) {
		mode := gtfsPathwayMode(pathway.Mode)
		if mode == "" {
			log.Warn().Str("dataset", dataset.Identifier).Str("pathway_id", pathway.ID).Int8("pathway_mode", pathway.Mode).Msg("Skipping GTFS pathway with unsupported mode")
			return nil, ""
		}

		_, fromExists := stops[pathway.FromStopID]
		_, toExists := stops[pathway.ToStopID]
		if !fromExists || !toExists {
			log.Warn().Str("dataset", dataset.Identifier).Str("pathway_id", pathway.ID).Msg("Skipping GTFS pathway with an unknown endpoint")
			return nil, ""
		}

		stationIDs := []string{gtfsStationForStop(pathway.FromStopID, stops)}
		toStationID := gtfsStationForStop(pathway.ToStopID, stops)
		if toStationID != "" && toStationID != stationIDs[0] {
			stationIDs = append(stationIDs, toStationID)
		}
		if stationIDs[0] == "" {
			if toStationID == "" {
				log.Warn().Str("dataset", dataset.Identifier).Str("pathway_id", pathway.ID).Msg("Skipping GTFS pathway with endpoints outside a known station")
				return nil, ""
			}
			stationIDs = []string{toStationID}
		} else if len(stationIDs) == 1 && toStationID == "" {
			log.Warn().Str("dataset", dataset.Identifier).Str("pathway_id", pathway.ID).Msg("GTFS pathway has one endpoint outside a known station")
		}

		if len(stationIDs) == 0 {
			log.Warn().Str("dataset", dataset.Identifier).Str("pathway_id", pathway.ID).Msg("Skipping GTFS pathway whose endpoints are not in a known station")
			return nil, ""
		}

		accessibilityPathway := ctdf.AccessibilityPathway{
			Identifier:           fmt.Sprintf("%s-pathway-%s", dataset.Identifier, pathway.ID),
			FromStopRef:          fmt.Sprintf("%s-stop-%s", dataset.Identifier, pathway.FromStopID),
			ToStopRef:            fmt.Sprintf("%s-stop-%s", dataset.Identifier, pathway.ToStopID),
			Mode:                 mode,
			Bidirectional:        pathway.IsBidirectional == 1,
			LengthMetres:         pathway.Length,
			TraversalTimeSeconds: pathway.TraversalTime,
			StairCount:           pathway.StairCount,
			MaximumSlope:         pathway.MaximumSlope,
			MinimumWidthMetres:   pathway.MinimumWidth,
			SignpostedAs:         pathway.SignpostedAs,
			ReversedSignpostedAs: pathway.ReversedSignpostedAs,
		}
		for _, stationID := range stationIDs {
			pathwaysByStation[stationID] = append(pathwaysByStation[stationID], accessibilityPathway)
		}
		return nil, ""
	}); err != nil {
		return err
	}

	stationIDs := make([]string, 0, len(pathwaysByStation))
	for stationID := range pathwaysByStation {
		stationIDs = append(stationIDs, stationID)
	}
	sort.Strings(stationIDs)
	if len(stationIDs) == 0 {
		return nil
	}
	batch := database.NewCollectionBatch(context.Background(), database.GetCollection("stops_raw"), 1000, 8<<20)
	for _, stationID := range stationIDs {
		stationRef := fmt.Sprintf("%s-stop-%s", dataset.Identifier, stationID)
		payload, err := bson.Marshal(bson.M{"$set": bson.M{"accessibilitypathways": pathwaysByStation[stationID], "modificationdatetime": time.Now()}})
		if err != nil {
			return err
		}
		delete(pathwaysByStation, stationID)
		model := mongo.NewUpdateOneModel().SetFilter(bson.M{"primaryidentifier": stationRef}).SetUpdate(payload)
		if err := batch.Add(model, len(payload)+len(stationRef)); err != nil {
			return fmt.Errorf("store GTFS station pathways: %w", err)
		}
	}
	if err := batch.Flush(); err != nil {
		return fmt.Errorf("store GTFS station pathways: %w", err)
	}
	return nil
}
