package gtfs

import (
	"strings"

	"github.com/MobilityData/gtfs-realtime-bindings/golang/gtfs"
	"github.com/travigo/travigo/pkg/ctdf"
	"google.golang.org/protobuf/encoding/protowire"
)

const stopTimeUpdateDepartureOccupancyStatusField protowire.Number = 7

func gtfsRealtimeStopRef(linkedDataset, stopID string) string {
	if strings.Contains(linkedDataset, "gb-dft-bods-gtfs-schedule-") {
		return "gb-atco-" + stopID
	}
	return linkedDataset + "-stop-" + stopID
}

func vehiclePositionOccupancyPercentage(status gtfs.VehiclePosition_OccupancyStatus) (int, bool) {
	switch status {
	case gtfs.VehiclePosition_EMPTY:
		return 0, true
	case gtfs.VehiclePosition_MANY_SEATS_AVAILABLE:
		return 30, true
	case gtfs.VehiclePosition_FEW_SEATS_AVAILABLE:
		return 50, true
	case gtfs.VehiclePosition_STANDING_ROOM_ONLY:
		return 70, true
	case gtfs.VehiclePosition_CRUSHED_STANDING_ROOM_ONLY:
		return 80, true
	case gtfs.VehiclePosition_FULL:
		return 90, true
	case gtfs.VehiclePosition_NOT_ACCEPTING_PASSENGERS, gtfs.VehiclePosition_NOT_BOARDABLE:
		return 100, true
	default:
		return 0, false
	}
}

// departureOccupancyStatus reads the experimental GTFS-Realtime field that is
// newer than the binding version currently used by Travigo. The protobuf
// runtime retains unrecognized fields on each message, so this remains wire
// compatible without maintaining a fork of the generated bindings.
func departureOccupancyStatus(update *gtfs.TripUpdate_StopTimeUpdate) (string, bool) {
	if update == nil {
		return "", false
	}

	unknown := update.ProtoReflect().GetUnknown()
	status, found := "", false
	for len(unknown) > 0 {
		fieldNumber, wireType, tagLength := protowire.ConsumeTag(unknown)
		if tagLength < 0 {
			return "", false
		}
		unknown = unknown[tagLength:]
		if fieldNumber == stopTimeUpdateDepartureOccupancyStatusField && wireType == protowire.VarintType {
			value, valueLength := protowire.ConsumeVarint(unknown)
			if valueLength < 0 {
				return "", false
			}
			unknown = unknown[valueLength:]
			status = gtfs.VehiclePosition_OccupancyStatus(value).String()
			found = true
			continue
		}

		valueLength := protowire.ConsumeFieldValue(fieldNumber, wireType, unknown)
		if valueLength < 0 {
			return "", false
		}
		unknown = unknown[valueLength:]
	}

	if !found {
		return "", false
	}
	return status, true
}

func vehiclePositionStopOccupancy(position *gtfs.VehiclePosition) (*ctdf.RealtimeJourneyStopOccupancy, bool) {
	if position == nil {
		return nil, false
	}

	occupancy := &ctdf.RealtimeJourneyStopOccupancy{PercentageType: "Estimated", Timing: "Arrival"}
	if position.GetCurrentStatus() == gtfs.VehiclePosition_STOPPED_AT {
		occupancy.PercentageType = "Measured"
		occupancy.Timing = "AtStop"
	}
	if position.OccupancyPercentage != nil {
		percentage := int(position.GetOccupancyPercentage())
		occupancy.Percentage = &percentage
	}
	if position.OccupancyStatus != nil && position.GetOccupancyStatus() != gtfs.VehiclePosition_NO_DATA_AVAILABLE {
		occupancy.Status = position.GetOccupancyStatus().String()
	}
	if occupancy.Percentage == nil && occupancy.Status == "" {
		return nil, false
	}
	return occupancy, true
}

func vehiclePositionDetailedRailInformation(position *gtfs.VehiclePosition) *ctdf.JourneyDetailedRail {
	if position == nil || len(position.GetMultiCarriageDetails()) == 0 {
		return nil
	}

	train := ctdf.RailTrain{Carriages: make([]ctdf.RailCarriage, 0, len(position.GetMultiCarriageDetails()))}
	for index, details := range position.GetMultiCarriageDetails() {
		if details == nil {
			return nil
		}
		sequence := int(details.GetCarriageSequence())
		if sequence != index+1 {
			// GTFS-Realtime requires the carriage list to be contiguous from 1.
			// Discard the complete list when a producer omits or misorders one.
			return nil
		}
		carriage := ctdf.RailCarriage{
			Label:           details.GetLabel(),
			VehiclePosition: sequence,
			Occupancy:       -1,
		}
		if details.OccupancyPercentage != nil && details.GetOccupancyPercentage() >= 0 {
			carriage.Occupancy = int(details.GetOccupancyPercentage())
		}
		if details.OccupancyStatus != nil {
			status := details.GetOccupancyStatus()
			if status != gtfs.VehiclePosition_NO_DATA_AVAILABLE {
				carriage.OccupancyStatus = status.String()
				if carriage.Occupancy < 0 {
					if percentage, available := vehiclePositionOccupancyPercentage(status); available {
						carriage.Occupancy = percentage
					}
				}
			}
		}
		train.Carriages = append(train.Carriages, carriage)
	}
	return &ctdf.JourneyDetailedRail{Trains: []ctdf.RailTrain{train}}
}
