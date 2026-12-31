package cif

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"github.com/travigo/travigo/pkg/dataimporter/formats"
	"github.com/travigo/travigo/pkg/railclasses"
	"github.com/travigo/travigo/pkg/util"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

var stopTIPLOCCache = map[string]*ctdf.Stop{}
var missingStopTIPLOCCache = map[string]struct{}{}
var daysOfWeek = []string{"Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday", "Sunday"}
var failedStops []string

type CommonInterfaceFormat struct {
	TrainDefinitionSets []*TrainDefinitionSet
	Associations        []Association

	PhysicalStations []PhysicalStation
	StationAliases   []StationAlias

	TIPLOCToCrsMap map[string]string
}

type Association struct {
	TransactionType     string
	BaseUID             string
	AssocUID            string
	AssocStartDate      string
	AssocEndDate        string
	AssocDays           string
	AssocCat            string
	AssocDateInd        string
	AssocLocation       string
	BaseLocationSuffix  string
	AssocLocationSuffix string
	DiagramType         string
	AssociationType     string
	STPIndicator        string
}

func (c *CommonInterfaceFormat) ParseFile(reader io.Reader) error {
	return formats.ReadZIP(reader, c.parseArchive)
}

func (c *CommonInterfaceFormat) parseArchive(archive *zip.Reader) error {
	for _, zipFile := range archive.File {

		fileExtension := filepath.Ext(zipFile.Name)
		if fileExtension != ".MCA" && fileExtension != ".MSN" {
			continue
		}
		file, err := zipFile.Open()
		if err != nil {
			return err
		}
		switch fileExtension {
		case ".MCA":
			log.Info().Str("file", zipFile.Name).Msgf("Parsing Full Basic Timetable Detail")
			err = c.ParseMCA(file)
			log.Info().
				Int("schedules", len(c.TrainDefinitionSets)).
				Int("associations", len(c.Associations)).
				Msgf("Parsed Full Basic Timetable Detail")
		case ".MSN":
			log.Info().Str("file", zipFile.Name).Msgf("Parsing Master Station Names")
			err = c.ParseMSN(file)
			log.Info().
				Int("stations", len(c.PhysicalStations)).
				Int("aliases", len(c.StationAliases)).
				Msgf("Parsed Master Station Names")
		}
		if err = errors.Join(err, file.Close()); err != nil {
			return fmt.Errorf("parse %s: %w", zipFile.Name, err)
		}
	}
	if len(c.TrainDefinitionSets) == 0 {
		return errors.New("empty CIF timetable")
	}
	c.TIPLOCToCrsMap = map[string]string{}
	for _, station := range c.PhysicalStations {
		c.TIPLOCToCrsMap[station.TIPLOCCode] = station.CRSCode
	}

	return nil
}

