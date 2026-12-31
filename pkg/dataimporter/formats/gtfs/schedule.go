package gtfs

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"github.com/travigo/travigo/pkg/dataimporter/formats"
	"github.com/travigo/travigo/pkg/dataimporter/formats/gtfs/nyct"
	"github.com/travigo/travigo/pkg/dataimporter/journeyblocks"
	"github.com/travigo/travigo/pkg/datasetversion"
	"github.com/travigo/travigo/pkg/util"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

type Schedule struct {
	fileMap map[string]string

	Agencies []Agency

	calendarMapping     map[string]*Calendar
	calendarDateMapping map[string][]*CalendarDate

	ctdfServices       map[string]*ctdf.Service
	routeMap           map[string]Route
	stopLocations      map[string]ctdf.Location
	stopNames          map[string]string
	stopChildren       map[string][]string
	fareStopRefs       map[string][]string
	agencyOperatorRefs map[string]string
	frequencies        map[string][]frequencyWindow

	// translationIndex maps "table\x00field\x00language\x00value" -> translated value
	// for O(1) lookups instead of a linear scan of every translation per record.
	translationIndex map[string]string
}

type routeEndpointPair struct {
	Origin      string
	Destination string
}

func appendServiceRoute(service *ctdf.Service, seen map[routeEndpointPair]struct{}, origin, destination string) {
	if service == nil || origin == "" || destination == "" {
		return
	}
	pair := routeEndpointPair{Origin: origin, Destination: destination}
	if _, exists := seen[pair]; exists {
		return
	}
	seen[pair] = struct{}{}
	service.Routes = append(service.Routes, ctdf.Route{Origin: origin, Destination: destination})
}

func validGTFSCoordinates(longitude, latitude float64) bool {
	return !math.IsNaN(longitude) && !math.IsInf(longitude, 0) &&
		!math.IsNaN(latitude) && !math.IsInf(latitude, 0) &&
		longitude >= -180 && longitude <= 180 &&
		latitude >= -90 && latitude <= 90
}

// gtfsStopTimezone follows the parent hierarchy before using the feed timezone.
// A cycle or missing parent falls back to the agency timezone.
func gtfsStopTimezone(stop Stop, stops map[string]Stop, agencyTimezone string) string {
	seen := map[string]bool{}
	for stop.Parent != "" {
		if seen[stop.Parent] {
			return agencyTimezone
		}
		seen[stop.Parent] = true
		parent, ok := stops[stop.Parent]
		if !ok {
			return agencyTimezone
		}
		stop = parent
	}
	if stop.Timezone != "" {
		return stop.Timezone
	}
	return agencyTimezone
}

type frequencyWindow struct {
	StartTime      ctdf.ServiceTime
	EndTime        ctdf.ServiceTime
	HeadwaySeconds int
	// ExactTimes is validated while importing. Both exact and frequency-based
	// windows are materialized into concrete static journey iterations here.
	ExactTimes int8
}

type journeyTrackStore struct {
	dataset    datasets.DataSet
	datasource *ctdf.DataSourceReference
	pending    *database.WriteBatch
	unique     int
	reused     int
}

const (
	journeyTrackBatchSize      = 750
	journeyBatchSize           = 5000
	maxPathPatternCacheEntries = 60000
	maxShapeSnapCacheEntries   = 60000
)

type boundedPathPatternCache struct {
	entries   map[[sha256.Size]byte]bool
	order     [][sha256.Size]byte
	next      int
	max       int
	evictions int
}

func newBoundedPathPatternCache(max int) *boundedPathPatternCache {
	return &boundedPathPatternCache{
		entries: make(map[[sha256.Size]byte]bool, max),
		order:   make([][sha256.Size]byte, 0, max),
		max:     max,
	}
}

func (cache *boundedPathPatternCache) Get(key [sha256.Size]byte) (bool, bool) {
	split, exists := cache.entries[key]
	return split, exists
}

func (cache *boundedPathPatternCache) Put(key [sha256.Size]byte, split bool) {
	if cache.max <= 0 {
		return
	}
	if _, exists := cache.entries[key]; exists {
		cache.entries[key] = split
		return
	}
	if len(cache.order) < cache.max {
		cache.order = append(cache.order, key)
	} else {
		delete(cache.entries, cache.order[cache.next])
		cache.order[cache.next] = key
		cache.next = (cache.next + 1) % cache.max
		cache.evictions++
	}
	cache.entries[key] = split
}

func journeyPathPatternHash(shapeID string, stopTimes []StopTime) [sha256.Size]byte {
	hasher := sha256.New()
	_, _ = io.WriteString(hasher, shapeID)
	for _, stopTime := range stopTimes {
		_, _ = hasher.Write([]byte{'\x00'})
		_, _ = io.WriteString(hasher, stopTime.StopID)
	}
	var hash [sha256.Size]byte
	copy(hash[:], hasher.Sum(nil))
	return hash
}

func newJourneyTrackStore(dataset datasets.DataSet, datasource *ctdf.DataSourceReference) *journeyTrackStore {
	pending := database.NewWriteBatch(journeyTrackBatchSize, 8<<20, func(models []mongo.WriteModel) error {
		if _, err := database.GetCollection("journey_tracks").BulkWrite(context.Background(), models); err != nil {
			return fmt.Errorf("store GTFS journey tracks: %w", err)
		}
		return nil
	})
	return &journeyTrackStore{dataset: dataset, datasource: datasource, pending: pending}
}

func (store *journeyTrackStore) Identifier(key string) string {
	hash := sha256.Sum256([]byte(key))
	return fmt.Sprintf("%s-journey-track-%x", store.dataset.Identifier, hash)
}

func (store *journeyTrackStore) Reference(key string, track []ctdf.Location) (string, error) {
	if len(track) < 2 {
		return "", nil
	}
	hash := sha256.Sum256([]byte(key))
	ref := fmt.Sprintf("%s-journey-track-%x", store.dataset.Identifier, hash)
	store.unique++
	object := &ctdf.JourneyTrack{PrimaryIdentifier: ref, Track: track, DataSource: store.datasource, CreationDateTime: time.Now(), ModificationDateTime: time.Now()}
	payload, err := bson.Marshal(bson.M{"$set": object})
	if err != nil {
		return "", fmt.Errorf("encode GTFS track %s: %w", ref, err)
	}
	update := mongo.NewUpdateOneModel().SetFilter(bson.M{"primaryidentifier": ref}).SetUpdate(payload).SetUpsert(true)
	if err := store.pending.Add(update, len(payload)+len(ref)); err != nil {
		return "", err
	}
	return ref, nil
}

func (store *journeyTrackStore) Flush() error { return store.pending.Flush() }

func flushGTFSJourneyBatch(trackStore *journeyTrackStore, journeyModels []mongo.WriteModel) error {
	if len(journeyModels) == 0 {
		return nil
	}
	if err := trackStore.Flush(); err != nil {
		return err
	}
	if _, err := database.GetCollection(database.JourneysRawCollectionName).BulkWrite(context.Background(), journeyModels); err != nil {
		return fmt.Errorf("store GTFS raw journeys: %w", err)
	}
	return nil
}

var ErrInvalidSchedule = errors.New("invalid GTFS schedule")

// Some publishers name their GTFS tables .csv. Only recognize known tables
// and retain duplicate detection when both extensions are present.
func gtfsTableName(name string) string {
	if path.Ext(name) != ".csv" {
		return name
	}
	switch path.Base(name[:len(name)-4]) {
	case "agency", "stops", "routes", "trips", "stop_times", "calendar",
		"calendar_dates", "shapes", "frequencies", "transfers", "pathways",
		"levels", "feed_info", "translations", "fare_attributes", "fare_rules",
		"fare_products", "fare_leg_rules", "fare_transfer_rules", "areas",
		"stop_areas", "networks", "route_networks", "timeframes", "rider_categories",
		"fare_media", "attributions":
		return name[:len(name)-4] + ".txt"
	}
	return name
}

