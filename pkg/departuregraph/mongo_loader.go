package departuregraph

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/datasetversion"
	"github.com/travigo/travigo/pkg/realtime/nationalrail/railutils"
	"github.com/travigo/travigo/pkg/stopservices"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type MongoLoader struct{}

// checkLiveDepartures verifies that the board fallback can read the live
// collection while the graph is being built or updated.
func (MongoLoader) checkLiveDepartures(ctx context.Context) error {
	if database.Instance == nil || database.Instance.Database == nil {
		return errors.New("departure graph database is not connected")
	}
	err := database.Instance.Database.Collection(database.JourneysCollectionName).FindOne(ctx, bson.M{},
		options.FindOne().SetProjection(bson.M{"_id": 1})).Err()
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil
	}
	return err
}

func (MongoLoader) publicationVersions(ctx context.Context) (publicationVersions, error) {
	db := database.Instance.Database
	before, err := stopservices.ReadJourneyWriteRevisions(ctx, db)
	if err != nil {
		return publicationVersions{}, err
	}
	if before.Active {
		return publicationVersions{}, errPublicationBusy
	}
	versions := publicationVersions{FullRevision: before.FullRevision, EventRevision: before.EventRevision, Datasets: map[string]datasetStamp{}}
	for dataset, revision := range before.Datasets {
		versions.Datasets[dataset] = datasetStamp{WriteRevision: revision}
	}
	cursor, err := db.Collection("dataset_versions").Find(ctx, bson.M{"dataset": bson.M{"$ne": ""}},
		options.Find().SetProjection(bson.M{"_id": 0, "dataset": 1, "publishedjourneysversion": 1, "lastmodified": 1,
			"departuregraphjourneypending": 1, "departuregraphtransferpending": 1, "departuregraphdirecttransfers": 1,
			"stopservicesrevision": 1}))
	if err != nil {
		return publicationVersions{}, fmt.Errorf("read journey dataset versions: %w", err)
	}
	defer cursor.Close(ctx)
	var transferRevision *int64
	for cursor.Next(ctx) {
		var version struct {
			ctdf.DatasetVersion  `bson:",inline"`
			JourneyPending       string `bson:"departuregraphjourneypending"`
			TransferPending      string `bson:"departuregraphtransferpending"`
			DirectTransfers      int64  `bson:"departuregraphdirecttransfers"`
			StopServicesRevision *int64 `bson:"stopservicesrevision"`
		}
		if err := cursor.Decode(&version); err != nil {
			return publicationVersions{}, fmt.Errorf("decode journey dataset version: %w", err)
		}
		if version.Dataset == "" {
			continue
		}
		if version.JourneyPending != "" || version.TransferPending != "" {
			return publicationVersions{}, errPublicationBusy
		}
		switch version.Dataset {
		case datasetversion.LinkerDataset("journey"), datasetversion.GraphRetirementDataset:
			continue
		case datasetversion.LinkerDataset("stop"):
			if !version.LastModified.IsZero() {
				versions.Topology.Stops = max(versions.Topology.Stops, version.LastModified.UnixMilli())
			}
			continue
		case datasetversion.StopTransfersDataset:
			if revision := version.StopServicesRevision; revision != nil && (transferRevision == nil || *revision > *transferRevision) {
				transferRevision = revision
			}
			versions.Topology.DirectTransfers = max(versions.Topology.DirectTransfers, version.DirectTransfers)
			if !version.LastModified.IsZero() {
				versions.Topology.Transfers = max(versions.Topology.Transfers, version.LastModified.UnixMilli())
			}
			continue
		}
		stamp := versions.Datasets[version.Dataset]
		if !version.PublishedJourneysVersion.IsZero() {
			stamp.Published = max(stamp.Published, version.PublishedJourneysVersion.UnixMilli())
		}
		versions.Datasets[version.Dataset] = stamp
	}
	if err := cursor.Err(); err != nil {
		return publicationVersions{}, fmt.Errorf("iterate journey dataset versions: %w", err)
	}
	after, err := stopservices.ReadJourneyWriteRevisions(ctx, db)
	if err != nil {
		return publicationVersions{}, err
	}
	if after.Active || after.EventRevision != before.EventRevision {
		return publicationVersions{}, errPublicationBusy
	}
	versions.TransfersBehind = transferRevision != nil && *transferRevision < before.EventRevision
	return versions, nil
}

