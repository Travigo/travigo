package datalinker

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataaggregator/source/cachedresults"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/datasetversion"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

type OldLinker interface {
	GetBaseCollectionName() string
	Run() error
}

type Linker[T ctdf.LinkableRecord] struct {
	objectName  string
	aggregation mongo.Pipeline
}

func NewLinker[T ctdf.LinkableRecord](objectName string, aggregation mongo.Pipeline) Linker[T] {
	return Linker[T]{
		objectName:  objectName,
		aggregation: aggregation,
	}
}
func (l Linker[T]) GetBaseCollectionName() string {
	return fmt.Sprintf("%ss", l.objectName)
}

func (l Linker[T]) Run() error {
	return l.RunWithForce(false)
}

func (l Linker[T]) RunWithForce(force bool) error {
	ctx := context.Background()
	var stopChangeToken string
	var stopStagingCollectionName string
	var stopPublicationFinished bool
	if l.objectName == "stop" {
		var err error
		stopChangeToken, stopStagingCollectionName, err = beginLinkedStopChangePublicationWithForce(ctx, force)
		if err != nil {
			return err
		}
		stopHeartbeat := maintainLinkedStopChangeLease(ctx, stopChangeToken)
		defer func() {
			stopHeartbeat()
			if !stopPublicationFinished {
				if err := releaseLinkedStopChangePublication(ctx, stopChangeToken); err != nil {
					log.Error().Err(err).Msg("Failed to release stop-change publication")
				}
			}
		}()
	}
	liveCollectionName := l.GetBaseCollectionName()
	rawCollectionName := fmt.Sprintf("%s_raw", liveCollectionName)
	stagingCollectionName := fmt.Sprintf("%s_staging", liveCollectionName)
	if stopStagingCollectionName != "" {
		stagingCollectionName = stopStagingCollectionName
	}

	rawCollection := database.GetCollection(rawCollectionName)
	stagingCollection := database.GetCollection(stagingCollectionName)

	dropCollection(stagingCollectionName)
	defer dropCollection(stagingCollectionName)

	if err := copyCollection(rawCollectionName, stagingCollectionName); err != nil {
		return err
	}
	if l.objectName == "service" {
		if _, err := stagingCollection.Indexes().CreateOne(ctx, mongo.IndexModel{Keys: bson.D{{Key: "primaryidentifier", Value: 1}}}); err != nil {
			return fmt.Errorf("index staged services: %w", err)
		}
	}
	if l.objectName == "stop" {
		if err := database.EnsureStopStagingIndexes(ctx, stagingCollectionName); err != nil {
			return fmt.Errorf("index staged stops: %w", err)
		}
	}

	if err := l.mergeStaged(ctx, rawCollection, stagingCollection); err != nil {
		return err
	}
	// Delete any remaining manual merge entries from staging
	if _, err := stagingCollection.DeleteMany(ctx, bson.M{"primaryidentifier": bson.M{"$regex": "^travigo-internalmerge-"}}); err != nil {
		return fmt.Errorf("remove staged merge markers: %w", err)
	}

	if l.objectName == "service" {
		if err := enrichStagedServices(context.Background(), stagingCollection); err != nil {
			return err
		}
	}
	if l.objectName == "stop" {
		if err := publishLinkedStops(ctx, stagingCollection, database.GetCollection(liveCollectionName), stopChangeToken); err != nil {
			return err
		}
		stopPublicationFinished = true
	} else if err := copyCollection(stagingCollectionName, liveCollectionName); err != nil {
		return err
	}

	if l.objectName == "service" {
		cachedresults.DeletePrefix(cachedresults.ServicesByStopPrefix + "*")
	}

	compactLinkedCollections(context.Background(), rawCollectionName, liveCollectionName)

	return datasetversion.Upsert(context.Background(), ctdf.DatasetVersion{
		Dataset:      datasetversion.LinkerDataset(l.objectName),
		LastModified: time.Now(),
	})
}