func (c *CommonInterfaceFormat) ConvertToCTDF() []*ctdf.Journey {
	stopTIPLOCCache = map[string]*ctdf.Stop{}
	missingStopTIPLOCCache = map[string]struct{}{}
	failedStops = nil
	if err := c.preloadTIPLOCStops(context.Background()); err != nil {
		log.Warn().Err(err).Msg("Failed to preload CIF TIPLOC stops")
	}

	journeys := map[string]*ctdf.Journey{}
	journeysTrainUIDOnly := map[string][]*ctdf.Journey{}

	for _, trainDef := range c.TrainDefinitionSets {
		basicJourneyID := fmt.Sprintf("gb-rail-%s:%s", trainDef.BasicSchedule.TrainUID, trainDef.BasicSchedule.DateRunsFrom)
		journeyID := fmt.Sprintf("gb-rail-%s:%s:%s", trainDef.BasicSchedule.TrainUID, trainDef.BasicSchedule.DateRunsFrom, trainDef.BasicSchedule.STPIndicator)

		// Create whole new journeys
		if trainDef.BasicSchedule.TransactionType == "N" && (trainDef.BasicSchedule.STPIndicator == "P" || trainDef.BasicSchedule.STPIndicator == "N") {
			// Only care about relevant passenger trains
			if !IsValidPassengerJourney(trainDef.BasicSchedule.TrainCategory, trainDef.BasicScheduleExtraDetails.ATOCCode) {
				continue
			}
			journeys[basicJourneyID] = c.CreateJourneyFromTraindef(journeyID, trainDef)

			journeysTrainUIDOnly[trainDef.BasicSchedule.TrainUID] = append(journeysTrainUIDOnly[trainDef.BasicSchedule.TrainUID], journeys[basicJourneyID])
		} else if trainDef.BasicSchedule.TransactionType == "N" && trainDef.BasicSchedule.STPIndicator == "C" {
			// Handle a cancelation

			for _, journey := range journeysTrainUIDOnly[trainDef.BasicSchedule.TrainUID] {
				dateRunsFrom, _ := time.Parse("060102", trainDef.BasicSchedule.DateRunsFrom)
				dateRunsTo, _ := time.Parse("060102", trainDef.BasicSchedule.DateRunsTo)

				journey.Availability.Exclude = append(journey.Availability.Exclude, ctdf.AvailabilityRule{
					Type:  ctdf.AvailabilityDateRange,
					Value: fmt.Sprintf("%s:%s", dateRunsFrom.Format("2006-01-02"), dateRunsTo.Format("2006-01-02")),
				})
			}
		} else if trainDef.BasicSchedule.TransactionType == "N" && trainDef.BasicSchedule.STPIndicator == "O" {
			// Only care about relevant passenger trains
			if !IsValidPassengerJourney(trainDef.BasicSchedule.TrainCategory, trainDef.BasicScheduleExtraDetails.ATOCCode) {
				continue
			}

			// Handle an overlay
			// Do this by excluding the date range on the original journey and then creating a new one with the overlay
			for _, journey := range journeysTrainUIDOnly[trainDef.BasicSchedule.TrainUID] {
				dateRunsFrom, _ := time.Parse("060102", trainDef.BasicSchedule.DateRunsFrom)
				dateRunsTo, _ := time.Parse("060102", trainDef.BasicSchedule.DateRunsTo)

				journey.Availability.Exclude = append(journey.Availability.Exclude, ctdf.AvailabilityRule{
					Type:        ctdf.AvailabilityDateRange,
					Value:       fmt.Sprintf("%s:%s", dateRunsFrom.Format("2006-01-02"), dateRunsTo.Format("2006-01-02")),
					Description: fmt.Sprintf("Overlay with %s", journeyID),
				})
			}

			journeys[journeyID] = c.CreateJourneyFromTraindef(journeyID, trainDef)
			journeysTrainUIDOnly[trainDef.BasicSchedule.TrainUID] = append(journeysTrainUIDOnly[trainDef.BasicSchedule.TrainUID], journeys[journeyID])
		} else {
			log.Error().
				Str("transactiontype", trainDef.BasicSchedule.TransactionType).
				Str("stp", trainDef.BasicSchedule.STPIndicator).
				Str("trainuid", trainDef.BasicSchedule.TrainUID).
				Msg("Unhandled transaction/stp combination")
		}
	}

	failedStops = util.RemoveDuplicateStrings(failedStops, []string{})
	log.Error().Interface("tiplocs", failedStops).Msg("Could not find Tiplocs")

	var journeysArray []*ctdf.Journey

	for _, journey := range journeys {
		// Skip zero path journeys
		if journey.LegCount() == 0 {
			continue
		}
		journeysArray = append(journeysArray, journey)
		// pretty.Println(journey.Availability)
	}

	return journeysArray
}