// topologyFence rejects scans while published stops or transfers may be
// changing. Rechecking it after the scan also catches completed publications.
func (MongoLoader) topologyFence(ctx context.Context) (string, error) {
	db := database.Instance.Database
	var stops struct {
		Building      bool   `bson:"building"`
		ForceFullScan bool   `bson:"forcefullscan"`
		Revision      string `bson:"revision"`
		LiveToken     string `bson:"livetoken"`
	}
	err := db.Collection("linked_stop_change_state").FindOne(ctx, bson.M{"_id": "linked-stop-changes"}).Decode(&stops)
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return "", fmt.Errorf("read stop publication state: %w", err)
	}
	if stops.Building || stops.ForceFullScan {
		return "", errPublicationBusy
	}
	var lease struct {
		Token     string    `bson:"token"`
		ExpiresAt time.Time `bson:"expires_at"`
	}
	err = db.Collection("stop_transfer_build_state").FindOne(ctx, bson.M{"_id": "stop-transfer-build"}).Decode(&lease)
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return "", fmt.Errorf("read transfer publication state: %w", err)
	}
	if lease.Token != "" && time.Now().Before(lease.ExpiresAt) {
		return "", errPublicationBusy
	}
	var transfers struct {
		LastModified time.Time `bson:"lastmodified"`
		FullRepair   bool      `bson:"fullrepair"`
		Standalone   string    `bson:"standalonerules"`
		Direct       int64     `bson:"departuregraphdirecttransfers"`
	}
	err = db.Collection("dataset_versions").FindOne(ctx, bson.M{"dataset": datasetversion.StopTransfersDataset}).Decode(&transfers)
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return "", fmt.Errorf("read transfer checkpoint: %w", err)
	}
	if transfers.FullRepair && transfers.Standalone == "" {
		return "", errPublicationBusy
	}
	// A successful standalone rebuild supersedes dirty origins left by an
	// interrupted incremental build. The incremental repair still runs when
	// the database rejoins a replica set.
	if transfers.Standalone == "" {
		err = db.Collection("stop_transfer_dirty_origins").FindOne(ctx, bson.M{}, options.FindOne().SetProjection(bson.M{"_id": 1})).Err()
		if err == nil {
			return "", errPublicationBusy
		}
		if !errors.Is(err, mongo.ErrNoDocuments) {
			return "", fmt.Errorf("read dirty transfer origins: %w", err)
		}
	}
	return fmt.Sprintf("%s/%s/%d/%d", stops.Revision, stops.LiveToken, transfers.LastModified.UnixMilli(), transfers.Direct), nil
}

func (MongoLoader) ScanStops(ctx context.Context, visit func(*ctdf.Stop) error) error {
	cursor, err := database.GetCollection("stops").Find(ctx, bson.M{}, options.Find().SetProjection(bson.D{
		{Key: "_id", Value: 0},
		{Key: "primaryidentifier", Value: 1},
		{Key: "otheridentifiers", Value: 1},
		{Key: "platforms.primaryidentifier", Value: 1},
		{Key: "location", Value: 1},
	}).SetBatchSize(2000))
	if err != nil {
		return err
	}
	defer cursor.Close(ctx)
	for cursor.Next(ctx) {
		var stop ctdf.Stop
		if err := cursor.Decode(&stop); err != nil {
			return err
		}
		if err := visit(&stop); err != nil {
			return err
		}
	}
	return cursor.Err()
}

func (MongoLoader) ScanTransfers(ctx context.Context, visit func(*ctdf.StopTransfer) error) error {
	cursor, err := database.GetCollection("stop_transfers").Find(ctx, bson.M{}, options.Find().SetProjection(bson.D{
		{Key: "_id", Value: 0},
		{Key: "fromstopref", Value: 1},
		{Key: "tostopref", Value: 1},
		{Key: "fromrouteref", Value: 1},
		{Key: "torouteref", Value: 1},
		{Key: "fromtripref", Value: 1},
		{Key: "totripref", Value: 1},
		{Key: "type", Value: 1},
		{Key: "distancemetres", Value: 1},
		{Key: "walkdurationseconds", Value: 1},
		{Key: "minchangedurationseconds", Value: 1},
		{Key: "totaldurationseconds", Value: 1},
	}).SetBatchSize(5000))
	if err != nil {
		return err
	}
	defer cursor.Close(ctx)
	for cursor.Next(ctx) {
		var transfer ctdf.StopTransfer
		if err := cursor.Decode(&transfer); err != nil {
			return err
		}
		if err := visit(&transfer); err != nil {
			return err
		}
	}
	return cursor.Err()
}