func (l Linker[T]) mergeStaged(ctx context.Context, rawCollection, stagingCollection *mongo.Collection) error {
	mergeGroups, err := l.linkGroups(ctx, rawCollection, nil)
	if err != nil {
		return err
	}
	started := time.Now()
	written := 0
	writes := database.NewWriteBatch(1000, 8<<20, func(models []mongo.WriteModel) error {
		if _, err := stagingCollection.BulkWrite(ctx, models); err != nil {
			return fmt.Errorf("write staged %s records: %w", l.objectName, err)
		}
		written += len(models)
		return nil
	})
	owners := map[string]string{}
	for len(mergeGroups) > 0 {
		n := linkerBatchLength(mergeGroups, 1000)
		if err := l.mergeBatch(ctx, rawCollection, mergeGroups[:n], writes, owners); err != nil {
			return err
		}
		clear(mergeGroups[:n])
		mergeGroups = mergeGroups[n:]
	}
	if err := writes.Flush(); err != nil {
		return err
	}
	if l.objectName == "stop" {
		if err := applyStopAccessibility(ctx, stagingCollection, owners); err != nil {
			return fmt.Errorf("apply stop accessibility: %w", err)
		}
		if err := restoreStopIDs(ctx, rawCollection, stagingCollection, owners); err != nil {
			return fmt.Errorf("restore linked stop IDs: %w", err)
		}
		if err := resolveBoardingAliases(ctx, stagingCollection, owners); err != nil {
			return fmt.Errorf("resolve boarding aliases: %w", err)
		}
	}
	log.Info().Int("operations", written).Dur("duration", time.Since(started)).Msg("Wrote linked records")
	return nil
}

// Connected components are indivisible. Only a single oversized component
// can exceed the read budget, and its MongoDB queries are still paged.
func linkerBatchLength(groups [][]string, limit int) int {
	count := 0
	for i, group := range groups {
		if i > 0 && count+len(group) > limit {
			return i
		}
		count += len(group)
	}
	return len(groups)
}

func (l Linker[T]) mergeBatch(ctx context.Context, rawCollection *mongo.Collection, mergeGroups [][]string, writes *database.WriteBatch, owners map[string]string) error {
	primaryRecordsByIdentifier, err := loadLinkerPrimaryRecords[T](ctx, rawCollection, mergeGroups)
	if err != nil {
		return fmt.Errorf("batch load %s linker records: %w", l.objectName, err)
	}
	for _, mergeGroup := range mergeGroups {
		if len(mergeGroup) == 0 {
			continue
		}

		// Filter for manual ones
		var mergeGroupFiltered []string
		for _, id := range mergeGroup {
			if !strings.HasPrefix(id, "travigo-internalmerge-") {
				mergeGroupFiltered = append(mergeGroupFiltered, id)
			}
		}

		// Get the primary records so we can do the actual merging with them.
		// The batch lookup avoids a MongoDB read per identifier.
		var primaryRecords []T
		for _, id := range mergeGroupFiltered {
			if record, ok := primaryRecordsByIdentifier[id]; ok {
				primaryRecords = append(primaryRecords, record)
			}
		}

		if len(primaryRecords) == 0 {
			continue
		}

		// Now delete all the records that are being filtered
		for _, id := range mergeGroup {
			deleteModel := mongo.NewDeleteOneModel()
			deleteModel.SetFilter(bson.M{"primaryidentifier": id})
			if err := writes.Add(deleteModel, len(id)); err != nil {
				return err
			}
		}

		var sources []string
		newRecord := primaryRecords[0]
		if l.objectName == "stop" {
			stops := make([]*ctdf.Stop, 0, len(primaryRecords))
			for _, r := range primaryRecords {
				stops = append(stops, any(r).(*ctdf.Stop))
				sources = append(sources, r.GetPrimaryIdentifier())
			}
			for _, id := range mergeGroup {
				if v, ok := primaryRecordsByIdentifier[id]; ok {
					stop := any(v).(*ctdf.Stop)
					for _, alias := range stop.OtherIdentifiers {
						if !strings.HasPrefix(alias, "travigo-internalmerge-") {
							mergeGroupFiltered = append(mergeGroupFiltered, alias)
						}
					}
				}
			}
			mergeGroupFiltered = uniqueSortedStrings(mergeGroupFiltered)
			slices.Sort(sources)
			newRecord = any(mergeStops(stops)).(T)
		} else {
			sort.SliceStable(primaryRecords, func(i, j int) bool {
				a, b := primaryRecords[i].GetCreationDateTime(), primaryRecords[j].GetCreationDateTime()
				return !a.IsZero() && a.Before(b)
			})
			newRecord = primaryRecords[0]
		}

		// Generate an ID for the record
		idHasher := sha256.New()
		if len(sources) > 0 {
			// A split must not reuse the old group's ID for whichever half
			// happens to contain its lexicographically first stop.
			for _, id := range sources {
				fmt.Fprintf(idHasher, "%d:", len(id))
				primaryRecordsByIdentifier[id].GenerateDeterministicID(idHasher)
			}
		} else {
			newRecord.GenerateDeterministicID(idHasher)
		}

		idHash := fmt.Sprintf("%x", idHasher.Sum(nil))[:28]
		newRecord.SetPrimaryIdentifier(fmt.Sprintf("tmr-%s-%s", l.objectName, idHash))

		if !slices.Contains(mergeGroupFiltered, newRecord.GetPrimaryIdentifier()) {
			mergeGroupFiltered = append(mergeGroupFiltered, newRecord.GetPrimaryIdentifier())
		}
		newRecord.SetOtherIdentifiers(mergeGroupFiltered)

		// insert new
		insertModel := mongo.NewInsertOneModel()
		var document any = newRecord
		if len(sources) > 0 {
			for _, id := range sources {
				owners[id] = newRecord.GetPrimaryIdentifier()
			}
			// Missing active means eligible to legacy transfer readers.
			stop := any(newRecord).(*ctdf.Stop)
			document = struct {
				*ctdf.Stop `bson:",inline"`
				Active     bool
				Sources    []string `bson:"_linksources"`
			}{stop, stop.Active, sources}
		}
		bsonRep, err := bson.Marshal(document)
		if err != nil {
			return fmt.Errorf("encode linked %s: %w", l.objectName, err)
		}
		insertModel.SetDocument(bsonRep)
		if err := writes.Add(insertModel, len(bsonRep)); err != nil {
			return err
		}
	}
	return nil
}

