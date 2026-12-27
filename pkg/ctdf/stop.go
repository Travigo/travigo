package ctdf

import (
	"io"
	"time"
)

const GBStopIDFormat = "gb-atco-%s"

type Stop struct {
	PrimaryIdentifier string   `groups:"basic,search,search-llm,stop-llm,web-stop-map,web-stop-search,web-stop-summary,web-stop-detail,web-journey,web-planner,web-saved,web-notification" bson:",omitempty"`
	OtherIdentifiers  []string `groups:"basic,search,web-journey" bson:",omitempty"`

	CreationDateTime     time.Time `groups:"detailed" bson:",omitempty"`
	ModificationDateTime time.Time `groups:"detailed" bson:",omitempty"`

	DataSource *DataSourceReference `groups:"detailed,web-stop-detail,web-journey" bson:",omitempty"`

	AlternativeNames      []string               `bson:",omitempty" groups:"detailed"`
	Bearing               string                 `bson:",omitempty" groups:"detailed"`
	PrimaryName           string                 `groups:"basic,search,search-llm,stop-llm,web-stop-map,web-stop-search,web-stop-summary,web-stop-detail,web-journey,web-planner,web-saved,web-notification" bson:",omitempty"`
	Descriptor            string                 `groups:"basic,search,web-stop-map,web-stop-search,web-stop-summary,web-stop-detail,web-planner,web-saved,web-notification" bson:",omitempty"`
	Website               string                 `groups:"detailed" bson:",omitempty"`
	LocationType          string                 `groups:"detailed" bson:",omitempty"`
	PlatformCode          string                 `groups:"basic" bson:",omitempty"` // The public platform/stand label.
	WheelchairBoarding    string                 `groups:"detailed,web-stop-summary,web-stop-detail" bson:",omitempty"`
	Accessibility         *AccessibilityProfile  `groups:"detailed,web-stop-summary,web-stop-detail,web-planner" bson:",omitempty"`
	AccessibilityPathways []AccessibilityPathway `groups:"detailed,web-stop-detail" bson:"accessibilitypathways,omitempty"`
	TransportTypes        []TransportType        `groups:"detailed,search,search-llm,stop-llm,web-stop-summary,web-stop-detail" bson:",omitempty"`

	Timezone string `groups:"basic,web-stop-map,web-stop-search,web-stop-summary,web-stop-detail,web-planner" bson:",omitempty"`

	Location *Location `groups:"basic,stop-llm,web-stop-map,web-stop-summary,web-stop-detail,web-journey" bson:",omitempty"`

	Services []*Service `bson:"-" groups:"basic,search,search-llm,stop-llm,web-stop-map,web-stop-search,web-stop-summary,web-stop-detail,web-saved"`

	Active bool `groups:"basic" bson:",omitempty"`

	Associations []*Association `groups:"detailed" bson:",omitempty"`

	Platforms []*StopPlatform `groups:"detailed,web-stop-detail" bson:",omitempty"`
	Entrances []*StopEntrance `groups:"detailed" bson:",omitempty"`
}

type StopPlatform struct {
	PrimaryIdentifier string `groups:"basic,web-stop-detail"`

	PrimaryName string `groups:"basic,web-stop-detail"`

	Location      *Location             `groups:"detailed,web-stop-detail"`
	Accessibility *AccessibilityProfile `groups:"detailed,web-stop-detail" bson:",omitempty"`
}

type StopEntrance struct {
	PrimaryIdentifier string `groups:"basic"`

	PrimaryName string `groups:"basic"`

	Location *Location `groups:"detailed"`
}

func (stop *Stop) GetPrimaryIdentifier() string {
	return stop.PrimaryIdentifier
}
func (stop *Stop) GetCreationDateTime() time.Time {
	return stop.CreationDateTime
}
func (stop *Stop) SetPrimaryIdentifier(id string) {
	stop.PrimaryIdentifier = id
}
func (stop *Stop) SetOtherIdentifiers(ids []string) {
	stop.OtherIdentifiers = ids
}

func (stop *Stop) GetAllStopIDs() []string {
	allStopIDs := make([]string, 0, 1+len(stop.OtherIdentifiers)+len(stop.Platforms))
	seen := map[string]bool{}

	addStopID := func(stopID string) {
		if stopID == "" || seen[stopID] {
			return
		}
		allStopIDs = append(allStopIDs, stopID)
		seen[stopID] = true
	}

	addStopID(stop.PrimaryIdentifier)
	for _, stopID := range stop.OtherIdentifiers {
		addStopID(stopID)
	}
	for _, platform := range stop.Platforms {
		if platform == nil {
			continue
		}
		addStopID(platform.PrimaryIdentifier)
	}

	return allStopIDs
}

func (stop *Stop) UpdateNameFromServiceOverrides(service *Service) {
	if stop == nil || service == nil {
		return
	}

	for _, stopID := range stop.GetAllStopIDs() {
		if service.StopNameOverrides[stopID] != "" {
			stop.PrimaryName = service.StopNameOverrides[stopID]

			return
		}
	}
}

// Only the source ID contributes to identity. Coordinates and modes can change.
func (stop *Stop) GenerateDeterministicID(writer io.Writer) {
	io.WriteString(writer, stop.PrimaryIdentifier)
}