func (c *CommonInterfaceFormat) Import(dataset datasets.DataSet, datasource *ctdf.DataSourceReference) (datasets.DataImportReport, error) {
	if !dataset.SupportedObjects.Journeys {
		return datasets.DataImportReport{}, errors.New("This format requires journeys to be enabled")
	}
	log.Info().Msg("Converting to CTDF")

	journeys := c.ConvertToCTDF()
	c.TrainDefinitionSets = nil

	log.Info().Msgf(" - %d Journeys", len(journeys))
	var snapshotVersion string
	if strings.TrimSpace(dataset.CustomConfig["networkrailassociationsource"]) != "" {
		associationContext, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		associations, version, err := readNetworkRailSnapshot(associationContext, dataset, false)
		if err != nil {
			return datasets.DataImportReport{}, err
		}
		snapshotVersion = version
		linkedJourneys, invalidGroups := applyNetworkRailAssociations(journeys, associations)
		log.Info().Int("association_records", len(associations)).Int("journeys_with_working_candidates", linkedJourneys).
			Int("invalid_association_groups", invalidGroups).Msg("Imported Network Rail association rules")
	}

	// Preserve enrichment from the live collection while writing the refreshed
	// timetable into the lightly indexed raw collection.
	liveJourneysCollection := database.GetCollection(database.JourneysCollectionName)
	rawJourneysCollection := database.GetCollection(database.JourneysRawCollectionName)

	// Import journeys
	log.Info().Msg("Importing CTDF Journeys into Mongo")
	var operationInsert uint64
	var preservedTrackRefs int

	started := time.Now()
	for batchSlice := range slices.Chunk(journeys, 200) {
		preserved, err := preserveExistingJourneyTrackRefs(context.Background(), liveJourneysCollection, batchSlice)
		if err != nil {
			return datasets.DataImportReport{}, fmt.Errorf("preserve existing journey track references: %w", err)
		}
		preservedTrackRefs += preserved

		operations := make([]mongo.WriteModel, 0, len(batchSlice))

		for _, journey := range batchSlice {
			journey.CreationDateTime = time.Now()
			journey.ModificationDateTime = time.Now()
			journey.DataSource = datasource

			// Performance Review [Set O] [PR028] [P2] (batch): Every refresh inserts another complete
			// journey and relies on later generation cleanup to remove old copies;
			// journeys_raw's primaryidentifier index is not unique. Partial retries
			// can accumulate duplicates and repeat index writes before cleanup. Compare
			// idempotent keyed upserts with isolated generation staging, preserving
			// overlays/track references and publishing only a fully validated run.
			insertModel := mongo.NewInsertOneModel()

			if err := journey.ValidatePath(); err != nil {
				return datasets.DataImportReport{}, fmt.Errorf("validate CIF journey %s: %w", journey.PrimaryIdentifier, err)
			}
			bsonRep, err := bson.Marshal(journey)
			if err != nil {
				return datasets.DataImportReport{}, fmt.Errorf("marshal CIF journey %s: %w", journey.PrimaryIdentifier, err)
			}
			insertModel.SetDocument(bsonRep)

			operations = append(operations, insertModel)
			operationInsert += 1
		}

		if len(operations) > 0 {
			_, err := rawJourneysCollection.BulkWrite(context.Background(), operations, &options.BulkWriteOptions{})
			if err != nil {
				return datasets.DataImportReport{}, fmt.Errorf("write CIF journeys: %w", err)
			}
		}
		clear(batchSlice)
	}

	log.Info().Dur("duration", time.Since(started)).Msg("Wrote CIF journeys")
	log.Info().Msgf(" - %d inserts", operationInsert)
	log.Info().Int("track_refs", preservedTrackRefs).Msg("Preserved National Rail journey track references")

	return datasets.DataImportReport{
		DatasetProvidedVersion: snapshotVersion,
		ImportedJourneys:       int(operationInsert),
	}, nil
}

func preserveExistingJourneyTrackRefs(ctx context.Context, collection *mongo.Collection, replacements []*ctdf.Journey) (int, error) {
	replacementsByID := make(map[string]*ctdf.Journey, len(replacements))
	identifiers := make([]string, 0, len(replacements))
	for _, journey := range replacements {
		if journey == nil || journey.PrimaryIdentifier == "" {
			continue
		}
		replacementsByID[journey.PrimaryIdentifier] = journey
		identifiers = append(identifiers, journey.PrimaryIdentifier)
	}
	if len(identifiers) == 0 {
		return 0, nil
	}

	cursor, err := collection.Find(ctx, bson.M{
		"primaryidentifier":       bson.M{"$in": identifiers},
		"calls.outgoing.trackref": bson.M{"$exists": true, "$ne": ""},
	}, options.Find().SetProjection(bson.M{
		"primaryidentifier": 1,
		"_id":               0, "calls.stopref": 1, "calls.start": 1, "calls.end": 1,
		"calls.outgoing.trackref": 1, "calls.outgoing.passingpath": 1,
	}))
	if err != nil {
		return 0, err
	}
	defer cursor.Close(ctx)

	preserved := 0
	for cursor.Next(ctx) {
		var existing ctdf.Journey
		if err := cursor.Decode(&existing); err != nil {
			return 0, err
		}
		replacement := replacementsByID[existing.PrimaryIdentifier]
		if replacement == nil {
			continue
		}
		preserved += preserveMatchingJourneyTrackRefs(&existing, replacement)
	}
	return preserved, cursor.Err()
}