func (g *Schedule) ParseFile(reader io.Reader) error {
	started := time.Now()
	g.fileMap = map[string]string{}
	return formats.ReadZIP(reader, func(archive *zip.Reader) error {
		for _, entry := range archive.File {
			if entry.FileInfo().IsDir() {
				continue
			}
			name := gtfsTableName(path.Base(entry.Name))
			if g.fileMap[name] != "" {
				return fmt.Errorf("%w: duplicate %s", ErrInvalidSchedule, name)
			}
			src, err := entry.Open()
			if err != nil {
				return err
			}
			dst, err := os.CreateTemp("", "travigo-gtfs-*")
			if err != nil {
				src.Close()
				return err
			}
			g.fileMap[name] = dst.Name()
			_, err = io.Copy(dst, src)
			if err = errors.Join(err, src.Close(), dst.Close()); err != nil {
				return fmt.Errorf("extract %s: %w", name, err)
			}
		}
		log.Info().Int("files", len(g.fileMap)).Dur("duration", time.Since(started)).Msg("Extracted GTFS schedule")
		for _, name := range []string{"agency.txt", "stops.txt", "routes.txt", "trips.txt", "stop_times.txt"} {
			if g.fileMap[name] == "" {
				return fmt.Errorf("%w: missing %s", ErrInvalidSchedule, name)
			}
		}
		return nil
	})
}

// Transfers are consumed by the manager after the entire bundle succeeds.
func (g *Schedule) Close() {
	for _, name := range g.fileMap {
		os.Remove(name)
	}
}

func importObject[T interface{}](g *Schedule, fileName string, tableName string, toProcess bool, parser func(T) (any, string)) error {
	return importObjectWithFileCleanup(g, fileName, tableName, toProcess, parser, true)
}

func importObjectKeepingFile[T interface{}](g *Schedule, fileName string, tableName string, toProcess bool, parser func(T) (any, string)) error {
	return importObjectWithFileCleanup(g, fileName, tableName, toProcess, parser, false)
}

func importObjectWithFileCleanup[T interface{}](g *Schedule, fileName string, tableName string, toProcess bool, parser func(T) (any, string), removeFile bool) error {
	started := time.Now()
	var processingQueue DatabaseBatchProcessingQueue
	if toProcess {
		processingQueue = NewDatabaseBatchProcessingQueue(tableName, 3000)
		processingQueue.Process()
	}
	rows := 0
	err := readGTFSRows(g.fileMap[fileName], fileName, func(v T) error {
		rows++
		parsedObject, parsedObjectIdentifier := parser(v)

		if toProcess && parsedObject != nil && parsedObjectIdentifier != "" {
			// Insert
			update := bson.M{"$set": parsedObject}
			unset := bson.M{}
			if stop, ok := parsedObject.(rawGTFSStop); ok {
				// The linker uses creation time to break ties between feeds.
				update["$setOnInsert"] = bson.M{"creationdatetime": stop.ModificationDateTime}
				if stop.PrimaryName == "" {
					unset["primaryname"] = ""
				}
				if stop.LinkParentName == "" {
					unset["linkparentname"] = ""
				}
				if len(stop.LinkServices) == 0 {
					unset["linkservices"] = ""
				}
				if len(stop.TransportTypes) == 0 {
					unset["transporttypes"] = ""
				}
				if stop.PlatformCode == "" {
					unset["platformcode"] = ""
				}
				if stop.LocationType == "" {
					unset["locationtype"] = ""
				}
				if len(stop.Associations) == 0 {
					unset["associations"] = ""
				}
				if stop.Descriptor == "" {
					unset["descriptor"] = ""
				}
				if stop.WheelchairBoarding == "" {
					// Clear the raw GTFS value as well as its typed representation.
					unset["wheelchairboarding"] = ""
				}
				if stop.Accessibility == nil {
					// The optional profile is omitted from $set, so explicitly clear an
					// older profile when this feed no longer reports accessibility.
					unset["accessibility"] = ""
				}
				if stop.Location == nil {
					// Location is tagged omitempty, so a nil value in $set would leave a
					// previous invalid location on an existing raw stop. Explicitly clear it.
					unset["location"] = ""
				}
				if stop.LocationType == "1" {
					// Pathways are optional in GTFS. Remove the previous station graph
					// before importing this feed's current pathways, if any.
					unset["accessibilitypathways"] = ""
				}
			} else if journey, ok := parsedObject.(*ctdf.Journey); ok {
				if journey.Accessibility == nil {
					unset["accessibility"] = ""
				}
				if journey.WheelchairAccessible == 0 {
					unset["wheelchairaccessible"] = ""
				}
			}
			if len(unset) > 0 {
				update["$unset"] = unset
			}
			bsonRep, err := bson.Marshal(update)
			if err != nil {
				return err
			}
			updateModel := mongo.NewUpdateOneModel()
			filter := bson.M{"primaryidentifier": parsedObjectIdentifier}
			updateModel.SetFilter(filter)
			updateModel.SetUpdate(bsonRep)
			updateModel.SetUpsert(true)
			processingQueue.Add(updateModel, len(bsonRep)+len(parsedObjectIdentifier))
		}
		return nil
	})
	if toProcess {
		err = errors.Join(err, processingQueue.Wait())
	}
	if err != nil {
		return fmt.Errorf("import %s: %w", fileName, err)
	}
	log.Info().Str("table", tableName).Int("rows", rows).Dur("duration", time.Since(started)).Msg("Finished Table")

	if removeFile {
		os.Remove(g.fileMap[fileName])
	}

	return nil
}

type compactShapePoint struct {
	longitude float64
	latitude  float64
}

type sequencedShapePoint struct {
	compactShapePoint
	sequence int
}

func materializeShapeTrack(points []compactShapePoint) []ctdf.Location {
	track := make([]ctdf.Location, len(points))
	for index, point := range points {
		track[index] = ctdf.Location{Type: "Point", Coordinates: []float64{point.longitude, point.latitude}}
	}
	return track
}

// loadShapeTracks retains each point as two floats rather than a Location with
// a string, slice header and coordinate allocation. Full CTDF tracks are only
// materialised briefly when written or used for a new stop pattern.
func (g *Schedule) loadShapeTracks() (map[string][]compactShapePoint, error) {
	// Performance Review [Set O] [PR037] [P2] (batch): Compact coordinates help, but this still
	// retains every shape before trips/operator exclusions are known, temporarily
	// alongside sequenced points. Load accepted trip metadata first, retain only
	// referenced shapes, and consider a shape-ID spool for feeds beyond the memory
	// budget. Account for trips without stop_times so their shapes are also released.
	shapeTracks := map[string][]compactShapePoint{}
	if _, exists := g.fileMap["shapes.txt"]; !exists {
		log.Warn().Msg("GTFS feed does not contain shapes.txt")
		return shapeTracks, nil
	}

	defer os.Remove(g.fileMap["shapes.txt"])
	shapePoints := map[string][]sequencedShapePoint{}
	if err := readGTFSRowsSkippingMalformedPhysicalLines[Shape](g.fileMap["shapes.txt"], "shapes.txt", func(shape Shape) error {
		shapePoints[shape.ID] = append(shapePoints[shape.ID], sequencedShapePoint{
			compactShapePoint: compactShapePoint{longitude: shape.PointLongitude, latitude: shape.PointLatitude},
			sequence:          shape.PointSequence,
		})
		return nil
	}); err != nil {
		return nil, err
	}

	for shapeID, points := range shapePoints {
		sort.Slice(points, func(i, j int) bool {
			return points[i].sequence < points[j].sequence
		})

		track := make([]compactShapePoint, len(points))
		for index, point := range points {
			track[index] = point.compactShapePoint
		}
		shapeTracks[shapeID] = track
		delete(shapePoints, shapeID)
	}

	return shapeTracks, nil
}

// TakeTransferFile transfers ownership to the bundle importer.
func (g *Schedule) TakeTransferFile() string {
	file := g.fileMap["transfers.txt"]
	delete(g.fileMap, "transfers.txt")
	return file
}

// NeedsTransferPublication avoids fencing the graph for feeds that have no
// transfer changes. A pending retry must still advance the revision.
func NeedsTransferPublication(ctx context.Context, dataset string, files []string, skipCleanup, retryPending bool) (bool, error) {
	if len(files) > 0 || retryPending {
		return true, nil
	}
	if skipCleanup {
		return false, nil
	}
	err := database.GetCollection("stop_transfers").FindOne(ctx, bson.M{"datasource.datasetid": dataset}).Err()
	if errors.Is(err, mongo.ErrNoDocuments) {
		return false, nil
	}
	return err == nil, err
}