type mongoJourneyRecord struct {
	ID      primitive.ObjectID `bson:"_id"`
	Journey ctdf.Journey       `bson:",inline"`
}

func (MongoLoader) JourneyCount(ctx context.Context, _ []time.Time) (int64, error) {
	return database.GetCollection(database.JourneysCollectionName).EstimatedDocumentCount(ctx)
}

func (MongoLoader) LoadStopJourneys(ctx context.Context, stopRefs []string, serviceDate time.Time) ([]*ctdf.Journey, error) {
	if len(stopRefs) == 0 {
		return nil, nil
	}
	filter := ServiceDateMongoFilter([]time.Time{serviceDate})
	filter["originstoprefs"] = bson.M{"$in": stopRefs}
	filter["datasource.datasetid"] = bson.M{"$ne": railutils.DarwinAmendmentDataset}
	cursor, err := database.GetCollection(database.JourneysCollectionName).Find(ctx, filter, departureGraphFindOptions())
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)

	journeys := make([]*ctdf.Journey, 0, 64)
	for cursor.Next(ctx) {
		var journey ctdf.Journey
		if err := cursor.Decode(&journey); err != nil {
			return nil, err
		}
		if err := journey.ValidatePath(); err != nil {
			return nil, fmt.Errorf("decode departure graph stop journey %q: %w", journey.PrimaryIdentifier, err)
		}
		if journey.Availability != nil && journey.Availability.MatchDate(serviceDate) {
			if err := repairMissingJourneyTimes(&journey); err != nil {
				continue
			}
			journeys = append(journeys, &journey)
		}
	}
	if err := cursor.Err(); err != nil {
		return nil, err
	}
	return journeys, nil
}

func (MongoLoader) ScanJourneys(ctx context.Context, serviceDates []time.Time, after string, visit func(*ctdf.Journey, string) error) error {
	filter := journeyServiceDateFilter(serviceDates)
	filter["datasource.datasetid"] = bson.M{"$ne": railutils.DarwinAmendmentDataset}
	return scanGraphJourneys(ctx, filter, after, true, visit)
}

func (MongoLoader) scanDatasetJourneys(ctx context.Context, dataset string, serviceDates []time.Time, visit func(*ctdf.Journey) error) error {
	if dataset == railutils.DarwinAmendmentDataset {
		return nil
	}
	filter := journeyServiceDateFilter(serviceDates)
	filter["datasource.datasetid"] = dataset
	return scanGraphJourneys(ctx, filter, "", false, func(journey *ctdf.Journey, _ string) error {
		return visit(journey)
	})
}

func scanGraphJourneys(ctx context.Context, filter bson.M, after string, ordered bool, visit func(*ctdf.Journey, string) error) error {
	if after != "" {
		objectID, err := primitive.ObjectIDFromHex(after)
		if err != nil {
			return fmt.Errorf("parse departure graph scan cursor: %w", err)
		}
		filter["_id"] = bson.M{"$gt": objectID}
	}
	find := departureGraphFindOptions().SetBatchSize(1000)
	if ordered {
		find.SetSort(bson.D{{Key: "_id", Value: 1}})
	}
	cursor, err := database.GetCollection(database.JourneysCollectionName).Find(ctx, filter, find)
	if err != nil {
		return err
	}
	defer cursor.Close(ctx)

	for cursor.Next(ctx) {
		var record mongoJourneyRecord
		if err := cursor.Decode(&record); err != nil {
			return fmt.Errorf("decode journey for departure graph: %w", err)
		}
		if err := record.Journey.ValidatePath(); err != nil {
			return fmt.Errorf("decode journey path for departure graph %q: %w", record.Journey.PrimaryIdentifier, err)
		}
		// Old GTFS imports stored absent intermediate times as time.Time{}.
		// Repair those on read too, so recovery does not depend on a reimport.
		// Unresolvable records still visit the graph for rejection accounting
		// and to advance the resumable MongoDB cursor.
		_ = repairMissingJourneyTimes(&record.Journey)
		if err := visit(&record.Journey, record.ID.Hex()); err != nil {
			return err
		}
	}
	return cursor.Err()
}