func preserveMatchingJourneyTrackRefs(existing *ctdf.Journey, replacement *ctdf.Journey) int {
	if existing == nil || replacement == nil {
		return 0
	}

	type legKey struct {
		origin      string
		destination string
		passingPath string
	}
	existingRefs := make(map[legKey][]string)
	for origin, destination := range existing.LegCalls() {
		if origin.Outgoing == nil || origin.Outgoing.TrackRef == "" {
			continue
		}
		key := legKey{origin: origin.StopRef, destination: destination.StopRef, passingPath: strings.Join(origin.Outgoing.PassingPath, "\x00")}
		existingRefs[key] = append(existingRefs[key], origin.Outgoing.TrackRef)
	}

	preserved := 0
	for origin, destination := range replacement.LegCalls() {
		if origin.Outgoing != nil && origin.Outgoing.TrackRef != "" {
			continue
		}
		var passingPath []string
		if origin.Outgoing != nil {
			passingPath = origin.Outgoing.PassingPath
		}
		key := legKey{origin: origin.StopRef, destination: destination.StopRef, passingPath: strings.Join(passingPath, "\x00")}
		refs := existingRefs[key]
		if len(refs) == 0 && key.passingPath != "" {
			// On the first import with passing points, keep the old geometry as a fallback.
			key.passingPath = ""
			refs = existingRefs[key]
		}
		if len(refs) == 0 {
			continue
		}
		if origin.Outgoing == nil {
			origin.Outgoing = &ctdf.JourneyLeg{}
		}
		origin.Outgoing.TrackRef = refs[0]
		existingRefs[key] = refs[1:]
		preserved++
	}
	return preserved
}