// PublishTransfers runs after all feed parts have been imported. The manager
// holds the graph marker until the dataset checkpoint is durable.
func PublishTransfers(ctx context.Context, files []string, dataset datasets.DataSet, datasource *ctdf.DataSourceReference, skipCleanup bool) error {
	transferTime := time.Now().UTC().Truncate(time.Millisecond)
	transfers := database.GetCollection("stop_transfers")
	filter := bson.M{"datasource.datasetid": dataset.Identifier}
	// Advance before the first live write. A failed deletion or checkpoint
	// remains quarantined, and a retry also advances the revision.
	if err := datasetversion.AdvanceDirectTransfers(ctx); err != nil {
		return err
	}
	for _, file := range files {
		schedule := &Schedule{fileMap: map[string]string{"transfers.txt": file}}
		if err := importObject[Transfer](schedule, "transfers.txt", "stop_transfers", true, func(t Transfer) (any, string) {
			fromStopRef := gtfsStopReference(dataset.Identifier, t.FromStopID)
			toStopRef := gtfsStopReference(dataset.Identifier, t.ToStopID)
			identifier := fmt.Sprintf("%s-%s-%s-%s-%s-%s", fromStopRef, toStopRef, t.FromRouteID, t.ToRouteID, t.FromTripID, t.ToTripID)
			transfer := &ctdf.StopTransfer{
				PrimaryIdentifier: identifier,
				FromStopRef:       fromStopRef, ToStopRef: toStopRef,
				FromRouteRef: fmt.Sprintf("%s-service-%s", dataset.Identifier, t.FromRouteID),
				ToRouteRef:   fmt.Sprintf("%s-service-%s", dataset.Identifier, t.ToRouteID),
				FromTripRef:  fmt.Sprintf("%s-journey-%s", dataset.Identifier, t.FromTripID),
				ToTripRef:    fmt.Sprintf("%s-journey-%s", dataset.Identifier, t.ToTripID),
				Type:         convertTransferType(t.TransferType), MinChangeDurationSeconds: t.MinTransferTime,
				CreationDateTime: transferTime, ModificationDateTime: transferTime, DataSource: datasource,
			}
			return transfer, identifier
		}); err != nil {
			return err
		}
	}
	if !skipCleanup {
		if len(files) > 0 {
			filter["modificationdatetime"] = bson.M{"$ne": transferTime}
		}
		if _, err := transfers.DeleteMany(ctx, filter); err != nil {
			return fmt.Errorf("remove stale GTFS transfers: %w", err)
		}
	}
	// A second revision fences readers that observed the first revision
	// before the writes completed.
	return datasetversion.AdvanceDirectTransfers(ctx)
}

func (g *Schedule) hasCalendar() bool {
	return g.fileMap["calendar.txt"] != "" || g.fileMap["calendar_dates.txt"] != ""
}

// ignoreGTFSRoute applies operator- and agency-scoped exclusions before trips
// are collected. Route exclusions deliberately fail open if the publisher
// reassigns a route ID or changes the operator or service name.
func ignoreGTFSRoute(ignore datasets.IgnoreObjectServiceJourney, operatorRef, agencyName, routeID, serviceName string) bool {
	if util.ContainsString(ignore.ByOperator, operatorRef) || util.ContainsString(ignore.ByAgencyName, agencyName) {
		return true
	}
	expected, exists := ignore.ByAgencyRoute[agencyName][routeID]
	return exists && expected == serviceName
}

