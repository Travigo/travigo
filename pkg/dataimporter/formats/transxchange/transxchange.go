package transxchange

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jinzhu/copier"
	"github.com/paulcager/osgridref"
	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"github.com/travigo/travigo/pkg/dataimporter/journeyblocks"
	"github.com/travigo/travigo/pkg/util"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"

	iso8601 "github.com/senseyeio/duration"
)

const DateTimeFormat = "2006-01-02T15:04:05"
const DateTimeFormatWithTimezoneRegex = ".+[+-]\\d{2}:\\d{2}"
const DateTimeFormatWithTimezone = "2006-01-02T15:04:05-07:00"

var dateTimeFormatWithTimezoneRegex = regexp.MustCompile(DateTimeFormatWithTimezoneRegex)

type TransXChange struct {
	JourneyBlocks        *journeyblocks.Index `xml:"-"`
	FileName             string               `xml:",attr"`
	CreationDateTime     string               `xml:",attr"`
	ModificationDateTime string               `xml:",attr"`

	StopPoints   []*StopPoint
	VehicleTypes []*VehicleType

	Operators              []*Operator
	Routes                 []*Route
	Services               []*Service
	JourneyPatternSections []*JourneyPatternSection
	RouteSections          []*RouteSection
	VehicleJourneys        []*VehicleJourney
	ServicedOrganisations  []*ServicedOrganisation

	SchemaVersion string `xml:",attr"`
}

func (doc *TransXChange) Validate() error {
	if doc.CreationDateTime == "" {
		return errors.New("CreationDateTime must be set")
	}
	if doc.ModificationDateTime == "" {
		return errors.New("ModificationDateTime must be set")
	}
	if !(doc.SchemaVersion == "2.1" || doc.SchemaVersion == "2.4" || doc.SchemaVersion == "2.5" || doc.SchemaVersion == "2.5.2") {
		return errors.New("SchemaVersion must be 2.1, 2.4, 2.5 or 2.5.2")
	}

	return nil
}