func (c *CommonInterfaceFormat) CreateJourneyFromTraindef(journeyID string, trainDef *TrainDefinitionSet) *ctdf.Journey {
	departureTime, _ := ctdf.ParseClock("1504", util.TrimString(trainDef.OriginLocation.PublicDepartureTime, 4))

	// List of passenger stops
	// Start with the origin location
	passengerStops := make([]BasicLocation, 0, len(trainDef.IntermediateLocations)+2)
	passengerStops = append(passengerStops, BasicLocation{
		Location:               strings.TrimSpace(trainDef.OriginLocation.Location),
		ScheduledArrivalTime:   trainDef.OriginLocation.ScheduledDepartureTime,
		PublicArrivalTime:      trainDef.OriginLocation.PublicDepartureTime,
		ScheduledDepartureTime: trainDef.OriginLocation.ScheduledDepartureTime,
		PublicDepartureTime:    trainDef.OriginLocation.PublicDepartureTime,
		Platform:               trainDef.OriginLocation.Platform,
		Activity:               trainDef.OriginLocation.Activity,
	})

	// Keep passing points by the index of the next passenger call.
	passingPaths := map[int][]string{}

	// Add all the intermediate stops that are actual passenger stations
	for _, location := range trainDef.IntermediateLocations {
		tiploc := normaliseTIPLOC(location.Location)
		activity, passenger := location.passengerActivity()
		if !passenger {
			if tiploc != "" {
				index := len(passengerStops)
				passingPaths[index] = append(passingPaths[index], "gb-tiploc-"+tiploc)
			}
			continue
		}

		// A pickup-only or set-down-only call has just one public time.
		// Use it on both legs so an unpublished 0000 cannot advance the day.
		arrival, departure := location.PublicArrivalTime, location.PublicDepartureTime
		if activity == "U" && isPlaceholderTime(arrival) {
			arrival = departure
		}
		if activity == "D" && isPlaceholderTime(departure) {
			departure = arrival
		}
		passengerStops = append(passengerStops, BasicLocation{
			Location:            tiploc,
			PublicArrivalTime:   arrival,
			PublicDepartureTime: departure,
			Platform:            location.Platform,
			Activity:            activity,
		})
	}

	// Add terminating location to passenger stops
	terminatingTiploc := strings.TrimSpace(trainDef.TerminatingLocation.Location)
	// Get rid of the suffix from the tiploc
	// same as above - direct byte comparison replacing the single-char regex match.
	if len(terminatingTiploc) == 8 && terminatingTiploc[7] >= '2' && terminatingTiploc[7] <= '9' {
		terminatingTiploc = strings.TrimSpace(terminatingTiploc[0:7])
	}
	passengerStops = append(passengerStops, BasicLocation{
		Location:             strings.TrimSpace(terminatingTiploc),
		ScheduledArrivalTime: trainDef.TerminatingLocation.ScheduledArrivalTime,
		PublicArrivalTime:    trainDef.TerminatingLocation.PublicArrivalTime,
		Platform:             trainDef.TerminatingLocation.Platform,
		Activity:             trainDef.TerminatingLocation.Activity,
	})

	// Generate a CTDF path from the passenger stops
	path := make([]*ctdf.JourneyPathItem, 0, len(passengerStops)-1)

	// CIF clocks wrap at midnight. Advance in timetable order before skipping
	// unresolved stops, so later calls keep their service-day offsets.
	previous := departureTime
	nextTime := func(raw string) ctdf.ServiceTime {
		clock, err := ctdf.ParseClock("1504", util.TrimString(raw, 4))
		if err != nil {
			return ctdf.ServiceTime{}
		}
		previous = clock.AfterRollover(previous)
		return previous
	}
	arrival := departureTime

	// TODO(high-risk): each iteration calls c.getStopFromTIPLOC for both the origin and
	// destination stop, which on a cache miss issues one (or two) synchronous MongoDB FindOne queries.
	// Across all journeys this is a large number of round-trips. A high-impact optimisation would be to
	// pre-load every TIPLOC->Stop (and CRS->Stop) mapping into an in-memory map up front - e.g. collect
	// all distinct tiplocs referenced by the parsed schedules, then issue a single bulk query
	// (FindMany with $in) and populate stopTIPLOCCache before conversion. Not applied here because it is
	// an architectural change to the data-loading path that could alter which stops resolve (e.g.
	// ordering/precedence of the tiploc vs CRS fallback) and risks changing output; it needs dedicated
	// design and testing rather than a silent rewrite.
	for i := 1; i < len(passengerStops); i++ {
		originPassengerStop := passengerStops[i-1]
		originTIPLOC := originPassengerStop.Location
		originStop := c.getStopFromTIPLOC(originTIPLOC)
		originArrivalTime := arrival
		originDepartureTime := nextTime(originPassengerStop.PublicDepartureTime)

		destinationPassengerStop := passengerStops[i]
		destinationTIPLOC := destinationPassengerStop.Location
		destinationStop := c.getStopFromTIPLOC(destinationTIPLOC)
		arrival = nextTime(destinationPassengerStop.PublicArrivalTime)

		if originStop == nil {
			//log.Error().Str("tiploc", originTIPLOC).Msg("Unknown stop")
			failedStops = append(failedStops, originTIPLOC)
			continue
		}
		if destinationStop == nil {
			//log.Error().Str("tiploc", destinationTIPLOC).Msg("Unknown stop")
			failedStops = append(failedStops, destinationTIPLOC)
			continue
		}

		path = append(path, &ctdf.JourneyPathItem{
			PassingPath:         passingPaths[i],
			OriginStop:          originStop,
			OriginStopRef:       originStop.PrimaryIdentifier,
			OriginArrivalTime:   originArrivalTime,
			OriginDepartureTime: originDepartureTime,
			OriginPlatform:      strings.TrimSpace(originPassengerStop.Platform),

			DestinationStop:        destinationStop,
			DestinationStopRef:     destinationStop.PrimaryIdentifier,
			DestinationArrivalTime: arrival,
			DestinationPlatform:    strings.TrimSpace(destinationPassengerStop.Platform),

			OriginActivity:      convertStopActivity(originPassengerStop.Activity),
			DestinationActivity: convertStopActivity(destinationPassengerStop.Activity),
		})
	}

	destinationDisplay := "See Timetable"
	if len(path) > 0 {
		destinationDisplay = path[len(path)-1].DestinationStop.PrimaryName
	}

	dateRunsFrom, _ := time.Parse("060102", trainDef.BasicSchedule.DateRunsFrom)
	dateRunsTo, _ := time.Parse("060102", trainDef.BasicSchedule.DateRunsTo)
	availability := cifAvailability(dateRunsFrom, dateRunsTo, trainDef.BasicSchedule.DaysRun)

	operatorRef := fmt.Sprintf(ctdf.OperatorTOCFormat, trainDef.BasicScheduleExtraDetails.ATOCCode)

	////// Detailed rail information //////
	detailedRailInformation := ctdf.JourneyDetailedRail{
		ReservationRequired:     strings.Contains(trainDef.BasicSchedule.Reservations, "A"),
		ReservationBikeRequired: strings.Contains(trainDef.BasicSchedule.Reservations, "E"),
		ReservationRecommended:  strings.Contains(trainDef.BasicSchedule.Reservations, "R"),
	}
	railTrain := ctdf.RailTrain{
		Position:        1,
		AirConditioning: strings.Contains(trainDef.BasicSchedule.OperatingCharacteristics, "R"),
	}

	// Seating type
	if strings.TrimSpace(trainDef.BasicSchedule.SeatingClass) == "" || trainDef.BasicSchedule.SeatingClass == "B" {
		detailedRailInformation.Seating = []ctdf.JourneyDetailedRailSeating{ctdf.JourneyDetailedRailSeatingFirst, ctdf.JourneyDetailedRailSeatingStandard}
	} else if trainDef.BasicSchedule.SeatingClass == "S" {
		detailedRailInformation.Seating = []ctdf.JourneyDetailedRailSeating{ctdf.JourneyDetailedRailSeatingStandard}
	} else {
		detailedRailInformation.Seating = []ctdf.JourneyDetailedRailSeating{ctdf.JourneyDetailedRailSeatingUnknown}
	}

	// Sleepers
	if trainDef.BasicSchedule.Sleepers == "B" {
		detailedRailInformation.SleeperAvailable = true
		detailedRailInformation.Sleepers = []ctdf.JourneyDetailedRailSeating{ctdf.JourneyDetailedRailSeatingFirst, ctdf.JourneyDetailedRailSeatingStandard}
	} else if trainDef.BasicSchedule.Sleepers == "F" {
		detailedRailInformation.SleeperAvailable = true
		detailedRailInformation.Sleepers = []ctdf.JourneyDetailedRailSeating{ctdf.JourneyDetailedRailSeatingFirst}
	} else if trainDef.BasicSchedule.Sleepers == "S" {
		detailedRailInformation.SleeperAvailable = true
		detailedRailInformation.Sleepers = []ctdf.JourneyDetailedRailSeating{ctdf.JourneyDetailedRailSeatingStandard}
	} else {
		detailedRailInformation.SleeperAvailable = false
	}

	// Catering
	cateringDescriptions := make([]string, 0, 1)
	cateringPriority := -1
	cateringDescription := ""
	for i := 0; i < len(trainDef.BasicSchedule.CateringCode); i++ {
		var priority int
		var description string
		switch trainDef.BasicSchedule.CateringCode[i] {
		case 'C':
			priority, description = 0, "Buffet service"
		case 'F':
			priority, description = 1, "Restaurant Car available for First Class passengers"
		case 'H':
			priority, description = 2, "Hot food available"
		case 'M':
			priority, description = 3, "Meal included for First Class passengers"
		case 'P':
			priority, description = 4, "Wheelchair only reservations"
		case 'R':
			priority, description = 5, "Restaurant"
		case 'T':
			priority, description = 6, "Trolley service"
		default:
			continue
		}
		if cateringPriority == -1 || priority < cateringPriority {
			cateringPriority = priority
			cateringDescription = description
		}
	}
	if cateringPriority != -1 {
		cateringDescriptions = append(cateringDescriptions, cateringDescription)
		detailedRailInformation.CateringAvailable = true
	}

	detailedRailInformation.CateringDescription = strings.Join(cateringDescriptions, ". ")

	// Speed
	speedMPH, _ := strconv.Atoi(trainDef.BasicSchedule.Speed)
	railTrain.SpeedKMH = int(float64(speedMPH) * 1.60934)

	// Train class
	trimmedTimingLoad := strings.TrimSpace(trainDef.BasicSchedule.TimingLoad)
	trimmedPowerType := strings.TrimSpace(trainDef.BasicSchedule.PowerType)
	trainClass := "unknown"
	if trainDef.BasicSchedule.PowerType == "DMU" || trainDef.BasicSchedule.PowerType == "DEM" || trainDef.BasicSchedule.PowerType == "D  " {
		railTrain.PowerType = "Diesel"

		switch trimmedTimingLoad {
		case "69":
			trainClass = "172"
		case "A":
			trainClass = "141_144"
		case "E":
			trainClass = "158_168_170_175"
		case "N":
			trainClass = "165"
		case "S":
			trainClass = "150_153_155_156"
		case "T":
			trainClass = "166"
		case "V":
			trainClass = "220_221"
		case "X":
			trainClass = "159"
		case "":
			trainClass = trimmedPowerType
		default:
			trainClass = trimmedTimingLoad
		}
	} else if trainDef.BasicSchedule.PowerType == "EMU" || trainDef.BasicSchedule.PowerType == "E  " {
		railTrain.PowerType = "Electric"

		switch trimmedTimingLoad {
		case "AT":
			trainClass = "AT" // this shouldnt ever exist i believe
		case "E":
			trainClass = "458"
		case "0":
			trainClass = "380"
		case "506":
			trainClass = "350/1"
		case "":
			trainClass = trimmedPowerType
		default:
			trainClass = trimmedTimingLoad
		}
	} else if trainDef.BasicSchedule.PowerType == "HST" {
		trainClass = "HST"
		railTrain.PowerType = "Diesel"
	}

	railTrain.VehicleType = fmt.Sprintf("gb-railclass-%s", trainClass)

	// Rail replacement bus
	if trainDef.BasicSchedule.TrainCategory == "BR" {
		detailedRailInformation.ReplacementBus = true
		railTrain.VehicleType = "gb-railclass-REPLACEMENTBUS"
	}
	railclasses.Enrich(&railTrain)
	detailedRailInformation.Trains = []ctdf.RailTrain{railTrain}

	// Put it all together
	journey := &ctdf.Journey{
		PrimaryIdentifier: journeyID,
		OtherIdentifiers: map[string]string{
			"TrainUID":         trainDef.BasicSchedule.TrainUID,
			"TrainIdentity":    trainDef.BasicSchedule.TrainIdentity,
			"HeadCode":         trainDef.BasicSchedule.Headcode,
			"TrainServiceCode": trainDef.BasicSchedule.TrainServiceCode,
		},
		CreationDateTime:     time.Now(),
		ModificationDateTime: time.Now(),
		ServiceRef:           operatorRef,
		OperatorRef:          operatorRef,
		DepartureTime:        departureTime,
		DepartureTimezone:    "Europe/London",
		DestinationDisplay:   destinationDisplay,
		Availability:         availability,

		DetailedRailInformation: &detailedRailInformation,
	}
	if err := journey.SetLegs(path); err != nil {
		log.Error().Err(err).Str("journey", journeyID).Msg("Could not build National Rail journey calls")
	}

	return journey
}

