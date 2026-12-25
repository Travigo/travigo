package ctdf

import "time"

// JourneyMonitor holds a single active itinerary. Occurrence indexes distinguish
// multiple visits to the same stop on a loop.
type JourneyMonitor struct {
	HistoryID    string            `json:"-" bson:",omitempty"`
	ID           string            `bson:"_id" json:"-"`
	UserID       string            `json:"-"`
	Legs         []MonitorLeg      `json:"legs"`
	ScheduledEnd time.Time         `json:"-"`
	Search       map[string]string `json:"search,omitempty" bson:",omitempty"`
	ExpiresAt    time.Time         `json:"expiresAt"`
}

type MonitorLeg struct {
	JourneyRef    string `json:"journeyRef"`
	ServiceDate   string `json:"serviceDate"`
	Origin        string `json:"origin"`
	Destination   string `json:"destination"`
	AmendedPath   bool   `json:"amendedPath,omitempty" bson:",omitempty"`
	Board         int    `json:"board"`
	Alight        int    `json:"alight"`
	ChangeSeconds int    `json:"changeSeconds"`
	ServiceRef    string `json:"-"`
}

func (m JourneyMonitor) Subscriptions() []UserNotificationSubscription {
	var rules []UserNotificationSubscription
	var stops, services []string
	for i, leg := range m.Legs {
		stops = append(stops, leg.Origin, leg.Destination)
		services = append(services, leg.ServiceRef)
		values := UserNotificationSubscriptionValues{JourneyRef: leg.JourneyRef, PlatformStopRefs: []string{leg.Origin}, ServiceAlertTypes: AllServiceAlertTypes()}
		for _, event := range []EventType{EventTypeServiceAlertCreated, EventTypeRealtimeJourneyCancelled, EventTypeRealtimeJourneyDelayed, EventTypeRealtimeJourneyOverlayCreated, EventTypeRealtimeJourneyPlatformChanged, EventTypeRealtimeJourneyPlatformSet} {
			rule := UserNotificationSubscription{PrimaryIdentifier: m.ID, UserID: m.UserID, ServiceDate: leg.ServiceDate, ExpiresAt: &m.ExpiresAt, EventType: event, Values: values}
			if event == EventTypeRealtimeJourneyDelayed {
				rule.MonitorLegs = m.Legs[i:min(i+2, len(m.Legs))]
			}
			if i == len(m.Legs)-1 && event == EventTypeRealtimeJourneyDelayed {
				rule.MonitorArrival = m.ScheduledEnd
			}
			rules = append(rules, rule)
		}
	}
	if len(stops) > 0 {
		rules = append(rules, UserNotificationSubscription{PrimaryIdentifier: m.ID, UserID: m.UserID, ExpiresAt: &m.ExpiresAt, EventType: EventTypeServiceAlertCreated, Values: UserNotificationSubscriptionValues{StopRefs: stops, ServiceRefs: services, ServiceAlertTypes: AllServiceAlertTypes()}})
	}
	return rules
}