func (doc *TransXChange) Import(dataset datasets.DataSet, datasource *ctdf.DataSourceReference) (datasets.DataImportReport, error) {
	datasource.OriginalFormat = "transxchange"
	blocks := doc.JourneyBlocks
	if blocks == nil {
		blocks = &journeyblocks.Index{}
	}

	var transportType ctdf.TransportType
	transportType = ctdf.TransportTypeCoach

	servicesCollection := database.GetCollection("services_raw")
	journeysCollection := database.GetCollection(database.JourneysRawCollectionName)

	// Map the local operator references to globally unique operator codes based on NOC
	operatorLocalMapping := map[string]string{}

	for _, operator := range doc.Operators {
		if operator.NationalOperatorCode == "" {
			continue
		}
		operatorLocalMapping[operator.ID] = fmt.Sprintf(ctdf.OperatorNOCFormat, operator.NationalOperatorCode)
	}

	// Create reference map for JourneyPatternSections
	journeyPatternSectionReferences := map[string]*JourneyPatternSection{}
	for _, journeyPatternSection := range doc.JourneyPatternSections {
		journeyPatternSectionReferences[journeyPatternSection.ID] = journeyPatternSection
	}

	// Create reference map for Routes
	routeReferences := map[string]*Route{}
	for _, route := range doc.Routes {
		routeReferences[route.ID] = route
	}

	// Create reference map for Routes
	routeSectionReferences := map[string]*RouteSection{}
	for _, routeSection := range doc.RouteSections {
		routeSectionReferences[routeSection.ID] = routeSection
	}

	vehicleAccessibility := make(map[string]*ctdf.AccessibilityProfile, len(doc.VehicleTypes))
	for _, vehicleType := range doc.VehicleTypes {
		if vehicleType == nil || vehicleType.ID == "" {
			continue
		}
		if profile := vehicleType.AccessibilityProfile(); profile != nil {
			vehicleAccessibility[vehicleType.ID] = profile
		}
	}
	serviceVehicleAccessibility := make(map[string]*ctdf.AccessibilityProfile, len(doc.Services))
	for _, service := range doc.Services {
		if service != nil && service.Operational.VehicleType != nil {
			if profile := service.Operational.VehicleType.AccessibilityProfile(); profile != nil {
				serviceVehicleAccessibility[service.ServiceCode] = profile
				if service.ID != "" {
					serviceVehicleAccessibility[service.ID] = profile
				}
			}
		}
	}

	// TransXChange route links are shared by many journeys. Store their geometry
	// once and let journey path items reference it, matching the GTFS track model.
	journeyTrackRefs := map[string]string{}
	journeyTrackModels := []mongo.WriteModel{}
	journeyTrackSeen := map[string]bool{}
	flushJourneyTracks := func() error {
		if len(journeyTrackModels) == 0 {
			return nil
		}
		_, err := database.GetCollection("journey_tracks").BulkWrite(context.Background(), journeyTrackModels)
		journeyTrackModels = journeyTrackModels[:0]
		return err
	}
	for _, routeSection := range doc.RouteSections {
		for index := range routeSection.RouteLinks {
			routeLink := &routeSection.RouteLinks[index]
			if journeyTrackSeen[routeLink.ID] {
				continue
			}
			journeyTrackSeen[routeLink.ID] = true
			track := transXChangeRouteLinkTrack(routeLink)
			if len(track) < 2 {
				continue
			}
			trackRef := transXChangeTrackIdentifier(dataset.Identifier, routeLink.ID)
			journeyTrackRefs[routeLink.ID] = trackRef
			now := time.Now()
			journeyTrack := &ctdf.JourneyTrack{
				PrimaryIdentifier:    trackRef,
				Track:                track,
				DataSource:           datasource,
				CreationDateTime:     now,
				ModificationDateTime: now,
			}
			journeyTrackModels = append(journeyTrackModels, mongo.NewUpdateOneModel().
				SetFilter(bson.M{"primaryidentifier": trackRef}).
				SetUpdate(bson.M{"$set": journeyTrack}).
				SetUpsert(true))
			if len(journeyTrackModels) == 500 {
				if err := flushJourneyTracks(); err != nil {
					return datasets.DataImportReport{}, fmt.Errorf("store TransXChange journey tracks: %w", err)
				}
			}
		}
	}
	if err := flushJourneyTracks(); err != nil {
		return datasets.DataImportReport{}, fmt.Errorf("store TransXChange journey tracks: %w", err)
	}

	// Get CTDF services from TransXChange Services & Lines
	log.Info().Msg("Converting & Importing CTDF Services into Mongo")
	var serviceOperations []mongo.WriteModel
	var serviceOperationInsert uint64
	var serviceOperationUpdate uint64

	journeyPatternReferences := map[string]map[string]*JourneyPattern{}
	servicesReferences := map[string]*Service{}

	ignoredServices := map[string]bool{}
	registeredOperators := map[string]string{}

	stopNameOverrides := make(map[string]string, len(doc.StopPoints))
	for _, stopPoint := range doc.StopPoints {
		if stopPoint.CommonName != "" {
			stopNameOverrides[fmt.Sprintf(ctdf.GBStopIDFormat, stopPoint.AtcoCode)] = stopPoint.CommonName
		}
	}
	existingServicesByID, err := preloadTransXChangeServices(context.Background(), servicesCollection, doc, operatorLocalMapping)
	if err != nil {
		return datasets.DataImportReport{}, err
	}

	// There should be so few services (probably just 1) services defined per document that there is no point of batch processing them
	for _, txcService := range doc.Services {
		for _, txcLine := range txcService.Lines {
			// Generate the CTDF Service Record
			operatorRef := operatorLocalMapping[txcService.RegisteredOperatorRef]
			if operatorRef == "" {
				operatorRef = "TRAVIGO:INTERNAL:NOREF"

				// if we cant find the reference and theres only 1 in the operators map then just use that
				// some documents dont use the correct reference in the services
				if len(operatorLocalMapping) == 1 {
					for _, ref := range operatorLocalMapping {
						operatorRef = ref
					}
				}
			}

			registeredOperators[fmt.Sprintf("%s:%s", txcService.ServiceCode, txcLine.ID)] = txcService.RegisteredOperatorRef
			if util.ContainsString(dataset.IgnoreObjects.Services.ByOperator, operatorRef) {
				continue
			}

			serviceIdentifier := fmt.Sprintf("%s:%s:%s", operatorRef, txcService.ServiceCode, txcLine.ID)
			localServiceIdentifier := fmt.Sprintf("%s:%s", txcService.ServiceCode, txcLine.ID)

			servicesReferences[localServiceIdentifier] = txcService

			// Get Creation & Modification date times from either the individual record or the whole document if that doesnt exist
			// Some regex checks to see if it has a timezone
			creationDateTimeString := txcService.CreationDateTime
			if creationDateTimeString == "" && doc.CreationDateTime != "" {
				creationDateTimeString = doc.CreationDateTime
			}
			creationDateTimeFormat := DateTimeFormat
			if dateTimeFormatWithTimezoneRegex.MatchString(creationDateTimeString) {
				creationDateTimeFormat = DateTimeFormatWithTimezone
			}
			creationTime, _ := time.Parse(creationDateTimeFormat, creationDateTimeString)

			modificationDateTimeString := txcService.ModificationDateTime
			if modificationDateTimeString == "" && doc.ModificationDateTime != "" {
				modificationDateTimeString = doc.ModificationDateTime
			}
			modificationDateTimeFormat := DateTimeFormat
			if dateTimeFormatWithTimezoneRegex.MatchString(modificationDateTimeString) {
				modificationDateTimeFormat = DateTimeFormatWithTimezone
			}
			modificationTime, _ := time.Parse(modificationDateTimeFormat, modificationDateTimeString)

			// Generate the routes
			routes := make([]ctdf.Route, 0, len(doc.Routes))
			for _, txcRoute := range doc.Routes {
				routes = append(routes, ctdf.Route{
					Description: txcRoute.Description,
				})
			}

			// Provided transport type is the default fallback one if none is specified in service
			switch strings.ToLower(txcService.Mode) {
			case "underground", "metro":
				transportType = ctdf.TransportTypeMetro
			case "rail":
				transportType = ctdf.TransportTypeRail
			case "boat", "ferry":
				transportType = ctdf.TransportTypeFerry
			case "tram":
				transportType = ctdf.TransportTypeTram
			}

			ctdfService := ctdf.Service{
				PrimaryIdentifier: serviceIdentifier,
				OtherIdentifiers:  []string{},

				DataSource: datasource,

				ServiceName:          txcLine.LineName,
				CreationDateTime:     creationTime,
				ModificationDateTime: modificationTime,

				OperatorRef: operatorRef,

				TransportType: transportType,

				Routes: routes,

				StopNameOverrides: stopNameOverrides,
			}

			// Check if Service end date is before today and skip over it if that is true
			// We get a lot of duplicate documents included in BODS with expired data so this should ignore them
			if txcService.OperatingPeriod.EndDate != "" {
				endDate, err := time.Parse(ctdf.YearMonthDayFormat, txcService.OperatingPeriod.EndDate)

				if err == nil && endDate.Before(time.Now()) {
					ignoredServices[localServiceIdentifier] = true
					continue
				}
			}

			// Add JourneyPatterns into reference map
			journeyPatternReferences[localServiceIdentifier] = map[string]*JourneyPattern{}
			for _, journeyPattern := range txcService.JourneyPatterns {
				journeyPatternReferences[localServiceIdentifier][journeyPattern.ID] = journeyPattern
			}

			// Check if we want to add this service to the list of MongoDB operations
			bsonRep, _ := bson.Marshal(ctdfService)

			existingCtdfService := existingServicesByID[ctdfService.PrimaryIdentifier]

			if existingCtdfService == nil {
				insertModel := mongo.NewInsertOneModel()
				insertModel.SetDocument(bsonRep)

				serviceOperations = append(serviceOperations, insertModel)
				serviceOperationInsert += 1
			} else if existingCtdfService.ModificationDateTime.Before(ctdfService.ModificationDateTime) || existingCtdfService.ModificationDateTime.Year() == 0 || existingCtdfService.DataSource.Timestamp != ctdfService.DataSource.Timestamp {
				updateModel := mongo.NewReplaceOneModel()
				updateModel.SetFilter(bson.M{"primaryidentifier": ctdfService.PrimaryIdentifier})
				updateModel.SetReplacement(bsonRep)

				serviceOperations = append(serviceOperations, updateModel)
				serviceOperationUpdate += 1
			}
		}
	}

	if len(serviceOperations) > 0 {
		_, err := servicesCollection.BulkWrite(context.Background(), serviceOperations, &options.BulkWriteOptions{})
		if err != nil {
			log.Fatal().Err(err).Msg("Failed to bulk write Services")
		}
	}

	log.Info().Msg(" - Written to MongoDB")
	log.Info().Msgf(" - %d inserts", serviceOperationInsert)
	log.Info().Msgf(" - %d updates", serviceOperationUpdate)

	// Get CTDF Journeys from TransXChange VehicleJourneys
	log.Info().Msg("Converting & Importing CTDF Journeys into Mongo")

	// A little cheat for handling frequent services by just duplicating the VehicleJourney record for each frequent run
	// Performance Review [Set H] [PR055] [P1] (batch): Parse errors are ignored and the loop assumes
	// interval.Shift always advances. A zero/invalid interval with end >= departure
	// can append copies forever; valid dense windows also retain all deep copies
	// before conversion starts. Validate times and strictly positive progress, bound
	// occurrences, and stream generated departures through a bounded converter while
	// retaining the intended end-time inclusion and deterministic journey identifiers.
	for _, txcJourney := range doc.VehicleJourneys {
		if txcJourney.Frequency != nil && txcJourney.Frequency.Interval != nil {
			departureTime, _ := time.Parse("15:04:05", txcJourney.DepartureTime)
			endTime, _ := time.Parse("15:04:05", txcJourney.Frequency.EndTime)
			interval, _ := iso8601.ParseISO8601(txcJourney.Frequency.Interval.ScheduledFrequency)

			for newDepartureTime := interval.Shift(departureTime); newDepartureTime.Sub(endTime) <= 0; newDepartureTime = interval.Shift(newDepartureTime) {
				// TODO(high-risk, NOT APPLIED): replace the reflection-based copier.CopyWithOption
				// with a hand-written deep copy. Deferred because the existing call combines
				// IgnoreEmpty:true with DeepCopy:true, and reproducing copier's exact field-by-field
				// semantics by hand is risky: VehicleJourney contains a *Frequency pointer (with a
				// further nested *Interval pointer), nested anonymous structs (Operational), an
				// OperatingProfile value whose ToCTDF uses a pointer receiver and mutates its own
				// slices, and a VehicleJourneyTimingLinks slice that MUST be deep-copied (a shallow
				// `copiedJourney := *txcJourney` would alias the backing array). To apply safely:
				// allocate a fresh VehicleJourney, copy all scalar fields, deep-copy *Frequency and
				// its *Interval, deep-copy the VehicleJourneyTimingLinks slice element-by-element,
				// and copy OperatingProfile, then verify byte-identical bson output against the
				// copier-based version on real BODS data before switching.
				var copiedJourney VehicleJourney
				err := copier.CopyWithOption(&copiedJourney, *txcJourney, copier.Option{IgnoreEmpty: true, DeepCopy: true})

				if err != nil {
					log.Error().Err(err).Msgf("Failed to copy VehicleJourney %s", txcJourney.VehicleJourneyCode)
					continue
				}

				copiedJourney.DepartureTime = newDepartureTime.Format("15:04:05")
				copiedJourney.VehicleJourneyCode = fmt.Sprintf("%s-%s", copiedJourney.VehicleJourneyCode, copiedJourney.DepartureTime)

				doc.VehicleJourneys = append(doc.VehicleJourneys, &copiedJourney)
			}
		}
	}
	existingJourneysByID, err := preloadTransXChangeJourneys(context.Background(), journeysCollection, doc.VehicleJourneys, servicesReferences, operatorLocalMapping)
	if err != nil {
		return datasets.DataImportReport{}, err
	}

	var journeyOperationInsert uint64
	var journeyOperationUpdate uint64
	var journeyEncodingErr error
	var journeyEncodingErrMu sync.Mutex

	// Performance Review [Set O] [PR056] [P2] (batch): CPU-count partitioning bounds goroutines,
	// but aggregate worker BSON buffers can grow with the whole document. NumCPU ignores
	// --max-cpus/GOMAXPROCS; empty input produces floating-point NaN before conversion
	// to numBatches. Handle empty input, then use configurable workers and count/byte-
	// bounded write batches with shared cancellation/error propagation. Measure peak
	// heap and MongoDB pressure before increasing workers, preserving same-key order.
	maxBatchSize := int(math.Ceil(float64(len(doc.VehicleJourneys)) / float64(runtime.NumCPU())))
	numBatches := int(math.Ceil(float64(len(doc.VehicleJourneys)) / float64(maxBatchSize)))

	processingGroup := sync.WaitGroup{}
	processingGroup.Add(numBatches)

	for i := 0; i < numBatches; i++ {
		lower := maxBatchSize * i
		upper := maxBatchSize * (i + 1)

		if upper > len(doc.VehicleJourneys) {
			upper = len(doc.VehicleJourneys)
		}

		batchSlice := doc.VehicleJourneys[lower:upper]

		go func(vehicleJourneys []*VehicleJourney) {
			var stopOperations []mongo.WriteModel
			var localOperationInsert uint64
			var localOperationUpdate uint64

			for _, txcJourney := range vehicleJourneys {
				serviceRef := fmt.Sprintf("%s:%s", txcJourney.ServiceRef, txcJourney.LineRef)
				service := servicesReferences[serviceRef]

				operatorID := txcJourney.OperatorRef
				if operatorID == "" {
					operatorID = registeredOperators[serviceRef]
				}
				operatorRef := transXChangeOperatorRef(operatorLocalMapping, operatorID)
				if service == nil || ignoredServices[serviceRef] || operatorID == "" || util.ContainsString(dataset.IgnoreObjects.Journeys.ByOperator, operatorRef) {
					if operatorRef == "TRAVIGO:INTERNAL:NOREF" {
						operatorRef = ""
					}
					blocks.Reject(operatorRef, txcJourney.Operational.Block.BlockNumber)
					continue
				}
				if operatorRef == "TRAVIGO:INTERNAL:NOREF" {
					blocks.Reject("", txcJourney.Operational.Block.BlockNumber)
				}

				journeyPattern := journeyPatternReferences[serviceRef][txcJourney.JourneyPatternRef]
				if journeyPattern == nil {
					blocks.Reject(operatorRef, txcJourney.Operational.Block.BlockNumber)
					log.Error().Msgf("Failed to find referenced journeyPattern %s in vehicle journey %s", txcJourney.JourneyPatternRef, txcJourney.VehicleJourneyCode)
					continue
				}

				journeyPatternSection := journeyPatternSectionReferences[journeyPattern.JourneyPatternSectionRefs]
				if journeyPatternSection == nil {
					blocks.Reject(operatorRef, txcJourney.Operational.Block.BlockNumber)
					log.Error().Msgf("Failed to find referenced journeyPatternSection %s for journeyPattern %s in vehicle journey %s", journeyPattern.JourneyPatternSectionRefs, txcJourney.JourneyPatternRef, txcJourney.VehicleJourneyCode)
					continue
				}

				route := routeReferences[journeyPattern.RouteRef]
				if route == nil {
					blocks.Reject(operatorRef, txcJourney.Operational.Block.BlockNumber)
					log.Error().Msgf("Failed to find referenced route %s in vehicle journey %s", journeyPattern.RouteRef, txcJourney.VehicleJourneyCode)
					continue
				}

				// A Route can have many RouteSectionRefs
				// Create an array of references to all the RouteSections for iterating over later
				routeSections := make([]*RouteSection, 0, len(route.RouteSectionRef))

				for _, routeSectionRef := range route.RouteSectionRef {
					routeSection := routeSectionReferences[routeSectionRef]
					if routeSection == nil {
						blocks.Reject(operatorRef, txcJourney.Operational.Block.BlockNumber)
						log.Error().Msgf("Failed to find referenced routeSection %s for route %s in vehicle journey %s", route.RouteSectionRef, journeyPattern.RouteRef, txcJourney.VehicleJourneyCode)
						continue
					}
					routeSections = append(routeSections, routeSection)
				}

				if len(routeSections) == 0 {
					blocks.Reject(operatorRef, txcJourney.Operational.Block.BlockNumber)
					log.Error().Msgf("Failed to find any referenced routeSections for route %s in vehicle journey %s", journeyPattern.RouteRef, txcJourney.VehicleJourneyCode)
					continue
				}

				// Performance Review [Set F] [PR057] [P2] (batch): Every departure rebuilds the route
				// section/link index and reparses shared link durations while constructing
				// its path. Precompute immutable templates per referenced route/pattern,
				// including parsed base timings and track refs, then apply journey-specific
				// overrides to fresh path items. Preserve duplicate-link precedence and
				// keep mutable times/activities out of shared worker state.
				routeLinkReferences := make(map[string]*RouteLink)
				for _, routeSection := range routeSections {
					for i := range routeSection.RouteLinks {
						routeLink := &routeSection.RouteLinks[i]
						if _, exists := routeLinkReferences[routeLink.ID]; !exists {
							routeLinkReferences[routeLink.ID] = routeLink
						}
					}
				}

				departureTime, _ := time.Parse("15:04:05", txcJourney.DepartureTime)

				// Calculate availability from OperatingProfiles
				var availability *ctdf.Availability

				if service.OperatingProfile.XMLValue != "" {
					serviceAvailability, err := service.OperatingProfile.ToCTDF(doc.ServicedOrganisations)
					if err != nil {
						blocks.Reject(operatorRef, txcJourney.Operational.Block.BlockNumber)
						log.Error().Err(err).Msgf("Error parsing availability for vehicle journey %s", txcJourney.VehicleJourneyCode)
					} else {
						availability = serviceAvailability
					}
				}

				if journeyPattern.OperatingProfile.XMLValue != "" {
					journeyPatternAvailability, err := journeyPattern.OperatingProfile.ToCTDF(doc.ServicedOrganisations)
					if err != nil {
						blocks.Reject(operatorRef, txcJourney.Operational.Block.BlockNumber)
						log.Error().Err(err).Msgf("Error parsing availability for vehicle journey %s", txcJourney.VehicleJourneyCode)
					} else {
						availability = journeyPatternAvailability
					}
				}

				if txcJourney.OperatingProfile.XMLValue != "" {
					journeyAvailability, err := txcJourney.OperatingProfile.ToCTDF(doc.ServicedOrganisations)
					if err != nil {
						blocks.Reject(operatorRef, txcJourney.Operational.Block.BlockNumber)
						log.Error().Err(err).Msgf("Error parsing availability for vehicle journey %s", txcJourney.VehicleJourneyCode)
					} else {
						availability = journeyAvailability
					}
				}

				//Append to Availability Condition based on OperatingPeriod
				// Add if either StartDate or EndDate exists (it can be open ended)
				// If availability doesnt already exist then dont bother as we don't care for this journey at the moment
				if availability != nil && !(service.OperatingPeriod.StartDate == "" && service.OperatingPeriod.EndDate == "") {
					availability.Condition = append(availability.Condition, ctdf.AvailabilityRule{
						Type:  ctdf.AvailabilityDateRange,
						Value: fmt.Sprintf("%s:%s", service.OperatingPeriod.StartDate, service.OperatingPeriod.EndDate),
					})
				}

				if availability == nil || (len(availability.Match) == 0 && len(availability.MatchSecondary) == 0) {
					log.Error().Msgf("Vehicle journey %s has a nil availability", txcJourney.VehicleJourneyCode)
				}

				// Get Creation & Modification date times from either the individual record or the whole document if that doesnt exist
				// Some regex checks to see if it has a timezone
				creationDateTimeString := txcJourney.CreationDateTime
				if creationDateTimeString == "" && doc.CreationDateTime != "" {
					creationDateTimeString = doc.CreationDateTime
				}
				creationDateTimeFormat := DateTimeFormat
				if dateTimeFormatWithTimezoneRegex.MatchString(creationDateTimeString) {
					creationDateTimeFormat = DateTimeFormatWithTimezone
				}
				creationTime, _ := time.Parse(creationDateTimeFormat, creationDateTimeString)

				modificationDateTimeString := txcJourney.ModificationDateTime
				if modificationDateTimeString == "" && doc.ModificationDateTime != "" {
					modificationDateTimeString = doc.ModificationDateTime
				}
				modificationDateTimeFormat := DateTimeFormat
				if dateTimeFormatWithTimezoneRegex.MatchString(modificationDateTimeString) {
					modificationDateTimeFormat = DateTimeFormatWithTimezone
				}
				modificationTime, _ := time.Parse(modificationDateTimeFormat, modificationDateTimeString)

				destinationDisplay := journeyPattern.DestinationDisplay
				if txcJourney.DestinationDisplay != "" {
					destinationDisplay = txcJourney.DestinationDisplay
				}

				// Create CTDF Journey record
				ctdfJourney := ctdf.Journey{
					PrimaryIdentifier: fmt.Sprintf("%s:%s:%s:%s:%s", operatorRef, serviceRef, txcJourney.VehicleJourneyCode, txcJourney.JourneyPatternRef, txcJourney.Operational.TicketMachine.JourneyCode),
					OtherIdentifiers: map[string]string{
						"PrivateCode":        txcJourney.PrivateCode,
						"JourneyCode":        txcJourney.VehicleJourneyCode,
						"VehicleJourneyCode": txcJourney.VehicleJourneyCode,
					},

					CreationDateTime:     creationTime,
					ModificationDateTime: modificationTime,

					DataSource: datasource,

					ServiceRef:         fmt.Sprintf("%s:%s", operatorRef, serviceRef),
					OperatorRef:        operatorRef,
					Direction:          txcJourney.Direction,
					DepartureTime:      departureTime,
					DepartureTimezone:  "Europe/London",
					DestinationDisplay: destinationDisplay,

					Availability: availability,
				}
				profile := txcJourney.Operational.VehicleType.AccessibilityProfile()
				if profile == nil {
					profile = vehicleAccessibility[txcJourney.VehicleTypeRef]
				}
				if profile == nil {
					profile = serviceVehicleAccessibility[txcJourney.ServiceRef]
				}
				if profile != nil {
					ctdfJourney.Accessibility = profile
				}

				// Get the vehicle journey reference code
				if txcJourney.Operational.TicketMachine.JourneyCode != "" {
					ctdfJourney.OtherIdentifiers["TicketMachineJourneyCode"] = txcJourney.Operational.TicketMachine.JourneyCode
					ctdfJourney.RealtimeIdentifiers = map[string]string{
						"TicketMachineJourneyCodeNormalized": ctdf.NormalizeTicketMachineJourneyCode(txcJourney.Operational.TicketMachine.JourneyCode),
					}
				}
				// Get the vehicle block number code
				if txcJourney.Operational.Block.BlockNumber != "" {
					ctdfJourney.OtherIdentifiers["BlockNumber"] = txcJourney.Operational.Block.BlockNumber
				}

				timeCursor, _ := time.Parse("15:04:05", txcJourney.DepartureTime)

				// Create CTDF Journey path based on TXC VehicleJourney referenced JourneyPatternSection
				path := make([]*ctdf.JourneyPathItem, 0, len(journeyPatternSection.JourneyPatternTimingLinks))
				for _, journeyPatternTimingLink := range journeyPatternSection.JourneyPatternTimingLinks {
					vehicleJourneyTimingLink := txcJourney.GetVehicleJourneyTimingLinkByJourneyPatternTimingLinkRef(journeyPatternTimingLink.ID)

					// Search for the RouteLink in the many RouteSections assigned with the Route
					routeLink := routeLinkReferences[journeyPatternTimingLink.RouteLinkRef]

					if routeLink == nil {
						blocks.Reject(operatorRef, txcJourney.Operational.Block.BlockNumber)
						log.Error().Msgf("Failed to find referenced routeLink %s for JPTL %s in vehicle journey %s", journeyPatternTimingLink.RouteLinkRef, journeyPatternTimingLink.ID, txcJourney.VehicleJourneyCode)
						continue
					}

					runTime := journeyPatternTimingLink.RunTime

					if vehicleJourneyTimingLink != nil && vehicleJourneyTimingLink.RunTime != "" {
						runTime = vehicleJourneyTimingLink.RunTime
					}

					// Calculate timings
					originArrivalTime := timeCursor

					// Add on any wait times
					var originWaitTime iso8601.Duration

					if journeyPatternTimingLink.From.WaitTime != "" {
						originWaitTime, _ = iso8601.ParseISO8601(journeyPatternTimingLink.From.WaitTime)
					}
					if vehicleJourneyTimingLink != nil && vehicleJourneyTimingLink.From.WaitTime != "" {
						originWaitTime, _ = iso8601.ParseISO8601(vehicleJourneyTimingLink.From.WaitTime)
					}

					timeCursor = originWaitTime.Shift(timeCursor)

					originDepartureTime := timeCursor

					travelTime, _ := iso8601.ParseISO8601(runTime)
					destinationArrivalTime := travelTime.Shift(originDepartureTime)
					timeCursor = destinationArrivalTime

					// Calculate the destination display at this stop
					destinationDisplay := journeyPattern.DestinationDisplay
					if txcJourney.DestinationDisplay != "" {
						destinationDisplay = txcJourney.DestinationDisplay
					}
					if journeyPatternTimingLink.From.DynamicDestinationDisplay != "" {
						destinationDisplay = journeyPatternTimingLink.From.DynamicDestinationDisplay
					}
					if vehicleJourneyTimingLink != nil && vehicleJourneyTimingLink.From.DynamicDestinationDisplay != "" {
						destinationDisplay = vehicleJourneyTimingLink.From.DynamicDestinationDisplay
					}

					// Get the activities at this stop (eg. pickup, setdown, both)
					var originActivity []ctdf.JourneyPathItemActivity
					var destinationActivity []ctdf.JourneyPathItemActivity

					txcFromActivity := "pickUpAndSetDown"
					txcToActivity := "pickUpAndSetDown"

					if journeyPatternTimingLink.From.Activity != "" {
						txcFromActivity = journeyPatternTimingLink.From.Activity
					}
					if vehicleJourneyTimingLink != nil && vehicleJourneyTimingLink.From.Activity != "" {
						txcFromActivity = vehicleJourneyTimingLink.From.Activity
					}
					if journeyPatternTimingLink.To.Activity != "" {
						txcToActivity = journeyPatternTimingLink.To.Activity
					}
					if vehicleJourneyTimingLink != nil && vehicleJourneyTimingLink.To.Activity != "" {
						txcToActivity = vehicleJourneyTimingLink.To.Activity
					}

					if txcFromActivity == "pickUpAndSetDown" {
						originActivity = []ctdf.JourneyPathItemActivity{ctdf.JourneyPathItemActivityPickup, ctdf.JourneyPathItemActivitySetdown}
					}
					if txcFromActivity == "pickUp" {
						originActivity = []ctdf.JourneyPathItemActivity{ctdf.JourneyPathItemActivityPickup}
					}
					if txcFromActivity == "setDown" {
						originActivity = []ctdf.JourneyPathItemActivity{ctdf.JourneyPathItemActivitySetdown}
					}
					if txcFromActivity == "pass" {
						originActivity = []ctdf.JourneyPathItemActivity{ctdf.JourneyPathItemActivityPass}
					}

					if txcToActivity == "pickUpAndSetDown" {
						destinationActivity = []ctdf.JourneyPathItemActivity{ctdf.JourneyPathItemActivityPickup, ctdf.JourneyPathItemActivitySetdown}
					}
					if txcToActivity == "pickUp" {
						destinationActivity = []ctdf.JourneyPathItemActivity{ctdf.JourneyPathItemActivityPickup}
					}
					if txcToActivity == "setDown" {
						destinationActivity = []ctdf.JourneyPathItemActivity{ctdf.JourneyPathItemActivitySetdown}
					}
					if txcToActivity == "pass" {
						destinationActivity = []ctdf.JourneyPathItemActivity{ctdf.JourneyPathItemActivityPass}
					}

					originFareStageNumber := journeyPatternTimingLink.From.FareStageNumber
					destinationFareStageNumber := journeyPatternTimingLink.To.FareStageNumber
					if vehicleJourneyTimingLink != nil {
						if vehicleJourneyTimingLink.From.FareStageNumber != "" {
							originFareStageNumber = vehicleJourneyTimingLink.From.FareStageNumber
						}
						if vehicleJourneyTimingLink.To.FareStageNumber != "" {
							destinationFareStageNumber = vehicleJourneyTimingLink.To.FareStageNumber
						}
					}

					pathItem := ctdf.JourneyPathItem{
						OriginStopRef:      fmt.Sprintf(ctdf.GBStopIDFormat, journeyPatternTimingLink.From.StopPointRef),
						DestinationStopRef: fmt.Sprintf(ctdf.GBStopIDFormat, journeyPatternTimingLink.To.StopPointRef),
						OriginFareLocationRef: ctdf.FareLocationIdentifier(
							dataset.Identifier, ctdf.FareLocationTypeStage, originFareStageNumber),
						DestinationFareLocationRef: ctdf.FareLocationIdentifier(
							dataset.Identifier, ctdf.FareLocationTypeStage, destinationFareStageNumber),

						Distance: routeLink.Distance,

						OriginArrivalTime:   originArrivalTime,
						OriginDepartureTime: originDepartureTime,

						DestinationArrivalTime: destinationArrivalTime,

						DestinationDisplay: destinationDisplay,

						OriginActivity:      originActivity,
						DestinationActivity: destinationActivity,

						TrackRef: journeyTrackRefs[routeLink.ID],
					}

					path = append(path, &pathItem)
				}

				if len(path) == 0 {
					log.Error().Msgf("Journey %s has a nil path", ctdfJourney.PrimaryIdentifier)
				}
				if err := ctdfJourney.SetLegs(path); err != nil {
					journeyEncodingErrMu.Lock()
					if journeyEncodingErr == nil {
						journeyEncodingErr = fmt.Errorf("build TransXChange calls for journey %s: %w", ctdfJourney.PrimaryIdentifier, err)
					}
					journeyEncodingErrMu.Unlock()
					continue
				}
				if err := ctdfJourney.ValidatePath(); err != nil {
					journeyEncodingErrMu.Lock()
					if journeyEncodingErr == nil {
						journeyEncodingErr = fmt.Errorf("validate TransXChange journey %s: %w", ctdfJourney.PrimaryIdentifier, err)
					}
					journeyEncodingErrMu.Unlock()
					continue
				}

				if txcJourney.Frequency != nil {
					// A frequency template does not identify the individual vehicle rotations.
					blocks.Reject(operatorRef, txcJourney.Operational.Block.BlockNumber)
				} else {
					blocks.Add(&ctdfJourney)
				}
				bsonRep, err := bson.Marshal(&ctdfJourney)
				if err != nil {
					journeyEncodingErrMu.Lock()
					if journeyEncodingErr == nil {
						journeyEncodingErr = fmt.Errorf("encode TransXChange journey %s: %w", ctdfJourney.PrimaryIdentifier, err)
					}
					journeyEncodingErrMu.Unlock()
					continue
				}

				existingCtdfJourney := existingJourneysByID[ctdfJourney.PrimaryIdentifier]

				if existingCtdfJourney == nil {
					insertModel := mongo.NewInsertOneModel()
					insertModel.SetDocument(bsonRep)

					stopOperations = append(stopOperations, insertModel)
					localOperationInsert += 1
				} else if existingCtdfJourney.ModificationDateTime.Before(ctdfJourney.ModificationDateTime) || existingCtdfJourney.ModificationDateTime.Year() == 0 || existingCtdfJourney.DataSource.Timestamp != ctdfJourney.DataSource.Timestamp {
					// Performance Review [Set O] [PR058] [P2] (batch): A new run timestamp forces full BSON
					// replacement for reimported journeys with an older generation even when their
					// source content is unchanged; services use the same condition. A changed bundle
					// therefore rewrites unchanged members too. Track content/version separately from
					// last-seen generation, updating only the marker for unchanged records; preserve
					// cleanup membership and deterministic handling of duplicate files.
					updateModel := mongo.NewReplaceOneModel()
					updateModel.SetFilter(bson.M{"primaryidentifier": ctdfJourney.PrimaryIdentifier})
					updateModel.SetReplacement(bsonRep)

					stopOperations = append(stopOperations, updateModel)
					localOperationUpdate += 1
				}
			}

			atomic.AddUint64(&journeyOperationInsert, localOperationInsert)
			atomic.AddUint64(&journeyOperationUpdate, localOperationUpdate)

			if len(stopOperations) > 0 {
				_, err := journeysCollection.BulkWrite(context.Background(), stopOperations, &options.BulkWriteOptions{})
				if err != nil {
					log.Fatal().Err(err).Msg("Failed to bulk write Journeys")
				}
			}

			processingGroup.Done()
		}(batchSlice)
	}

	processingGroup.Wait()
	if journeyEncodingErr != nil {
		return datasets.DataImportReport{}, journeyEncodingErr
	}

	log.Info().Msg(" - Written to MongoDB")
	log.Info().Msgf(" - %d inserts", journeyOperationInsert)
	log.Info().Msgf(" - %d updates", journeyOperationUpdate)

	if doc.JourneyBlocks == nil {
		if err := blocks.Store(datasource); err != nil {
			return datasets.DataImportReport{}, err
		}
	}
	log.Info().Msgf("Successfully imported into MongoDB")

	return datasets.DataImportReport{
		ImportedJourneys: int(journeyOperationInsert + journeyOperationUpdate),
		ImportedServices: int(serviceOperationInsert + serviceOperationUpdate),
	}, nil
}