func (c *CommonInterfaceFormat) getStopFromTIPLOC(tiploc string) *ctdf.Stop {
	cacheValue := stopTIPLOCCache[tiploc]

	if cacheValue != nil {
		return cacheValue
	}
	if _, missing := missingStopTIPLOCCache[tiploc]; missing {
		return nil
	}

	stopCollection := database.GetCollection("stops")
	var stop *ctdf.Stop

	stopCollection.FindOne(context.Background(), bson.M{"otheridentifiers": fmt.Sprintf("gb-tiploc-%s", tiploc)}).Decode(&stop)

	// If cant directly find the stop using tiploc then use the MSN map to lookup by CRS
	if stop == nil && c.TIPLOCToCrsMap[tiploc] != "" {
		stopCollection.FindOne(context.Background(), bson.M{"otheridentifiers": fmt.Sprintf("gb-crs-%s", c.TIPLOCToCrsMap[tiploc])}).Decode(&stop)
	}

	stopTIPLOCCache[tiploc] = stop
	if stop == nil {
		missingStopTIPLOCCache[tiploc] = struct{}{}
	}

	return stop
}

func (c *CommonInterfaceFormat) preloadTIPLOCStops(ctx context.Context) error {
	tiplocs := c.referencedTIPLOCs()
	if len(tiplocs) == 0 {
		return nil
	}

	identifiers := make([]string, 0, len(tiplocs)*2)
	for tiploc := range tiplocs {
		identifiers = append(identifiers, fmt.Sprintf("gb-tiploc-%s", tiploc))
		if crs := c.TIPLOCToCrsMap[tiploc]; crs != "" {
			identifiers = append(identifiers, fmt.Sprintf("gb-crs-%s", crs))
		}
	}

	cursor, err := database.GetCollection("stops").Find(ctx, bson.M{"otheridentifiers": bson.M{"$in": identifiers}})
	if err != nil {
		return err
	}
	defer cursor.Close(ctx)

	stopsByIdentifier := map[string]*ctdf.Stop{}
	for cursor.Next(ctx) {
		stop := &ctdf.Stop{}
		if err := cursor.Decode(stop); err != nil {
			return err
		}
		for _, identifier := range stop.OtherIdentifiers {
			stopsByIdentifier[identifier] = stop
		}
	}
	if err := cursor.Err(); err != nil {
		return err
	}

	for tiploc := range tiplocs {
		stop := stopsByIdentifier[fmt.Sprintf("gb-tiploc-%s", tiploc)]
		if stop == nil && c.TIPLOCToCrsMap[tiploc] != "" {
			stop = stopsByIdentifier[fmt.Sprintf("gb-crs-%s", c.TIPLOCToCrsMap[tiploc])]
		}
		if stop == nil {
			missingStopTIPLOCCache[tiploc] = struct{}{}
			continue
		}
		stopTIPLOCCache[tiploc] = stop
	}

	return nil
}

