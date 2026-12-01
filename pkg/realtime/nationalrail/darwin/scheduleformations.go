package darwin

import (
	"fmt"
	"sync/atomic"
	"time"
)

type ScheduleFormations struct {
	RID string `xml:"rid,attr"`

	Formations                  []Formation `xml:"formation"`
	ObservedAt                  time.Time   `xml:"-" json:"observedAt,omitempty" bson:"observedat,omitempty"`
	ReceivedAt                  time.Time   `xml:"-" json:"receivedAt,omitempty" bson:"receivedat,omitempty"`
	ReceiptOrder                string      `xml:"-" json:"receiptOrder,omitempty" bson:"receiptorder,omitempty"`
	ProviderObservedAtWatermark time.Time   `xml:"-" json:"providerObservedAtWatermark,omitempty" bson:"providerobservedatwatermark,omitempty"`
}

var darwinAllocationReceiptOrder atomic.Uint64

func darwinFormationReceiptOrder(receivedAt time.Time) string {
	if receivedAt.IsZero() {
		return ""
	}
	return fmt.Sprintf("%020d", receivedAt.UnixNano())
}

func nextDarwinFormationReceiptOrder(receivedAt time.Time) string {
	if receivedAt.IsZero() {
		return ""
	}
	return fmt.Sprintf("%020d-%020d", receivedAt.UnixNano(), darwinAllocationReceiptOrder.Add(1))
}

type Formation struct {
	FID string `xml:"fid,attr"`

	Coaches []FormationCoach `xml:"coaches>coach"`
}

type FormationCoach struct {
	Number       string `xml:"coachNumber,attr"`
	SeatingClass string `xml:"coachClass,attr"`

	Toilets []FormationCoachToilet `xml:"toilet"`
}

type FormationCoachToilet struct {
	Status string `xml:"coachNumber,attr"`
	Type   string `xml:",chardata"`
}