func repairMissingJourneyTimes(journey *ctdf.Journey) error {
	if journey == nil || journey.LegCount() == 0 {
		return ctdf.InterpolateMissingJourneyTimes(journey)
	}
	for origin, destination := range journey.LegCalls() {
		if origin.Departure.IsZero() || destination.Arrival.IsZero() {
			return ctdf.InterpolateMissingJourneyTimes(journey)
		}
	}
	return nil
}

// journeyServiceDateFilter is a conservative, indexable first pass. It only
// eliminates journeys whose primary match rules cannot match any requested
// service date; MatchDate remains the final authority for conditions,
// secondary matches and exclusions after decoding.
func journeyServiceDateFilter(serviceDates []time.Time) bson.M {
	// Performance Review [Set K] [PR082] [P2] (indexing): "Indexable" here is not an installed index:
	// createJourneysIndexes defines no availability.match index, and every DateRange
	// passes regardless of its bounds. Check explain for the filter plus _id sort on
	// representative data before assuming a rolling-day scan is selective. Consider
	// scalar service bounds/a date index that can be maintained by the publisher,
	// balancing read savings against import writes and multikey index restrictions.
	if len(serviceDates) == 0 {
		return bson.M{"_id": bson.M{"$exists": false}}
	}
	dates := make([]string, 0, len(serviceDates))
	weekdays := make([]string, 0, len(serviceDates))
	seenWeekday := map[string]bool{}
	for _, serviceDate := range serviceDates {
		dates = append(dates, serviceDate.Format(ctdf.YearMonthDayFormat))
		weekday := serviceDate.Weekday().String()
		if !seenWeekday[weekday] {
			seenWeekday[weekday] = true
			weekdays = append(weekdays, weekday)
		}
	}
	return bson.M{"$or": bson.A{
		bson.M{"availability.match": bson.M{"$elemMatch": bson.M{"type": ctdf.AvailabilityMatchAll}}},
		bson.M{"availability.match": bson.M{"$elemMatch": bson.M{"type": ctdf.AvailabilityDateRange}}},
		bson.M{"availability.match": bson.M{"$elemMatch": bson.M{"type": ctdf.AvailabilityDate, "value": bson.M{"$in": dates}}}},
		bson.M{"availability.match": bson.M{"$elemMatch": bson.M{"type": ctdf.AvailabilityDayOfWeek, "value": bson.M{"$in": weekdays}}}},
	}}
}

// ServiceDateMongoFilter returns a conservative MongoDB predicate for journeys
// whose primary availability rules could match one of the requested dates.
// Callers must still use Availability.MatchDate after decoding because
// secondary, condition, and exclusion rules are evaluated in Go.
func ServiceDateMongoFilter(serviceDates []time.Time) bson.M {
	return journeyServiceDateFilter(serviceDates)
}

func departureGraphFindOptions() *options.FindOptions {
	return options.Find().SetProjection(bson.D{
		{Key: "_id", Value: 1},
		{Key: "primaryidentifier", Value: 1},
		{Key: "otheridentifiers.BlockNumber", Value: 1},
		{Key: "datasource.datasetid", Value: 1},
		{Key: "datasource.originalformat", Value: 1},
		{Key: "serviceref", Value: 1},
		{Key: "operatorref", Value: 1},
		{Key: "departuretime", Value: 1},
		{Key: "departuretimezone", Value: 1},
		{Key: "destinationdisplay", Value: 1},
		{Key: "replacesjourneyrefs", Value: 1},
		{Key: "availability", Value: 1},
		{Key: "detailedrailinformation.replacementbus", Value: 1},
		{Key: "calls.stopref", Value: 1},
		{Key: "calls.start", Value: 1},
		{Key: "calls.end", Value: 1},
		{Key: "calls.arrival", Value: 1},
		{Key: "calls.departure", Value: 1},
		{Key: "calls.platform", Value: 1},
		{Key: "calls.activity", Value: 1},
		{Key: "calls.outgoing.destinationdisplay", Value: 1},
	})
}