func (c *CommonInterfaceFormat) referencedTIPLOCs() map[string]struct{} {
	tiplocs := map[string]struct{}{}
	add := func(tiploc string) {
		if tiploc != "" {
			tiplocs[tiploc] = struct{}{}
		}
	}

	for _, trainDef := range c.TrainDefinitionSets {
		if trainDef == nil {
			continue
		}
		add(strings.TrimSpace(trainDef.OriginLocation.Location))
		for _, location := range trainDef.IntermediateLocations {
			if _, passenger := location.passengerActivity(); passenger {
				add(normaliseTIPLOC(location.Location))
			}
		}
		add(normaliseTIPLOC(trainDef.TerminatingLocation.Location))
	}

	return tiplocs
}

// CIF also uses 0000 for passing points. A passenger activity distinguishes
// a genuine midnight call, including one with no dwell time.
func (l *IntermediateLocation) passengerActivity() (string, bool) {
	for code := range strings.FieldsSeq(l.Activity) {
		switch code {
		case "T", "U", "D":
			return code, true
		}
	}
	return l.Activity, !isPlaceholderTime(l.PublicArrivalTime) || !isPlaceholderTime(l.PublicDepartureTime)
}

// Only check for placeholders on clocks the activity does not advertise.
func isPlaceholderTime(value string) bool {
	return value == "" || util.TrimString(value, 4) == "0000"
}