func (g *Schedule) Import(dataset datasets.DataSet, datasource *ctdf.DataSourceReference) (datasets.DataImportReport, error) {
	if dataset.Identifier == "lv-atd-gtfs-schedule" {
		if err := repairATDQuotes(g.fileMap); err != nil {
			return datasets.DataImportReport{}, err
		}
	}
	// Correct single-mode feeds with mislabelled route_type before service
	// identifiers and merge groups are derived from the transport type.
	var routeTypeOverride ctdf.TransportType
	if raw, ok := dataset.CustomConfig["routetypeoverride"]; ok {
		code, err := strconv.Atoi(raw)
		if err != nil || convertTransportType(code) == ctdf.TransportTypeUnknown {
			return datasets.DataImportReport{}, fmt.Errorf("invalid GTFS routetypeoverride %q", raw)
		}
		routeTypeOverride = convertTransportType(code)
	}
	if dataset.SupportedObjects.Journeys && !g.hasCalendar() {
		return datasets.DataImportReport{}, fmt.Errorf("%w: missing both calendar.txt and calendar_dates.txt", ErrInvalidSchedule)
	}
	log.Info().Str("dataset", dataset.Identifier).Msg("Converting & Importing as CTDF into MongoDB")

	//// Translations ////
	g.translationIndex = map[string]string{}
	if g.fileMap["translations.txt"] != "" {
		if err := importObject[Translation](g, "translations.txt", "translations", false, func(t Translation) (any, string) {
			// Record-specific translations must never be used as a
			// field-value translation for every unnamed stop.
			if t.RecordID != "" || strings.TrimSpace(t.FieldValue) == "" {
				return nil, ""
			}
			g.translationIndex[t.TableName+"\x00"+t.FieldName+"\x00"+t.Language+"\x00"+t.FieldValue] = t.Translation

			return nil, ""
		}); err != nil {
			return datasets.DataImportReport{}, err
		}
	}

	//// Agencies / Operators ////
	if err := importObject[Agency](g, "agency.txt", "operators", dataset.SupportedObjects.Operators, func(a Agency) (any, string) {
		operatorID := fmt.Sprintf("%s-operator-%s", dataset.Identifier, a.ID)
		ctdfOperator := &ctdf.Operator{
			PrimaryIdentifier:    operatorID,
			CreationDateTime:     time.Now(),
			ModificationDateTime: time.Now(),
			DataSource:           datasource,
			PrimaryName:          g.GetTranslation("agency", "agency_name", "en", a.Name),
			Website:              a.URL,
			Email:                a.Email,
			PhoneNumber:          a.Phone,
		}

		g.Agencies = append(g.Agencies, a)

		return ctdfOperator, operatorID
	}); err != nil {
		return datasets.DataImportReport{}, err
	}

	// TODO this mapping is hardcoding for the 1 UK datset and will need replacing later on to be more generic
	agencyNOCMapping := map[string]string{}
	agenciesMap := map[string]*Agency{}
	g.agencyOperatorRefs = map[string]string{}
	for _, agency := range g.Agencies {
		agenciesMap[agency.ID] = &agency

		if agency.NOC == "" {
			log.Debug().Str("agency", agency.ID).Msg("has no NOC mapping")
			operatorRef := fmt.Sprintf("%s-operator-%s", dataset.Identifier, agency.ID)
			if alias := dataset.OperatorAliases[operatorRef]; alias != "" {
				operatorRef = alias
			}
			g.agencyOperatorRefs[agency.ID] = operatorRef
			continue
		}
		agencyNOCMapping[agency.ID] = fmt.Sprintf("gb-noc-%s", agency.NOC)
		operatorRef := agencyNOCMapping[agency.ID]
		if alias := dataset.OperatorAliases[operatorRef]; alias != "" {
			operatorRef = alias
		}
		g.agencyOperatorRefs[agency.ID] = operatorRef
	}

	//// Stops ////
	// Read the hierarchy first: GTFS does not require parents to precede children.
	agencyTimezone := ""
	if len(g.Agencies) > 0 {
		agencyTimezone = g.Agencies[0].Timezone
	}
	g.stopLocations = map[string]ctdf.Location{}
	stopPlatforms := map[string]string{}
	g.stopNames = map[string]string{}
	g.stopChildren = map[string][]string{}
	g.fareStopRefs = map[string][]string{}
	evidence := map[string]stopEvidence{}
	stopTimezones := map[string]Stop{}
	if err := importObjectKeepingFile[Stop](g, "stops.txt", "stop timezones", false, func(s Stop) (any, string) {
		stopTimezones[s.ID] = Stop{Parent: s.Parent, Timezone: s.Timezone, Type: s.Type, Wheelchair: s.Wheelchair}
		g.stopNames[s.ID] = strings.TrimSpace(g.GetTranslation("stops", "stop_name", "en", s.Name))
		if s.PlatformCode != "" {
			stopPlatforms[s.ID] = s.PlatformCode
		}
		if validGTFSCoordinates(s.Longitude, s.Latitude) {
			g.stopLocations[s.ID] = ctdf.Location{Type: "Point", Coordinates: []float64{s.Longitude, s.Latitude}}
		}
		return nil, ""
	}); err != nil {
		return datasets.DataImportReport{}, fmt.Errorf("read GTFS stop timezones: %w", err)
	}
	//// Calendars ////
	g.calendarMapping = map[string]*Calendar{}
	g.calendarDateMapping = map[string][]*CalendarDate{}
	if g.fileMap["calendar.txt"] != "" {
		if err := importObject[Calendar](g, "calendar.txt", "calendars", false, func(c Calendar) (any, string) {
			g.calendarMapping[c.ServiceID] = &c

			return nil, ""
		}); err != nil {
			return datasets.DataImportReport{}, err
		}
	}
	if g.fileMap["calendar_dates.txt"] != "" {
		if err := importObject[CalendarDate](g, "calendar_dates.txt", "calendar_dates", false, func(c CalendarDate) (any, string) {
			g.calendarDateMapping[c.ServiceID] = append(g.calendarDateMapping[c.ServiceID], &c)

			return nil, ""
		}); err != nil {
			return datasets.DataImportReport{}, err
		}
	}

	//// Frequencies ////
	g.frequencies = map[string][]frequencyWindow{}
	invalidFrequencies := map[string]bool{}
	if _, exists := g.fileMap["frequencies.txt"]; exists {
		if err := importObject[Frequency](g, "frequencies.txt", "frequencies", false, func(f Frequency) (any, string) {
			start, startErr := parseGTFSTime(f.StartTime)
			end, endErr := parseGTFSTime(f.EndTime)
			if startErr != nil || endErr != nil {
				log.Warn().Str("trip", f.TripID).Msg("Skipping GTFS frequency with invalid time")
				invalidFrequencies[f.TripID] = true
				return nil, ""
			}
			if !start.Before(end) || f.HeadwaySeconds <= 0 {
				log.Warn().Str("trip", f.TripID).Msg("Skipping GTFS frequency with invalid window or headway")
				invalidFrequencies[f.TripID] = true
				return nil, ""
			}
			exactTimes, exactTimesErr := parseExactTimes(f.ExactTimes)
			if exactTimesErr != nil {
				log.Warn().Str("trip", f.TripID).Err(exactTimesErr).Msg("Skipping GTFS frequency with invalid exact_times")
				invalidFrequencies[f.TripID] = true
				return nil, ""
			}
			g.frequencies[f.TripID] = append(g.frequencies[f.TripID], frequencyWindow{StartTime: start, EndTime: end, HeadwaySeconds: f.HeadwaySeconds, ExactTimes: exactTimes})
			return nil, ""
		}); err != nil {
			return datasets.DataImportReport{}, err
		}
	}

	//// Shapes ////
	shapeStarted := time.Now()
	var shapeTracks map[string][]compactShapePoint
	if dataset.SupportedObjects.Journeys {
		var err error
		shapeTracks, err = g.loadShapeTracks()
		if err != nil {
			return datasets.DataImportReport{}, err
		}
	}
	trackStore := newJourneyTrackStore(dataset, datasource)
	for shapeID, track := range shapeTracks {
		if _, err := trackStore.Reference("shape:"+shapeID, materializeShapeTrack(track)); err != nil {
			return datasets.DataImportReport{}, err
		}
	}
	log.Info().Int("shapes", len(shapeTracks)).Dur("duration", time.Since(shapeStarted)).Msg("Processed GTFS shapes")
	shapeSnapCaches := make(map[string]map[string]cachedTrackSnap)
	shapeSnapCacheEntries := 0
	shapeSnapCacheEvictions := 0
	pathTrackCache := newBoundedPathPatternCache(maxPathPatternCacheEntries)
	pathPatternCacheHits := 0
	pathPatternCacheMisses := 0

	//// Routes / Services ////
	g.ctdfServices = map[string]*ctdf.Service{}
	g.routeMap = map[string]Route{}
	ignoredRouteOperators := map[string]string{}
	if err := importObject[Route](g, "routes.txt", "services_raw", false, func(r Route) (any, string) {
		g.routeMap[r.ID] = r
		serviceID := fmt.Sprintf("%s-service-%s", dataset.Identifier, r.ID)

		serviceName := g.GetTranslation("routes", "route_short_name", "en", r.ShortName)
		if serviceName == "" {
			serviceName = g.GetTranslation("routes", "route_long_name", "en", r.LongName)
		}

		operatorRef := agencyNOCMapping[r.AgencyID]
		if operatorRef == "" {
			operatorRef = fmt.Sprintf("%s-operator-%s", dataset.Identifier, r.AgencyID)
		}

		agencyName := ""
		if agency, ok := agenciesMap[r.AgencyID]; ok {
			agencyName = g.GetTranslation("agency", "agency_name", "en", agency.Name)
		}
		ignored := ignoreGTFSRoute(dataset.IgnoreObjects.Services, operatorRef, agencyName, r.ID, serviceName)
		if alias := dataset.OperatorAliases[operatorRef]; alias != "" {
			operatorRef = alias
		}
		if ignored {
			ignoredRouteOperators[r.ID] = operatorRef
			return nil, ""
		}

		ctdfService := &ctdf.Service{
			PrimaryIdentifier: serviceID,
			OtherIdentifiers: []string{
				fmt.Sprintf("gtfs-route-%s", r.ID),
			},
			CreationDateTime:     time.Now(),
			ModificationDateTime: time.Now(),
			DataSource:           datasource,
			ServiceName:          serviceName,
			Description:          r.Description,
			Website:              r.URL,
			NetworkRef:           gtfsNetworkReference(dataset.Identifier, r.NetworkID),
			OperatorRef:          operatorRef,
			Routes:               []ctdf.Route{},
			BrandColour:          r.Colour,
			SecondaryBrandColour: r.TextColour,
			TransportType:        convertTransportType(r.Type),
		}

		if routeTypeOverride != "" {
			ctdfService.TransportType = routeTypeOverride
		}
		g.ctdfServices[r.ID] = ctdfService

		return ctdfService, serviceID
	}); err != nil {
		return datasets.DataImportReport{}, err
	}

	//// Journeys / Trips ////
	var blocks journeyblocks.Index
	gtfsTrips := map[string]Trip{}
	shapeTripUseCounts := map[string]int{}
	tripStringPool := map[string]string{}
	internTripString := func(value string) string {
		if value == "" {
			return ""
		}
		if interned, exists := tripStringPool[value]; exists {
			return interned
		}
		tripStringPool[value] = value
		return value
	}
	// PERF(medium-risk): cache the parsed+formatted calendar date-range condition
	// value keyed by calendar ServiceID. Many trips share the same calendar, and the
	// original code re-parsed calendar.Start/calendar.End via time.Parse for every
	// trip. We cache the exact final string ("from:to") so results are byte-for-byte
	// identical to the previous per-trip computation, including how time.Parse errors
	// (zero time -> "0001-01-01") would format.
	calendarConditionCache := map[string]string{}

	buildJourney := func(t Trip) *ctdf.Journey {
		journeyID := fmt.Sprintf("%s-journey-%s", dataset.Identifier, t.ID)
		serviceID := fmt.Sprintf("%s-service-%s", dataset.Identifier, t.RouteID)
		operatorRef := g.ctdfServices[t.RouteID].OperatorRef

		availability := &ctdf.Availability{}
		// Calendar availability
		calendar, exists := g.calendarMapping[t.ServiceID]
		if exists {
			for _, day := range calendar.GetRunningDays() {
				availability.Match = append(availability.Match, ctdf.AvailabilityRule{
					Type:  ctdf.AvailabilityDayOfWeek,
					Value: day,
				})
			}

			// PERF(medium-risk): reuse the cached parsed/formatted date-range value
			// for this calendar instead of re-parsing the same Start/End strings for
			// every trip on the calendar. The cached string is produced by the exact
			// same time.Parse + Format pipeline, so the result is unchanged.
			conditionValue, cached := calendarConditionCache[t.ServiceID]
			if !cached {
				dateRunsFrom, _ := time.Parse("20060102", calendar.Start)
				dateRunsTo, _ := time.Parse("20060102", calendar.End)
				conditionValue = fmt.Sprintf("%s:%s", dateRunsFrom.Format("2006-01-02"), dateRunsTo.Format("2006-01-02"))
				calendarConditionCache[t.ServiceID] = conditionValue
			}

			availability.Condition = append(availability.Condition, ctdf.AvailabilityRule{
				Type:  ctdf.AvailabilityDateRange,
				Value: conditionValue,
			})
		}
		// Calendar dates availability
		// Performance Review [Set F] [PR041] [P2] (batch): The date-range string is cached above,
		// but every trip still parses all calendar_dates exceptions and rebuilds
		// identical availability rules for its ServiceID. Cache a validated immutable
		// calendar template per service and copy only when journey-specific changes
		// are needed; preserve exception precedence and frequency-clone independence.
		for _, calendarDate := range g.calendarDateMapping[t.ServiceID] {
			date, _ := time.Parse("20060102", calendarDate.Date)
			rule := ctdf.AvailabilityRule{
				Type:  ctdf.AvailabilityDate,
				Value: date.Format("2006-01-02"),
			}

			if calendarDate.ExceptionType == 1 {
				availability.Match = append(availability.Match, rule)
			} else if calendarDate.ExceptionType == 2 {
				availability.Exclude = append(availability.Exclude, rule)
			}
		}

		// Get the agency so we can lookup timezone
		// If its not set we'll just assume the first agency is the one we want to use
		var agency *Agency
		if route, exists := g.routeMap[t.RouteID]; exists {
			if a, exists := agenciesMap[route.AgencyID]; exists {
				agency = a
			}
		}
		if agency == nil && len(g.Agencies) > 0 {
			agency = &g.Agencies[0]
		}
		departureTimezone := ""
		if agency != nil {
			departureTimezone = agency.Timezone
		}

		// Put it all together again
		journey := &ctdf.Journey{
			PrimaryIdentifier: journeyID,
			OtherIdentifiers: map[string]string{
				"GTFS-TripID":    t.ID,
				"GTFS-RouteID":   t.RouteID,
				"GTFS-ServiceID": t.ServiceID,
			},
			CreationDateTime:     time.Now(),
			ModificationDateTime: time.Now(),
			DataSource:           datasource,
			ServiceRef:           serviceID,
			OperatorRef:          operatorRef,
			// Direction:            trip.DirectionID,
			Direction:            t.DirectionID,
			ShortName:            t.Name,
			WheelchairAccessible: t.WheelchairAccessible,
			BikesAllowed:         t.BikesAllowed,
			DestinationDisplay:   g.GetTranslation("trips", "trip_headsign", "en", t.Headsign),
			DepartureTimezone:    departureTimezone,
			Availability:         availability,
		}
		if status := gtfsAccessibilityStatus(strconv.FormatInt(int64(t.WheelchairAccessible), 10)); status != "" {
			journey.Accessibility = &ctdf.AccessibilityProfile{WheelchairAccess: status}
		}
		if t.VehicleJourneyCode != "" {
			journey.OtherIdentifiers["VehicleJourneyCode"] = t.VehicleJourneyCode
		}
		if t.TicketMachineJourneyCode != "" {
			journey.OtherIdentifiers["TicketMachineJourneyCode"] = t.TicketMachineJourneyCode
			journey.RealtimeIdentifiers = map[string]string{
				"TicketMachineJourneyCodeNormalized": ctdf.NormalizeTicketMachineJourneyCode(t.TicketMachineJourneyCode),
			}
		}

		if dataset.Identifier == nyct.SubwayDataset {
			if key := nyct.TripID(t.ID); key != "" {
				// Subway realtime IDs omit the schedule prefix. Retain the path
				// because origin time, route and direction can collide.
				journey.OtherIdentifiers["GTFS-TripID"] = key
			}
		}

		if t.BlockID != "" {
			journey.OtherIdentifiers["BlockNumber"] = t.BlockID
		}

		if len(shapeTracks[t.ShapeID]) > 1 {
			journey.TrackRef = trackStore.Identifier("shape:" + t.ShapeID)
		}

		return journey
	}

	if err := importObject[Trip](g, "trips.txt", database.JourneysRawCollectionName, false, func(t Trip) (any, string) {
		if prior, exists := gtfsTrips[t.ID]; exists {
			blocks.Reject(g.ctdfServices[prior.RouteID].OperatorRef, prior.BlockID)
			blocks.Reject("", t.BlockID)
		}
		if g.ctdfServices[t.RouteID] == nil {
			blocks.Reject(ignoredRouteOperators[t.RouteID], t.BlockID)
			log.Debug().Str("trip", t.ID).Str("route", t.RouteID).Msg("Cannot find service for this trip")
			return nil, ""
		}

		operatorRef := g.ctdfServices[t.RouteID].OperatorRef

		if util.ContainsString(dataset.IgnoreObjects.Services.ByOperator, operatorRef) {
			blocks.Reject(operatorRef, t.BlockID)
			return nil, ""
		}
		t.RouteID = internTripString(t.RouteID)
		t.ServiceID = internTripString(t.ServiceID)
		t.Headsign = internTripString(t.Headsign)
		t.BlockID = internTripString(t.BlockID)
		t.ShapeID = internTripString(t.ShapeID)

		if invalidFrequencies[t.ID] {
			blocks.Reject(operatorRef, t.BlockID)
		}
		windows := g.frequencies[t.ID]
		if len(windows) > 1 {
			sort.SliceStable(windows, func(i, j int) bool { return windows[i].StartTime.Before(windows[j].StartTime) })
		}
		for i, window := range windows {
			if window.ExactTimes != 1 || (i > 0 && window.StartTime.Before(windows[i-1].EndTime)) {
				blocks.Reject(operatorRef, t.BlockID)
				break
			}
		}
		gtfsTrips[t.ID] = t
		if t.ShapeID != "" {
			shapeTripUseCounts[t.ShapeID]++
		}

		return nil, ""
	}); err != nil {
		return datasets.DataImportReport{}, err
	}
	tripStringPool = nil

	//// Stop Times ////
	stopTimeGroups, err := newSortedStopTimeGroups(g.fileMap["stop_times.txt"])
	if err != nil {
		return datasets.DataImportReport{}, fmt.Errorf("GTFS dataset %s stop_times.txt: %w", dataset.Identifier, err)
	}
	defer stopTimeGroups.Close()

	journeyStarted := time.Now()
	journeys := database.NewWriteBatch(journeyBatchSize, 16<<20, func(models []mongo.WriteModel) error {
		// Track geometry must be durable before a journey batch can publish its refs.
		return flushGTFSJourneyBatch(trackStore, models)
	})
	importedJourneys := 0
	rejectedJourneys := 0
	rejectJourney := func(tripID string, err error) error {
		rejectedJourneys++
		if rejectedJourneys <= 5 {
			log.Warn().Err(err).Str("trip", tripID).Msg("Skipping GTFS journey with unresolved times")
		}
		return nil
	}
	serviceRouteKeys := make(map[string]map[routeEndpointPair]struct{}, len(g.ctdfServices))
	for routeID, service := range g.ctdfServices {
		keys := make(map[routeEndpointPair]struct{}, len(service.Routes))
		for _, route := range service.Routes {
			keys[routeEndpointPair{Origin: route.Origin, Destination: route.Destination}] = struct{}{}
		}
		serviceRouteKeys[routeID] = keys
	}

	useGBAtcoStopRef := strings.Contains(dataset.Identifier, "gb-dft-bods-gtfs-schedule-")
	datasetStopPrefix := fmt.Sprintf("%s-stop-", dataset.Identifier)

	if err := stopTimeGroups.Process(func(tripID string, stopTimes []StopTime) error {
		trip, exists := gtfsTrips[tripID]
		if !exists {
			log.Debug().Str("trip", tripID).Msg("Cannot find journey for this trip")
			return nil
		}
		if dataset.SupportedObjects.Stops {
			collectStopEvidence(evidence, stopTimezones, stopTimes, g.ctdfServices[trip.RouteID])
		}
		if len(stopTimes) > 1 {
			appendServiceRoute(g.ctdfServices[trip.RouteID], serviceRouteKeys[trip.RouteID], g.stopNames[stopTimes[0].StopID], g.stopNames[stopTimes[len(stopTimes)-1].StopID])
		}

		if !dataset.SupportedObjects.Journeys {
			delete(gtfsTrips, tripID)
			return nil
		}
		journey := buildJourney(trip)
		switch dataset.Identifier {
		case "my-data-gov-mybas-kangar-gtfs-schedule", "my-data-gov-mybas-kuching-gtfs-schedule":
			adjustMyBasDwell(stopTimes)
		}
		journey.Calls = make([]ctdf.JourneyCall, len(stopTimes))
		for index, stopTime := range stopTimes {
			arrivalTime, err := parseOptionalGTFSTime(stopTime.ArrivalTime)
			if err != nil {
				return rejectJourney(tripID, err)
			}
			departureTime, err := parseOptionalGTFSTime(stopTime.DepartureTime)
			if err != nil {
				return rejectJourney(tripID, err)
			}

			stopRef := datasetStopPrefix + stopTime.StopID
			if useGBAtcoStopRef {
				stopRef = fmt.Sprintf("gb-atco-%s", stopTime.StopID)
			}
			call := ctdf.JourneyCall{
				StopRef:             stopRef,
				Platform:            stopPlatforms[stopTime.StopID],
				GTFSStopSequence:    stopTime.StopSequence,
				HasGTFSStopSequence: true,
				Arrival:             arrivalTime,
				Departure:           departureTime,
				Activity:            gtfsStopTimeActivity(stopTime),
				Start:               index == 0,
				End:                 index == len(stopTimes)-1,
			}
			if index+1 < len(stopTimes) && stopTimes[index+1].StopHeadsign != "" {
				call.Outgoing = &ctdf.JourneyLeg{DestinationDisplay: stopTimes[index+1].StopHeadsign}
			}
			journey.Calls[index] = call
			if index == 0 {
				journey.DepartureTime = departureTime
			}
		}
		if err := ctdf.InterpolateMissingJourneyTimes(journey); err != nil {
			return rejectJourney(tripID, err)
		}

		patternHash := journeyPathPatternHash(trip.ShapeID, stopTimes)
		patternSplit, patternCached := pathTrackCache.Get(patternHash)
		if patternCached {
			pathPatternCacheHits++
			if patternSplit {
				trackStore.reused += journey.LegCount()
				journey.Track = nil
				journey.TrackRef = ""
				for index := 0; index+1 < len(journey.Calls); index++ {
					if journey.Calls[index].Outgoing == nil {
						journey.Calls[index].Outgoing = &ctdf.JourneyLeg{}
					}
					journey.Calls[index].Outgoing.TrackRef = trackStore.Identifier(fmt.Sprintf("shape-leg:%s:%x:%d", trip.ShapeID, patternHash, index))
				}
			}
		} else if compactTrack := shapeTracks[trip.ShapeID]; len(compactTrack) > 1 {
			pathPatternCacheMisses++
			journeyTrack := materializeShapeTrack(compactTrack)
			var snapCache map[string]cachedTrackSnap
			if len(stopTimes) <= maxShapeSnapCacheEntries {
				if shapeSnapCacheEntries+len(stopTimes) > maxShapeSnapCacheEntries {
					shapeSnapCaches = make(map[string]map[string]cachedTrackSnap)
					shapeSnapCacheEntries = 0
					shapeSnapCacheEvictions++
				}
				snapCache = shapeSnapCaches[trip.ShapeID]
				if snapCache == nil {
					snapCache = map[string]cachedTrackSnap{}
					shapeSnapCaches[trip.ShapeID] = snapCache
				}
			}
			snapCacheEntriesBefore := len(snapCache)
			if assignJourneyCallTracksCached(journey.Calls, stopTimes, g.stopLocations, journeyTrack, snapCache) {
				shapeSnapCacheEntries += len(snapCache) - snapCacheEntriesBefore
				// Every leg now owns an accurate slice of the shape, so avoid storing
				// the same geometry again at journey level. If splitting fails, the
				// complete journey track is intentionally retained as the fallback.
				journey.Track = nil
				journey.TrackRef = ""
				for index := 0; index+1 < len(journey.Calls); index++ {
					call := &journey.Calls[index]
					if call.Outgoing == nil {
						call.Outgoing = &ctdf.JourneyLeg{}
					}
					trackRef, err := trackStore.Reference(fmt.Sprintf("shape-leg:%s:%x:%d", trip.ShapeID, patternHash, index), call.Outgoing.Track)
					if err != nil {
						return fmt.Errorf("store GTFS shape leg track for trip %s: %w", tripID, err)
					}
					call.Outgoing.TrackRef = trackRef
					call.Outgoing.Track = nil
				}
				pathTrackCache.Put(patternHash, true)
			} else {
				shapeSnapCacheEntries += len(snapCache) - snapCacheEntriesBefore
				pathTrackCache.Put(patternHash, false)
			}
		}
		journey.RefreshStopRefs()

		if dataset.SupportedObjects.Journeys {
			// Insert one concrete journey for each frequency iteration. Frequency
			// trips are represented by their expanded journeys in CTDF; the base
			// template is never persisted.
			for _, expandedJourney := range expandJourneyForFrequencies(journey, g.frequencies[tripID]) {
				if err := expandedJourney.ValidatePath(); err != nil {
					return fmt.Errorf("validate GTFS journey %s: %w", expandedJourney.PrimaryIdentifier, err)
				}
				blocks.Add(expandedJourney)
				bsonRep, err := bson.Marshal(expandedJourney)
				if err != nil {
					return fmt.Errorf("marshal GTFS journey %s: %w", expandedJourney.PrimaryIdentifier, err)
				}
				replacementModel := mongo.NewReplaceOneModel()
				replacementModel.SetFilter(bson.M{"primaryidentifier": expandedJourney.PrimaryIdentifier})
				replacementModel.SetReplacement(bsonRep)
				replacementModel.SetUpsert(true)

				if err := journeys.Add(replacementModel, len(bsonRep)+len(expandedJourney.PrimaryIdentifier)); err != nil {
					return fmt.Errorf("flush GTFS journey batch: %w", err)
				}
				importedJourneys++
			}
		}

		delete(gtfsTrips, tripID)
		if trip.ShapeID != "" {
			shapeTripUseCounts[trip.ShapeID]--
			if shapeTripUseCounts[trip.ShapeID] <= 0 {
				delete(shapeTripUseCounts, trip.ShapeID)
				delete(shapeTracks, trip.ShapeID)
				if cache := shapeSnapCaches[trip.ShapeID]; cache != nil {
					shapeSnapCacheEntries -= len(cache)
					delete(shapeSnapCaches, trip.ShapeID)
				}
			}
		}
		return nil
	}); err != nil {
		return datasets.DataImportReport{}, err
	}
	if dataset.SupportedObjects.Journeys {
		if err := journeys.Flush(); err != nil {
			return datasets.DataImportReport{}, err
		}
		// Trips left in the map were missing stop times or failed interpolation.
		for _, trip := range gtfsTrips {
			blocks.Reject(g.ctdfServices[trip.RouteID].OperatorRef, trip.BlockID)
		}
		if err := blocks.Store(datasource); err != nil {
			return datasets.DataImportReport{}, err
		}
	}
	if err := trackStore.Flush(); err != nil {
		return datasets.DataImportReport{}, err
	}
	log.Info().Int("journeys", importedJourneys).Int("tracks", trackStore.unique).Dur("duration", time.Since(journeyStarted)).Msg("Wrote GTFS journeys and tracks")
	if dataset.SupportedObjects.Services {
		serviceRoutesQueue := NewDatabaseBatchProcessingQueue("services_raw", 1000)
		serviceRoutesQueue.Process()
		for _, service := range g.ctdfServices {
			sort.Slice(service.Routes, func(i, j int) bool {
				if service.Routes[i].Origin != service.Routes[j].Origin {
					return service.Routes[i].Origin < service.Routes[j].Origin
				}
				return service.Routes[i].Destination < service.Routes[j].Destination
			})
			payload, err := bson.Marshal(bson.M{"$set": service})
			if err != nil {
				return datasets.DataImportReport{}, errors.Join(err, serviceRoutesQueue.Wait())
			}
			model := mongo.NewUpdateOneModel().SetFilter(bson.M{"primaryidentifier": service.PrimaryIdentifier}).SetUpdate(payload).SetUpsert(true)
			serviceRoutesQueue.Add(model, len(payload)+len(service.PrimaryIdentifier))
		}
		if err := serviceRoutesQueue.Wait(); err != nil {
			return datasets.DataImportReport{}, err
		}
	}
	gtfsTrips = nil

	log.Info().Str("dataset", dataset.Identifier).
		Int("unique_tracks", trackStore.unique).
		Int("reused_tracks", trackStore.reused).
		Int("snap_cache_entries", shapeSnapCacheEntries).
		Int("snap_cache_evictions", shapeSnapCacheEvictions).
		Int("path_pattern_hits", pathPatternCacheHits).
		Int("path_pattern_misses", pathPatternCacheMisses).
		Int("path_pattern_cache_evictions", pathTrackCache.evictions).
		Msg("Finished GTFS journey track processing")

	if rejectedJourneys > 0 {
		log.Warn().Str("dataset", dataset.Identifier).Int("rejected_journeys", rejectedJourneys).Msg("GTFS journeys omitted because their times could not be resolved")
	}
	log.Info().Msg("Finished Journeys")

	// Write the stops once, after collecting modes from their scheduled calls.
	if err := importObject[Stop](g, "stops.txt", "stops_raw", dataset.SupportedObjects.Stops, func(s Stop) (any, string) {
		timezone := gtfsStopTimezone(s, stopTimezones, agencyTimezone)

		stopID := fmt.Sprintf("%s-stop-%s", dataset.Identifier, s.ID)
		if s.ZoneID != "" {
			g.fareStopRefs[s.ZoneID] = append(g.fareStopRefs[s.ZoneID], gtfsStopReference(dataset.Identifier, s.ID))
		}
		stopName := g.stopNames[s.ID]
		if s.Parent != "" {
			g.stopChildren[s.Parent] = append(g.stopChildren[s.Parent], s.ID)
		}
		ctdfStop := &ctdf.Stop{
			PrimaryIdentifier:    stopID,
			TransportTypes:       evidence[s.ID].modes,
			OtherIdentifiers:     []string{stopID},
			ModificationDateTime: time.Now(),
			DataSource:           datasource,
			PrimaryName:          stopName,
			Descriptor:           s.Description,
			Website:              s.URL,
			LocationType:         s.Type,
			PlatformCode:         s.PlatformCode,
			WheelchairBoarding:   s.Wheelchair,
			Active:               true,
			Timezone:             timezone,
		}
		if status := gtfsInheritedWheelchairStatus(s.ID, stopTimezones); status != "" {
			ctdfStop.Accessibility = &ctdf.AccessibilityProfile{WheelchairAccess: status}
		}
		if location, ok := g.stopLocations[s.ID]; ok {
			ctdfStop.Location = &location
		} else {
			log.Warn().
				Str("dataset", dataset.Identifier).
				Str("stop_id", s.ID).
				Float64("longitude", s.Longitude).
				Float64("latitude", s.Latitude).
				Msg("Skipping invalid GTFS stop coordinates")
		}
		if s.Parent != "" {
			ctdfStop.Associations = append(ctdfStop.Associations, &ctdf.Association{Type: "stop_group", AssociatedIdentifier: fmt.Sprintf("%s-stopgroup-%s", dataset.Identifier, s.Parent)})
		}
		return rawGTFSStop{Stop: ctdfStop, LinkServices: evidence[s.ID].services, LinkParentName: g.stopNames[s.Parent]}, stopID
	}); err != nil {
		return datasets.DataImportReport{}, fmt.Errorf("import GTFS stops: %w", err)
	}
	if dataset.SupportedObjects.Stops {
		if err := g.importAccessibilityPathways(dataset, stopTimezones); err != nil {
			return datasets.DataImportReport{}, fmt.Errorf("import GTFS accessibility pathways: %w", err)
		}
	}

	// Fares still need route, stop hierarchy, agency and calendar lookups.
	importedStops, importedServices := len(g.stopLocations), len(g.ctdfServices)
	g.stopLocations = nil
	g.ctdfServices = nil
	g.translationIndex = nil
	g.frequencies = nil
	fareReport := fareImportSummary{}
	if dataset.SupportedObjects.Fares {
		started := time.Now()
		fareReport = g.importFareDataBestEffort(dataset, datasource)
		log.Info().Dur("duration", time.Since(started)).Msg("Processed GTFS fares")
	}

	return datasets.DataImportReport{
		ImportedOperators:           len(g.Agencies),
		ImportedStops:               importedStops,
		ImportedServices:            importedServices,
		ImportedJourneys:            importedJourneys,
		FareDataPresent:             fareReport.Present,
		FareDataImportFailed:        fareReport.ImportFailed,
		ImportedFareLocations:       fareReport.Locations,
		ImportedFareProducts:        fareReport.Products,
		ImportedFareOffers:          fareReport.Offers,
		ImportedFareRules:           fareReport.Rules,
		ImportedFareMedia:           fareReport.Media,
		ImportedFareRiderCategories: fareReport.Riders,
		ImportedFareTariffs:         fareReport.Tariffs,
		ImportedFareNetworks:        fareReport.Networks,
		ImportedFareRouteNetworks:   fareReport.RouteNetworks,
		ImportedFareTimeframes:      fareReport.Timeframes,
		ImportedFareLegJoins:        fareReport.LegJoins,
		ImportedFareTransferRules:   fareReport.Transfers,
	}, nil
}

