package datasets

type IgnoreObjects struct {
	// Operators      bool
	// OperatorGroups bool
	// Stops          bool
	// StopGroups     bool
	Services IgnoreObjectServiceJourney
	Journeys IgnoreObjectServiceJourney

	// RealtimeJourneys bool
	// ServiceAlerts    bool
}

type IgnoreObjectServiceJourney struct {
	ByOperator []string
	// ByAgencyName matches exact source GTFS agency names, before operator aliasing.
	ByAgencyName []string
	// ByAgencyRoute guards an exclusion using exact agency name, raw route ID
	// and the imported service name. Shared operators retain unrelated routes.
	ByAgencyRoute map[string]map[string]string
}
