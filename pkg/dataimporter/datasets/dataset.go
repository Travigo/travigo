package datasets

import (
	"time"

	"github.com/adjust/rmq/v5"
)

type DataSet struct {
	Identifier    string        `groups:"web-datasource"`
	DataSourceRef string        `json:"-"`
	Format        DataSetFormat `groups:"web-datasource"`

	Provider Provider `groups:"web-datasource"`

	Source               string                `groups:"web-datasource"`
	SourceAuthentication *SourceAuthentication `json:"-"`

	DatasetSize string
	// CommercialRestricted indicates a documented restriction on commercial use.
	CommercialRestricted       bool `yaml:"commercialrestricted,omitempty" json:",omitempty" groups:"web-datasource"`
	RefreshInterval            time.Duration
	ExcludeFromAutomatedImport bool `yaml:"excludeautomatedimport,omitempty"`
	// IgnorePublisherVersion relies on the downloaded file hash instead of
	// the publisher's feed_info.txt version when deciding whether to import.
	IgnorePublisherVersion bool `yaml:"ignorepublisherversion,omitempty" json:"-"`

	UnpackBundle      BundleFormat     `json:"-"`
	SupportedObjects  SupportedObjects `groups:"web-datasource"`
	IgnoreObjects     IgnoreObjects
	ImportDestination ImportDestination `json:"-"`

	CustomConfig map[string]string

	LinkedDataset string

	// GTFSRealtimeRouteAliases maps exact publisher route IDs to the linked static GTFS IDs.
	GTFSRealtimeRouteAliases map[string]string `yaml:"gtfsrealtimeroutealiases,omitempty" json:"-"`

	OperatorAliases  map[string]string  `yaml:"-" json:"-"`
	OperatorMetadata []OperatorMetadata `yaml:"-" json:"-"`

	VehicleDataProvider string

	// Internal only
	Queue *rmq.Queue `json:"-"`
}

type SourceAuthentication struct {
	// Query, Header, Basic, and AuthHeader values point to dot-separated paths
	// in secrets.sops.yaml. HeaderValues contains literal, non-secret headers.
	Query  map[string]string
	Header map[string]string
	// HeaderPrefix is prepended to the SOPS-backed value for a header.
	HeaderPrefix map[string]string `yaml:"headerprefix"`
	// HeaderValues contains literal, non-secret request headers.
	HeaderValues map[string]string `yaml:"headervalues"`
	AuthHeader   string
	Basic        struct {
		Username string
		Password string
	}
	Custom string
}

type DataSetFormat string

const (
	DataSetFormatNaPTAN            DataSetFormat = "gb-naptan"
	DataSetFormatTransXChange                    = "gb-transxchange"
	DataSetFormatTravelineNOC                    = "gb-travelinenoc"
	DataSetFormatCIF                             = "gb-cif"
	DataSetFormatNationalRailTOC                 = "gb-nationalrailtoc"
	DataSetFormatNetworkRailCorpus               = "gb-networkrailcorpus"
	DataSetFormatSiriVM                          = "eu-siri-vm"
	DataSetFormatSiriSX                          = "eu-siri-sx"
	DataSetFormatSiriLite                        = "eu-siri-lite"
	DataSetFormatGTFSSchedule                    = "gtfs-schedule"
	DataSetFormatNetExSchedule                   = "netex"
	DataSetFormatNetExFares                      = "gb-netex-fares"
	DataSetFormatNationalRailFares               = "gb-rsps5045-fares"
	DataSetFormatGTFSRealtime                    = "gtfs-realtime"
	DataSetFormatTfLRouteTracks                  = "gb-tfl-route-tracks"
	DataSetFormatOSMRailTracks                   = "gb-osm-rail-tracks"
)

type Provider struct {
	Name            string `groups:"web-datasource"`
	Website         string `groups:"web-datasource"`
	AttributionText string `yaml:"attributiontext,omitempty" json:",omitempty" groups:"web-datasource"`
}

type BundleFormat string

const (
	BundleFormatNone  BundleFormat = "none"
	BundleFormatZIP                = "zip"
	BundleFormatGZ                 = "gz"
	BundleFormatTarGZ              = "tar.gz"
)

type ImportDestination string

const (
	ImportDestinationDatabase       ImportDestination = "database"
	ImportDestinationRealtimeQueue  ImportDestination = "realtime-queue"
	ImportDestinationSpecificRunner ImportDestination = "specific-runner"
)