func (gtfs *Schedule) GetTranslation(table string, field string, language string, originalValue string) string {
	if translation, exists := gtfs.translationIndex[table+"\x00"+field+"\x00"+language+"\x00"+originalValue]; exists {
		return translation
	}

	return originalValue
}

var routeTypeMapping = map[int]ctdf.TransportType{
	0:    ctdf.TransportTypeTram,
	1:    ctdf.TransportTypeMetro,
	2:    ctdf.TransportTypeRail,
	3:    ctdf.TransportTypeBus,
	4:    ctdf.TransportTypeFerry,
	5:    ctdf.TransportTypeTram,
	6:    ctdf.TransportTypeCableCar,
	7:    ctdf.TransportTypeFunicular,
	11:   ctdf.TransportTypeBus,  // Trolleybus
	12:   ctdf.TransportTypeRail, // Monorail
	200:  ctdf.TransportTypeCoach,
	800:  ctdf.TransportTypeBus, // Extended trolleybus
	1000: ctdf.TransportTypeFerry,
	// 1100: ctdf.TransportTypeAir,
	1200: ctdf.TransportTypeFerry,
	1400: ctdf.TransportTypeFunicular,
	1501: ctdf.TransportTypeTaxiBus,
}

func convertTransportType(intType int) ctdf.TransportType {
	transportType := routeTypeMapping[intType]
	if transportType != "" {
		return transportType
	}

	// Extended https://developers.google.com/transit/gtfs/reference/extended-route-types
	if intType >= 100 && intType <= 117 {
		return ctdf.TransportTypeRail
	} else if intType >= 200 && intType <= 209 {
		return ctdf.TransportTypeCoach
	} else if intType >= 400 && intType <= 405 {
		return ctdf.TransportTypeMetro
	} else if intType >= 700 && intType <= 716 {
		return ctdf.TransportTypeBus
	} else if intType >= 900 && intType <= 906 {
		return ctdf.TransportTypeTram
	} else if intType >= 1000 && intType <= 1021 {
		// Extended water transport submodes used by NeTEx exporters such as
		// Entur (e.g. 1004 local car ferry, 1014 passenger high-speed ferry).
		return ctdf.TransportTypeFerry
	} else if intType >= 1300 && intType <= 1307 {
		return ctdf.TransportTypeCableCar
	} else if intType >= 1500 && intType <= 1507 {
		return ctdf.TransportTypeTaxi
	} else {
		return ctdf.TransportTypeUnknown
	}
}