func transXChangeTrackIdentifier(datasetID string, routeLinkID string) string {
	// Performance Review [Set H] [PR059] [P1] (batch): Bundle members share datasetID, but can reuse
	// a local route-link ID for different geometry. Two files with RL1 then upsert
	// the same key, redirecting earlier journeys to the later file's track. Scope
	// identifiers to a stable document/route identity or validated geometry hash;
	// deduplicate only equivalent tracks and preserve shared-reference cleanup.
	hash := sha256.Sum256([]byte(routeLinkID))
	return fmt.Sprintf("%s-journey-track-%x", datasetID, hash)
}

func transXChangeRouteLinkTrack(routeLink *RouteLink) []ctdf.Location {
	track := make([]ctdf.Location, 0, len(routeLink.Track))
	for _, point := range routeLink.Track {
		// TransXChange permits WGS84 coordinates, translated coordinates, or
		// British National Grid coordinates for the same mapping point.
		longitude := point.Longitude
		latitude := point.Latitude
		if longitude == 0 && point.Translation.Longitude != 0 {
			longitude = point.Translation.Longitude
		}
		if latitude == 0 && point.Translation.Latitude != 0 {
			latitude = point.Translation.Latitude
		}
		if longitude == 0 && latitude == 0 && point.Easting != "" && point.Northing != "" {
			if gridRef, err := osgridref.ParseOsGridRef(fmt.Sprintf("%s,%s", point.Easting, point.Northing)); err == nil {
				latitude, longitude = gridRef.ToLatLon()
			}
		}
		if longitude == 0 && latitude == 0 && point.Translation.Easting != "" && point.Translation.Northing != "" {
			if gridRef, err := osgridref.ParseOsGridRef(fmt.Sprintf("%s,%s", point.Translation.Easting, point.Translation.Northing)); err == nil {
				latitude, longitude = gridRef.ToLatLon()
			}
		}
		track = append(track, ctdf.Location{Type: "Point", Coordinates: []float64{longitude, latitude}})
	}
	return track
}

