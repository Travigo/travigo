package vehicletracker

import (
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
)

type VehicleUpdateEvent struct {
	LocalID string

	MessageType VehicleUpdateEventType

	SourceType string

	VehicleLocationUpdate *VehicleLocationUpdate
	ServiceAlertUpdate    *ServiceAlertUpdate

	DataSource  *ctdf.DataSourceReference
	RecordedAt  time.Time
	SubmittedAt time.Time
}

type VehicleUpdateEventType string

const (
	VehicleUpdateEventTypeTrip         VehicleUpdateEventType = "Trip"
	VehicleUpdateEventTypeLocationOnly                        = "LocationOnly"
	VehicleUpdateEventTypeServiceAlert                        = "ServiceAlert"
)

type VehicleLocationUpdate struct {
	Location  ctdf.Location
	Bearing   float64
	Timeframe string

	IdentifyingInformation map[string]string

	StopUpdates []VehicleLocationEventStopUpdate
	// ActualStopUpdates contains provider-reported actuals only. Predicted ETA
	// updates remain separate so they cannot become performance outcomes.
	ActualStopUpdates []VehicleLocationEventActualStopUpdate

	Occupancy                  ctdf.RealtimeJourneyOccupancy
	DetailedRailInformation    *ctdf.JourneyDetailedRail
	ClearVehicleOccupancy      bool
	ClearRailCarriageOccupancy bool

	VehicleIdentifier   string
	VehicleDataProvider string `json:",omitempty"`
	VehicleRegistration string `json:",omitempty"`
}

type VehicleLocationEventStopUpdate struct {
	StopID                   string
	JourneyStopIndex         int
	HasJourneyStopIndex      bool
	StopSequence             uint32
	HasStopSequence          bool
	Occupancy                *ctdf.RealtimeJourneyStopOccupancy
	ClearOccupancy           bool
	ClearOccupancyTiming     string
	ClearBoardingRestriction bool

	ArrivalTime   time.Time
	DepartureTime time.Time

	ArrivalOffset      int
	DepartureOffset    int
	HasArrivalOffset   bool
	HasDepartureOffset bool
}

type VehicleLocationEventActualStopUpdate struct {
	StopID         string
	ArrivalTime    time.Time
	DepartureTime  time.Time
	Order          int // Zero-based scheduled call occurrence.
	HasOrder       bool
	SourceRevision string
	RevisionAt     time.Time
}

type ServiceAlertUpdate struct {
	Type ctdf.ServiceAlertType

	Title       string
	Description string

	ValidFrom  time.Time
	ValidUntil time.Time

	IdentifyingInformation []map[string]string
}