func gtfsStopTimeActivity(stopTime StopTime) []ctdf.JourneyPathItemActivity {
	// Type 1 forbids the action. Types 2 and 3 still allow it by arrangement.
	activity := make([]ctdf.JourneyPathItemActivity, 0, 2)
	if stopTime.DropOffType != 1 {
		activity = append(activity, ctdf.JourneyPathItemActivitySetdown)
	}
	if stopTime.PickupType != 1 {
		activity = append(activity, ctdf.JourneyPathItemActivityPickup)
	}
	if len(activity) == 0 {
		activity = append(activity, ctdf.JourneyPathItemActivityPass)
	}
	return activity
}

// BAS.MY assigns some adjacent stops the same estimated :00 arrival and
// :10 departure. Preserve departures and trim only the overlapping dwell.
// Work backwards so a run of three or more still compares the original times.
func adjustMyBasDwell(calls []StopTime) {
	for i := len(calls) - 1; i > 0; i-- {
		prev, call := &calls[i-1], &calls[i]
		if call.StopID == prev.StopID || call.ArrivalTime != prev.ArrivalTime || call.DepartureTime != prev.DepartureTime {
			continue
		}
		if minute, ok := strings.CutSuffix(call.ArrivalTime, ":00"); ok && call.DepartureTime == minute+":10" {
			call.ArrivalTime = call.DepartureTime
		}
	}
}