func preloadTransXChangeServices(ctx context.Context, collection *mongo.Collection, doc *TransXChange, operatorLocalMapping map[string]string) (map[string]*ctdf.Service, error) {
	identifiers := []string{}
	for _, service := range doc.Services {
		operatorRef := transXChangeOperatorRef(operatorLocalMapping, service.RegisteredOperatorRef)
		for _, line := range service.Lines {
			identifiers = append(identifiers, fmt.Sprintf("%s:%s:%s", operatorRef, service.ServiceCode, line.ID))
		}
	}

	return loadExistingTransXChangeRecords[ctdf.Service](ctx, collection, identifiers)
}

func preloadTransXChangeJourneys(ctx context.Context, collection *mongo.Collection, vehicleJourneys []*VehicleJourney, services map[string]*Service, operatorLocalMapping map[string]string) (map[string]*ctdf.Journey, error) {
	identifiers := []string{}
	for _, vehicleJourney := range vehicleJourneys {
		serviceRef := fmt.Sprintf("%s:%s", vehicleJourney.ServiceRef, vehicleJourney.LineRef)
		service := services[serviceRef]
		if service == nil {
			continue
		}

		operatorReference := vehicleJourney.OperatorRef
		if operatorReference == "" {
			operatorReference = service.RegisteredOperatorRef
		}
		operatorRef := transXChangeOperatorRef(operatorLocalMapping, operatorReference)
		identifiers = append(identifiers, fmt.Sprintf("%s:%s:%s:%s:%s", operatorRef, serviceRef, vehicleJourney.VehicleJourneyCode, vehicleJourney.JourneyPatternRef, vehicleJourney.Operational.TicketMachine.JourneyCode))
	}

	return loadExistingTransXChangeRecords[ctdf.Journey](ctx, collection, identifiers)
}