func mergeLinkedStopAccessibility(target, source *ctdf.Stop) {
	target.Accessibility = mergeAccessibilityProfile(target.Accessibility, source.Accessibility)
	pathwayIDs := make(map[string]bool, len(target.AccessibilityPathways))
	for _, pathway := range target.AccessibilityPathways {
		pathwayIDs[pathway.Identifier] = true
	}
	for _, pathway := range source.AccessibilityPathways {
		if pathwayIDs[pathway.Identifier] {
			continue
		}
		target.AccessibilityPathways = append(target.AccessibilityPathways, pathway)
		pathwayIDs[pathway.Identifier] = true
	}
	platformsByID := make(map[string]*ctdf.StopPlatform, len(target.Platforms))
	for _, platform := range target.Platforms {
		if platform != nil {
			platformsByID[platform.PrimaryIdentifier] = platform
		}
	}
	for _, platform := range source.Platforms {
		if platform == nil {
			continue
		}
		if targetPlatform := platformsByID[platform.PrimaryIdentifier]; targetPlatform != nil {
			targetPlatform.Accessibility = mergeAccessibilityProfile(targetPlatform.Accessibility, platform.Accessibility)
		} else {
			target.Platforms = append(target.Platforms, platform)
			platformsByID[platform.PrimaryIdentifier] = platform
		}
	}
}