func normaliseTIPLOC(tiploc string) string {
	tiploc = strings.TrimSpace(tiploc)
	if len(tiploc) == 8 && tiploc[7] >= '2' && tiploc[7] <= '9' {
		return strings.TrimSpace(tiploc[:7])
	}
	return tiploc
}

func convertStopActivity(activity string) []ctdf.JourneyPathItemActivity {
	trimmedActivity := strings.TrimSpace(activity)
	activityList := []ctdf.JourneyPathItemActivity{}
	switch trimmedActivity {
	case "TB", "U":
		activityList = []ctdf.JourneyPathItemActivity{
			ctdf.JourneyPathItemActivityPickup,
		}
	case "TF", "D":
		activityList = []ctdf.JourneyPathItemActivity{
			ctdf.JourneyPathItemActivitySetdown,
		}
	case "T":
		activityList = []ctdf.JourneyPathItemActivity{
			ctdf.JourneyPathItemActivityPickup,
			ctdf.JourneyPathItemActivitySetdown,
		}
	}

	return activityList
}

// CIF schedules and associations both encode a Monday-first day mask
// constrained by an inclusive service-date range.
func cifAvailability(start, end time.Time, days string) *ctdf.Availability {
	availability := &ctdf.Availability{
		Match:          []ctdf.AvailabilityRule{},
		MatchSecondary: []ctdf.AvailabilityRule{},
		Condition: []ctdf.AvailabilityRule{{
			Type:  ctdf.AvailabilityDateRange,
			Value: start.Format(ctdf.YearMonthDayFormat) + ":" + end.Format(ctdf.YearMonthDayFormat),
		}},
		Exclude: []ctdf.AvailabilityRule{},
	}
	for i, day := range days {
		if day == '1' && i < len(daysOfWeek) {
			availability.Match = append(availability.Match, ctdf.AvailabilityRule{
				Type: ctdf.AvailabilityDayOfWeek, Value: daysOfWeek[i],
			})
		}
	}
	return availability
}