func transXChangeOperatorRef(operatorLocalMapping map[string]string, operatorReference string) string {
	operatorRef := operatorLocalMapping[operatorReference]
	if operatorRef != "" {
		return operatorRef
	}
	if len(operatorLocalMapping) == 1 {
		for _, mappedOperatorRef := range operatorLocalMapping {
			return mappedOperatorRef
		}
	}
	return "TRAVIGO:INTERNAL:NOREF"
}

func loadExistingTransXChangeRecords[T ctdf.Service | ctdf.Journey](ctx context.Context, collection *mongo.Collection, identifiers []string) (map[string]*T, error) {
	// Performance Review [Set F] [PR060] [P2] (batch): This loads full existing journeys, including
	// paths/availability, although callers only compare ID, modification time and
	// datasource timestamp. It also sends all identifiers in one $in and retains
	// every decoded record alongside expanded input/new BSON. Project comparison
	// metadata, chunk identifier queries, and process bounded groups; consider atomic
	// upserts with version checks instead of a separate existence read where possible.
	uniqueIdentifiers := map[string]struct{}{}
	for _, identifier := range identifiers {
		if identifier != "" {
			uniqueIdentifiers[identifier] = struct{}{}
		}
	}
	if len(uniqueIdentifiers) == 0 {
		return map[string]*T{}, nil
	}

	queryIdentifiers := make([]string, 0, len(uniqueIdentifiers))
	for identifier := range uniqueIdentifiers {
		queryIdentifiers = append(queryIdentifiers, identifier)
	}
	cursor, err := collection.Find(ctx,
		bson.M{"primaryidentifier": bson.M{"$in": queryIdentifiers}},
		options.Find().SetProjection(bson.M{
			"primaryidentifier":    1,
			"modificationdatetime": 1,
			"datasource.timestamp": 1,
		}),
	)
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)

	recordsByID := make(map[string]*T, len(queryIdentifiers))
	for cursor.Next(ctx) {
		record := new(T)
		if err := cursor.Decode(record); err != nil {
			return nil, err
		}

		var identifier string
		switch value := any(record).(type) {
		case *ctdf.Service:
			identifier = value.PrimaryIdentifier
		case *ctdf.Journey:
			identifier = value.PrimaryIdentifier
		}
		recordsByID[identifier] = record
	}
	return recordsByID, cursor.Err()
}