func parseOptionalGTFSTime(timestamp string) (ctdf.ServiceTime, error) {
	if strings.TrimSpace(timestamp) == "" {
		return ctdf.ServiceTime{}, nil
	}
	return parseGTFSTime(timestamp)
}

func parseGTFSTime(timestamp string) (ctdf.ServiceTime, error) {
	splitTimestamp := strings.Split(timestamp, ":")
	if len(splitTimestamp) != 3 {
		return ctdf.ServiceTime{}, fmt.Errorf("invalid GTFS time %q", timestamp)
	}
	hour, err := strconv.Atoi(splitTimestamp[0])
	if err != nil {
		return ctdf.ServiceTime{}, err
	}
	minute, minuteErr := strconv.Atoi(splitTimestamp[1])
	second, secondErr := strconv.Atoi(splitTimestamp[2])
	if minuteErr != nil || secondErr != nil || hour < 0 || minute < 0 || minute > 59 || second < 0 || second > 59 {
		return ctdf.ServiceTime{}, fmt.Errorf("invalid GTFS time %q", timestamp)
	}
	return ctdf.ServiceTimeAt(hour, minute, second), nil
}

func parseExactTimes(value string) (int8, error) {
	switch strings.TrimSpace(value) {
	case "", "0":
		return 0, nil
	case "1":
		return 1, nil
	default:
		return 0, fmt.Errorf("invalid exact_times value %q", value)
	}
}