func mergeAccessibilityProfile(target, source *ctdf.AccessibilityProfile) *ctdf.AccessibilityProfile {
	if target == nil {
		return source
	}
	if source == nil {
		return target
	}
	if target.MobilityImpairedAccess == "" {
		target.MobilityImpairedAccess = source.MobilityImpairedAccess
	}
	if target.WheelchairAccess == "" {
		target.WheelchairAccess = source.WheelchairAccess
	}
	if target.StepFreeAccess == "" {
		target.StepFreeAccess = source.StepFreeAccess
	}
	if target.LiftFreeAccess == "" {
		target.LiftFreeAccess = source.LiftFreeAccess
	}
	if target.EscalatorFreeAccess == "" {
		target.EscalatorFreeAccess = source.EscalatorFreeAccess
	}
	if target.ServicesUsuallyAccessible == "" {
		target.ServicesUsuallyAccessible = source.ServicesUsuallyAccessible
	}
	if target.LowFloor == "" {
		target.LowFloor = source.LowFloor
	}
	if target.Ramp == "" {
		target.Ramp = source.Ramp
	}
	if target.Hoist == "" {
		target.Hoist = source.Hoist
	}
	if target.AssistanceAvailable == "" && target.AssistanceAvailabilityCondition == "" {
		target.AssistanceAvailable = source.AssistanceAvailable
		target.AssistanceAvailabilityCondition = source.AssistanceAvailabilityCondition
	}
	if target.HighFloor == "" {
		target.HighFloor = source.HighFloor
	}
	if target.HoistOperatingRadius == "" {
		target.HoistOperatingRadius = source.HoistOperatingRadius
	}
	if target.RampBearingCapacity == "" {
		target.RampBearingCapacity = source.RampBearingCapacity
	}
	if len(target.SuitableFor) == 0 {
		target.SuitableFor = source.SuitableFor
	}
	if len(target.AssistanceTimes) == 0 {
		target.AssistanceTimes = source.AssistanceTimes
	}
	if target.AssistanceOperatorRef == "" {
		target.AssistanceOperatorRef = source.AssistanceOperatorRef
	}
	if target.AssistanceBookingPhoneNumber == "" {
		target.AssistanceBookingPhoneNumber = source.AssistanceBookingPhoneNumber
	}
	if target.AssistanceRequired == "" {
		target.AssistanceRequired = source.AssistanceRequired
	}
	if target.AssistedBoardingLocation == "" {
		target.AssistedBoardingLocation = source.AssistedBoardingLocation
	}
	if target.AudioInformation == "" {
		target.AudioInformation = source.AudioInformation
	}
	if target.AudioForHearingImpaired == "" {
		target.AudioForHearingImpaired = source.AudioForHearingImpaired
	}
	if target.VisualInformation == "" {
		target.VisualInformation = source.VisualInformation
	}
	if target.VisualForVisuallyImpaired == "" {
		target.VisualForVisuallyImpaired = source.VisualForVisuallyImpaired
	}
	if target.TactileGuidance == "" {
		target.TactileGuidance = source.TactileGuidance
	}
	if target.LargePrintInformation == "" {
		target.LargePrintInformation = source.LargePrintInformation
	}
	if target.GuideDogsAllowed == "" {
		target.GuideDogsAllowed = source.GuideDogsAllowed
	}
	if target.AutomaticDoors == "" {
		target.AutomaticDoors = source.AutomaticDoors
	}
	if target.WheelchairAreas == nil {
		target.WheelchairAreas = source.WheelchairAreas
	}
	if target.WheelchairBookingRequired == nil {
		target.WheelchairBookingRequired = source.WheelchairBookingRequired
	}
	if target.NumberOfSteps == nil {
		target.NumberOfSteps = source.NumberOfSteps
	}
	if target.BoardingHeight == "" {
		target.BoardingHeight = source.BoardingHeight
	}
	if target.PlatformGap == "" {
		target.PlatformGap = source.PlatformGap
	}
	if target.AccessAreaWidth == "" {
		target.AccessAreaWidth = source.AccessAreaWidth
	}
	if target.AccessAreaHeight == "" {
		target.AccessAreaHeight = source.AccessAreaHeight
	}
	if target.WheelchairTurningCircle == "" {
		target.WheelchairTurningCircle = source.WheelchairTurningCircle
	}
	if target.Note == "" {
		target.Note = source.Note
	}
	if target.InformationURL == "" {
		target.InformationURL = source.InformationURL
	}
	return target
}

func copyLinkedStopsWithPublicationToken(ctx context.Context, staging *mongo.Collection, destination, token string) error {
	pipeline := mongo.Pipeline{
		bson.D{{Key: "$unset", Value: bson.A{"linkservices", "linkparentname"}}},
		bson.D{{Key: "$set", Value: bson.M{"_linkerpublicationtoken": token}}},
		bson.D{{Key: "$out", Value: destination}},
	}
	cursor, err := staging.Aggregate(ctx, pipeline)
	if err != nil {
		return fmt.Errorf("publish token-stamped linked stops: %w", err)
	}
	defer cursor.Close(ctx)
	return cursor.Err()
}

