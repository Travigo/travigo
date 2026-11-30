package vehicletracker

import (
	"time"
)

type RealtimeIdentifyFailureElasticEvent struct {
	Timestamp time.Time

	Success    bool
	FailReason string
	Outcome    string

	Operator string
	Service  string
	Trip     string

	// Preserve the source identifiers used by SIRI matching. Service and Trip
	// above are the legacy summary fields; these fields let sampled events show
	// which SIRI reference combination was actually received.
	ServiceNameRef           string
	VehicleJourneyRef        string
	BlockRef                 string
	OriginRef                string
	DestinationRef           string
	DirectionRef             string
	OriginAimedDepartureTime string
	FramedVehicleJourneyDate string

	SourceType string

	Datasource string
}