func expandJourneyForFrequencies(journey *ctdf.Journey, windows []frequencyWindow) []*ctdf.Journey {
	// Performance Review [Set O] [PR042] [P2] (batch): All frequency occurrences and cloned paths
	// are materialised before the bounded writer sees the first one. Retained memory
	// scales with occurrence count times path length. Yield occurrences incrementally
	// into the writer and validate a per-template expansion budget; preserve stable
	// start-time IDs, >24h times and non-overlapping window semantics. Measure peak heap
	// with dense frequency windows as well as ordinary scheduled trips.
	if journey == nil {
		return nil
	}
	if len(windows) == 0 {
		return []*ctdf.Journey{journey}
	}

	orderedWindows := append([]frequencyWindow(nil), windows...)
	sort.SliceStable(orderedWindows, func(i, j int) bool {
		return orderedWindows[i].StartTime.Before(orderedWindows[j].StartTime)
	})

	templateDepartureTime := journey.DepartureTime
	if templateDepartureTime.IsZero() && len(journey.Calls) > 0 {
		templateDepartureTime = journey.Calls[0].Departure
	}

	expanded := make([]*ctdf.Journey, 0)
	var previousWindowEnd ctdf.ServiceTime
	for _, window := range orderedWindows {
		if window.HeadwaySeconds <= 0 || !window.StartTime.Before(window.EndTime) {
			continue
		}
		// GTFS frequency windows for a trip must not overlap. Keep the first
		// ordered window if malformed input violates that rule; a window may
		// legitimately begin exactly when the previous one ends.
		if !previousWindowEnd.IsZero() && window.StartTime.Before(previousWindowEnd) {
			continue
		}
		previousWindowEnd = window.EndTime

		for occurrenceStart := window.StartTime; occurrenceStart.Before(window.EndTime); occurrenceStart = occurrenceStart.Add(time.Duration(window.HeadwaySeconds) * time.Second) {
			occurrence := cloneJourneyWithTimeShift(journey, occurrenceStart.Sub(templateDepartureTime))
			occurrence.PrimaryIdentifier = fmt.Sprintf("%s-frequency-%d", journey.PrimaryIdentifier, gtfsTimeSeconds(occurrenceStart))
			if occurrence.OtherIdentifiers == nil {
				occurrence.OtherIdentifiers = map[string]string{}
			}
			occurrence.OtherIdentifiers["GTFS-TripStartTime"] = occurrenceStart.String()
			expanded = append(expanded, occurrence)
		}
	}

	return expanded
}

func cloneJourneyWithTimeShift(journey *ctdf.Journey, offset time.Duration) *ctdf.Journey {
	clone := *journey

	if journey.OtherIdentifiers != nil {
		clone.OtherIdentifiers = make(map[string]string, len(journey.OtherIdentifiers))
		for key, value := range journey.OtherIdentifiers {
			clone.OtherIdentifiers[key] = value
		}
	}
	if journey.RealtimeIdentifiers != nil {
		clone.RealtimeIdentifiers = make(map[string]string, len(journey.RealtimeIdentifiers))
		for key, value := range journey.RealtimeIdentifiers {
			clone.RealtimeIdentifiers[key] = value
		}
	}
	if journey.Availability != nil {
		availability := *journey.Availability
		availability.Match = append([]ctdf.AvailabilityRule(nil), journey.Availability.Match...)
		availability.MatchSecondary = append([]ctdf.AvailabilityRule(nil), journey.Availability.MatchSecondary...)
		availability.Condition = append([]ctdf.AvailabilityRule(nil), journey.Availability.Condition...)
		availability.Exclude = append([]ctdf.AvailabilityRule(nil), journey.Availability.Exclude...)
		clone.Availability = &availability
	}
	if journey.Calls != nil {
		clone.Calls = make([]ctdf.JourneyCall, len(journey.Calls))
		for index, call := range journey.Calls {
			callClone := call
			if !callClone.Arrival.IsZero() {
				callClone.Arrival = callClone.Arrival.Add(offset)
			}
			if !callClone.Departure.IsZero() {
				callClone.Departure = callClone.Departure.Add(offset)
			}
			if call.Outgoing != nil {
				outgoing := *call.Outgoing
				callClone.Outgoing = &outgoing
			}
			clone.Calls[index] = callClone
		}
	}
	if !journey.DepartureTime.IsZero() {
		clone.DepartureTime = journey.DepartureTime.Add(offset)
	} else if len(journey.Calls) > 0 && !journey.Calls[0].Departure.IsZero() {
		clone.DepartureTime = journey.Calls[0].Departure.Add(offset)
	}
	return &clone
}

func gtfsTimeSeconds(value ctdf.ServiceTime) int64 {
	return int64(value.Offset() / time.Second)
}

func gtfsStopReference(datasetIdentifier string, stopID string) string {
	if strings.Contains(datasetIdentifier, "gb-dft-bods-gtfs-schedule-") {
		return fmt.Sprintf("gb-atco-%s", stopID)
	}
	return fmt.Sprintf("%s-stop-%s", datasetIdentifier, stopID)
}

func convertTransferType(value int8) ctdf.StopTransferType {
	switch value {
	case 1:
		return ctdf.StopTransferTypeTimed
	case 2:
		return ctdf.StopTransferTypeMinimumTime
	case 3:
		return ctdf.StopTransferTypeForbidden
	case 4:
		return ctdf.StopTransferTypeInSeat
	default:
		return ctdf.StopTransferTypeRecommended
	}
}

// LinkServices is only used when comparing raw stops.
type rawGTFSStop struct {
	*ctdf.Stop     `bson:",inline"`
	LinkServices   []string `bson:",omitempty"`
	LinkParentName string   `bson:",omitempty"`
}

// A route label is supporting evidence only. Never equate direction_id across feeds.
type stopEvidence struct {
	modes    []ctdf.TransportType
	services []string
}

func collectStopEvidence(out map[string]stopEvidence, stops map[string]Stop, calls []StopTime, service *ctdf.Service) {
	for _, call := range calls {
		for _, id := range []string{call.StopID, stops[call.StopID].Parent} {
			if id == "" {
				continue
			}
			e := out[id]
			if !slices.Contains(e.modes, service.TransportType) {
				e.modes = append(e.modes, service.TransportType)
				slices.Sort(e.modes)
			}
			if label := service.ServiceName; label != "" && (len(e.services) < 8 || label < e.services[7]) && !slices.Contains(e.services, label) {
				e.services = append(e.services, label)
				slices.Sort(e.services)
				e.services = e.services[:min(8, len(e.services))]
			}
			out[id] = e
		}
	}
}