// Resolve overlaps as the aggregation cursor advances. Each identifier
// belongs to exactly one group, even when a later row bridges several groups.
type identifierGroups struct {
	groups [][]string
	owner  map[string]int
}

func newIdentifierGroups() *identifierGroups {
	return &identifierGroups{owner: make(map[string]int)}
}

func (g *identifierGroups) add(ids []string) {
	base := len(g.groups)
	for _, id := range ids {
		if i, ok := g.owner[id]; ok && i < base {
			base = i
		}
	}
	if base == len(g.groups) {
		g.groups = append(g.groups, nil)
	}
	// Keep existing component members before new identifiers for stable tie breaking.
	for _, id := range ids {
		if i, ok := g.owner[id]; ok && i != base {
			for _, member := range g.groups[i] {
				g.owner[member] = base
			}
			g.groups[base] = append(g.groups[base], g.groups[i]...)
			g.groups[i] = nil
		}
	}
	for _, id := range ids {
		if _, known := g.owner[id]; id != "" && !known {
			g.groups[base] = append(g.groups[base], id)
			g.owner[id] = base
		}
	}
}

func (g *identifierGroups) finish() [][]string {
	g.owner = nil
	return slices.DeleteFunc(g.groups, func(group []string) bool { return len(group) == 0 })
}

func loadLinkerPrimaryRecords[T ctdf.LinkableRecord](ctx context.Context, collection *mongo.Collection, groups [][]string) (map[string]T, error) {
	identifiers := []string{}
	for _, group := range groups {
		identifiers = append(identifiers, group...)
	}

	recordsByIdentifier := make(map[string]T, len(identifiers))
	const batchSize = 1000
	for start := 0; start < len(identifiers); start += batchSize {
		end := start + batchSize
		if end > len(identifiers) {
			end = len(identifiers)
		}

		cursor, err := collection.Find(ctx, bson.M{"primaryidentifier": bson.M{"$in": identifiers[start:end]}})
		if err != nil {
			return nil, err
		}
		for cursor.Next(ctx) {
			var record T
			if err := cursor.Decode(&record); err != nil {
				cursor.Close(ctx)
				return nil, err
			}
			recordsByIdentifier[record.GetPrimaryIdentifier()] = record
		}
		if err := cursor.Err(); err != nil {
			cursor.Close(ctx)
			return nil, err
		}
		cursor.Close(ctx)
	}

	return recordsByIdentifier, nil
}

func (l Linker[T]) linkGroups(ctx context.Context, rawCollection *mongo.Collection, report *json.Encoder) ([][]string, error) {
	if report == nil {
		log.Info().Msg("Fetching aggregate records started")
	}

	// Get matching records
	cursor, err := rawCollection.Aggregate(ctx, l.aggregation)
	if err != nil {
		return nil, fmt.Errorf("aggregate %s for linking: %w", rawCollection.Name(), err)
	}

	defer cursor.Close(ctx)

	groups := newIdentifierGroups()

	for cursor.Next(ctx) {
		var aggregatedRecords struct {
			Records []struct {
				PrimaryIdentifier, Dataset string
				OtherIdentifiers           []string
			}
		}
		err := cursor.Decode(&aggregatedRecords)
		if err != nil {
			return nil, fmt.Errorf("decode linked %s group: %w", l.objectName, err)
		}

		var identifiers []string

		for _, record := range aggregatedRecords.Records {
			identifiers = append(identifiers, record.PrimaryIdentifier)
			// Ordinary aliases are output data, not edges. Only curated
			// markers may refer directly to another feed's primary key.
			if l.objectName != "stop" || (record.Dataset == "travigo-insert-record" && strings.HasPrefix(record.PrimaryIdentifier, "travigo-internalmerge-")) {
				identifiers = append(identifiers, record.OtherIdentifiers...)
			}
		}

		groups.add(identifiers)
	}

	if err := cursor.Err(); err != nil {
		return nil, fmt.Errorf("iterate linked %s groups: %w", l.objectName, err)
	}
	if report == nil {
		log.Info().Msg("Fetching aggregate records finished")
	}

	if l.objectName == "stop" {
		return planStops(ctx, rawCollection, groups.finish(), report)
	}
	return groups.finish(), nil
}
