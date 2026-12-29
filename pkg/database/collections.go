package database

import (
	"context"
	"fmt"
	"time"

	"github.com/rs/zerolog/log"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const (
	StopAccessibilityCollectionName          = "stop_accessibility"
	TDMappingsCollectionName                 = "gb_networkrail_td_mappings"
	JourneysCollectionName                   = "journeys"
	JourneysRawCollectionName                = "journeys_raw"
	JourneysStagingCollectionName            = "journeys_staging"
	RealtimeJourneyPerformanceCollectionName = "realtime_journey_performance"
	JourneyOriginStopServiceIDsIndex         = "JourneyOriginStopServiceIDs"
	JourneyDestinationStopServiceIDsIndex    = "JourneyDestinationStopServiceIDs"
	DeveloperAccountsCollectionName          = "developer_accounts"
	DeveloperAppsCollectionName              = "developer_apps"
	DeveloperAPIKeysCollectionName           = "developer_api_keys"
	DeveloperUsageCollectionName             = "developer_usage"
	DeveloperAuditCollectionName             = "developer_audit_events"
)

// EnsureDeveloperAPIIndexes provisions the small set of indexes used by the
// developer API. It is called by the shared importer index setup so API pod
// startup does not run migrations.
func EnsureDeveloperAPIIndexes(ctx context.Context) error {
	indexes := []struct {
		collection string
		models     []mongo.IndexModel
	}{
		{DeveloperAccountsCollectionName, []mongo.IndexModel{
			{Keys: bson.D{{Key: "owner_key", Value: 1}}, Options: options.Index().SetUnique(true).SetSparse(true).SetName("developer_owner_key")},
		}},
		{DeveloperAppsCollectionName, []mongo.IndexModel{
			{Keys: bson.D{{Key: "account_id", Value: 1}, {Key: "created_at", Value: 1}, {Key: "_id", Value: 1}}, Options: options.Index().SetName("developer_apps_account_created")},
		}},
		{DeveloperAPIKeysCollectionName, []mongo.IndexModel{
			{Keys: bson.D{{Key: "public_id", Value: 1}}, Options: options.Index().SetUnique(true).SetName("developer_key_public_id")},
			{Keys: bson.D{{Key: "account_id", Value: 1}, {Key: "app_id", Value: 1}, {Key: "created_at", Value: 1}, {Key: "_id", Value: 1}}, Options: options.Index().SetName("developer_keys_app_created")},
		}},
		{DeveloperUsageCollectionName, []mongo.IndexModel{
			{Keys: bson.D{{Key: "account_id", Value: 1}, {Key: "hour", Value: 1}, {Key: "app_id", Value: 1}, {Key: "key_id", Value: 1}, {Key: "operation_id", Value: 1}, {Key: "outcome", Value: 1}, {Key: "status_class", Value: 1}}, Options: options.Index().SetName("developer_usage_dimensions_v2")},
			{Keys: bson.D{{Key: "expires_at", Value: 1}}, Options: options.Index().SetExpireAfterSeconds(0).SetName("developer_usage_expiry")},
		}},
		{DeveloperAuditCollectionName, []mongo.IndexModel{
			{Keys: bson.D{{Key: "account_id", Value: 1}, {Key: "occurred_at", Value: -1}}, Options: options.Index().SetName("developer_audit_account_time")},
		}},
	}
	for _, item := range indexes {
		if _, err := GetCollection(item.collection).Indexes().CreateMany(ctx, item.models); err != nil {
			return fmt.Errorf("create %s indexes: %w", item.collection, err)
		}
	}
	return nil
}
func createIndexes() error {
	createStopsIndexes()
	createStopTransferIndexes()
	createOSMStopIndexes()
	createOperatorsIndexes()
	if err := createJourneysIndexes(); err != nil {
		return err
	}
	createSavedObjectsIndexes()
	if _, err := GetCollection("user_journey_history").Indexes().CreateOne(context.Background(), mongo.IndexModel{
		Keys: bson.D{{Key: "userid", Value: 1}, {Key: "savedat", Value: -1}, {Key: "_id", Value: -1}},
	}); err != nil {
		return err
	}
	if _, err := GetCollection("user_journey_monitors").Indexes().CreateOne(context.Background(), mongo.IndexModel{
		Keys: bson.D{{Key: "expiresat", Value: 1}}, Options: options.Index().SetExpireAfterSeconds(0),
	}); err != nil {
		log.Error().Err(err).Msg("Creating journey monitor expiry index")
	}
	createDatasetImportReportIndexes()
	if err := createFareIndexes(); err != nil {
		return err
	}
	EnsureDatasetRetirementIndexes(context.Background())
	if err := EnsureNotificationSubscriptionIndexes(context.Background()); err != nil {
		log.Error().Err(err).Msg("Setting up notification subscription expiry and indexes")
	}
	createUserCommutesIndexes()
	createUserFareProfileIndexes()
	if err := EnsureDeveloperAPIIndexes(context.Background()); err != nil {
		return err
	}
	if err := EnsureTDMappingsIndex(context.Background()); err != nil {
		log.Error().Err(err).Msg("Creating rail TD mappings index")
	}
	return nil
}

// EnsureRealtimeJourneyPerformanceIndexes provisions the storage and query
// indexes for the journey performance history before its consumer starts.
func EnsureRealtimeJourneyPerformanceIndexes(ctx context.Context) error {
	collection := GetCollection(RealtimeJourneyPerformanceCollectionName)
	_, err := collection.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			Keys:    bson.D{{Key: "serviceid", Value: 1}, {Key: "servicedate", Value: -1}, {Key: "updatedat", Value: -1}},
			Options: options.Index().SetName("realtime_journey_performance_service_date"),
		},
		{
			Keys:    bson.D{{Key: "journeyid", Value: 1}, {Key: "servicedate", Value: -1}, {Key: "updatedat", Value: -1}},
			Options: options.Index().SetName("realtime_journey_performance_journey_date"),
		},
		{
			Keys:    bson.D{{Key: "expiresat", Value: 1}},
			Options: options.Index().SetName("realtime_journey_performance_expiry").SetExpireAfterSeconds(0),
		},
	})
	if err != nil {
		return fmt.Errorf("create realtime journey performance indexes: %w", err)
	}
	return nil
}

func createFareIndexes() error {
	ctx := context.Background()
	for _, collectionName := range []string{"fare_locations", "fare_tariffs", "fare_products", "fare_rider_categories", "fare_rail_status_discounts", "fare_railcard_minimum_fares", "fare_media", "fare_networks", "fare_route_networks", "fare_timeframes", "fare_offers", "fare_rail_conditions", "fare_leg_rules", "fare_transfer_rules", "fare_effective_leg_joins", "fare_caps"} {
		_, err := GetCollection(collectionName).Indexes().CreateMany(ctx, []mongo.IndexModel{
			{Keys: bson.D{{Key: "datasetid", Value: 1}, {Key: "fareversionid", Value: 1}}},
			{Keys: bson.D{{Key: "datasetid", Value: 1}, {Key: "fareversionid", Value: 1}, {Key: "primaryidentifier", Value: 1}}, Options: options.Index().SetUnique(true)},
		})
		if err != nil {
			return fmt.Errorf("create fare indexes for %s: %w", collectionName, err)
		}
	}
	_, err := GetCollection("fare_leg_rules").Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "datasetid", Value: 1}, {Key: "fareversionid", Value: 1}, {Key: "originref", Value: 1}, {Key: "destinationref", Value: 1}}},
		{Keys: bson.D{{Key: "datasetid", Value: 1}, {Key: "fareversionid", Value: 1}, {Key: "routeref", Value: 1}}},
		{Keys: bson.D{{Key: "datasetid", Value: 1}, {Key: "fareversionid", Value: 1}, {Key: "leggroupref", Value: 1}}},
		// Only GTFS rules using fallback semantics need this lookup. The partial
		// index avoids scanning large rail catalogues where the flag is absent.
		{Keys: bson.D{{Key: "datasetid", Value: 1}, {Key: "fareversionid", Value: 1}}, Options: options.Index().SetName("fare_fallback_rules").SetPartialFilterExpression(bson.M{"emptyfieldsarefallback": true})},
	})
	if err != nil {
		return fmt.Errorf("create fare leg rule lookup indexes: %w", err)
	}
	_, err = GetCollection("fare_locations").Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			Keys:    bson.D{{Key: "datasetid", Value: 1}, {Key: "fareversionid", Value: 1}, {Key: "stagenumber", Value: 1}},
			Options: options.Index().SetPartialFilterExpression(bson.M{"stagenumber": bson.M{"$exists": true}}),
		},
		{
			Keys: bson.D{{Key: "datasetid", Value: 1}, {Key: "fareversionid", Value: 1}, {Key: "stoprefs", Value: 1}},
		}})
	if err != nil {
		return fmt.Errorf("create fare location lookup indexes: %w", err)
	}
	_, err = GetCollection("fare_route_networks").Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "datasetid", Value: 1}, {Key: "fareversionid", Value: 1}, {Key: "routeref", Value: 1}},
	})
	if err != nil {
		return fmt.Errorf("create fare route network lookup index: %w", err)
	}
	_, err = GetCollection("fare_offers").Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "datasetid", Value: 1}, {Key: "fareversionid", Value: 1}, {Key: "productref", Value: 1}},
	})
	if err != nil {
		return fmt.Errorf("create fare offer product lookup index: %w", err)
	}
	_, err = GetCollection("fare_transfer_rules").Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "datasetid", Value: 1}, {Key: "fareversionid", Value: 1}, {Key: "fromleggroupref", Value: 1}, {Key: "toleggroupref", Value: 1}},
	})
	if err != nil {
		return fmt.Errorf("create fare transfer rule lookup index: %w", err)
	}
	_, err = GetCollection("fare_effective_leg_joins").Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "datasetid", Value: 1}, {Key: "fareversionid", Value: 1}, {Key: "fromstopref", Value: 1}, {Key: "tostopref", Value: 1}}},
		{Keys: bson.D{{Key: "datasetid", Value: 1}, {Key: "fareversionid", Value: 1}, {Key: "fromnetworkref", Value: 1}, {Key: "tonetworkref", Value: 1}}},
	})
	if err != nil {
		return fmt.Errorf("create fare effective join lookup indexes: %w", err)
	}
	_, err = GetCollection("fare_timeframes").Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "datasetid", Value: 1}, {Key: "fareversionid", Value: 1}, {Key: "groupref", Value: 1}},
	})
	if err != nil {
		return fmt.Errorf("create fare timeframe lookup index: %w", err)
	}
	_, err = GetCollection("fare_versions").Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "datasetid", Value: 1}}, Options: options.Index().SetUnique(true),
	})
	if err != nil {
		return fmt.Errorf("create fare version head index: %w", err)
	}
	_, err = GetCollection("rsps5045_source_records").Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "datasetid", Value: 1}, {Key: "fareversionid", Value: 1}}},
		{Keys: bson.D{{Key: "datasetid", Value: 1}, {Key: "fareversionid", Value: 1}, {Key: "filetype", Value: 1}, {Key: "sourcekey", Value: 1}}, Options: options.Index().SetUnique(true)},
		{Keys: bson.D{{Key: "datasetid", Value: 1}, {Key: "fareversionid", Value: 1}, {Key: "filetype", Value: 1}, {Key: "flowid", Value: 1}, {Key: "recordtype", Value: 1}}},
	})
	if err != nil {
		return fmt.Errorf("create RSPS5045 source snapshot indexes: %w", err)
	}
	return nil
}

// EnsureDatasetRetirementIndexes covers ownership deletes, track reference
// cleanup, and the stop search rebuild that follows retirement.
func EnsureDatasetRetirementIndexes(ctx context.Context) {
	datasetID := mongo.IndexModel{Keys: bson.D{{Key: "datasource.datasetid", Value: 1}}}
	trackReferences := []mongo.IndexModel{
		{Keys: bson.D{{Key: "trackref", Value: 1}}, Options: options.Index().SetSparse(true)},
		{Keys: bson.D{{Key: "calls.outgoing.trackref", Value: 1}}, Options: options.Index().SetSparse(true)},
	}
	for _, collection := range []struct {
		name    string
		indexes []mongo.IndexModel
	}{
		{"dataset_versions", []mongo.IndexModel{{Keys: bson.D{{Key: "dataset", Value: 1}}}}},
		{"stop_transfers", []mongo.IndexModel{datasetID}},
		{"stops_raw", []mongo.IndexModel{datasetID}},
		{StopAccessibilityCollectionName, []mongo.IndexModel{datasetID}},
		{"stop_groups", []mongo.IndexModel{datasetID}},
		{"operators", []mongo.IndexModel{datasetID}},
		{"operator_groups", []mongo.IndexModel{datasetID}},
		{"services_raw", []mongo.IndexModel{datasetID, {Keys: bson.D{{Key: "primaryidentifier", Value: 1}}}}},
		{"stops", []mongo.IndexModel{datasetID}},
		{JourneysRawCollectionName, trackReferences},
		{JourneysCollectionName, trackReferences},
	} {
		if _, err := GetCollection(collection.name).Indexes().CreateMany(ctx, collection.indexes); err != nil {
			log.Error().Err(err).Str("collection", collection.name).Msg("Creating dataset retirement indexes")
		}
	}
}

func EnsureTDMappingsIndex(ctx context.Context) error {
	_, err := GetCollection(TDMappingsCollectionName).Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "area", Value: 1}, {Key: "from", Value: 1}, {Key: "to", Value: 1}, {Key: "origin", Value: 1}, {Key: "destination", Value: 1}},
		Options: options.Index().SetUnique(true),
	})
	return err
}

func createUserCommutesIndexes() {
	collection := GetCollection("user_commutes")
	_, err := collection.Indexes().CreateMany(context.Background(), []mongo.IndexModel{
		{Keys: bson.D{{Key: "userid", Value: 1}}},
		{Keys: bson.D{{Key: "primaryidentifier", Value: 1}}, Options: options.Index().SetUnique(true)},
	})
	if err != nil {
		log.Error().Err(err).Msg("Creating User Commutes Index")
	}
}

// NotificationServiceWindow includes overnight updates even in UTC-12.
const NotificationServiceWindow = 60 * time.Hour

func EnsureNotificationSubscriptionIndexes(ctx context.Context) error {
	collection := GetCollection("user_notification_subscriptions")
	_, err := collection.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "expiresat", Value: 1}}, Options: options.Index().SetExpireAfterSeconds(0)},
		{
			Keys: bson.D{{Key: "userid", Value: 1}},
		},
		{
			Keys:    bson.D{{Key: "primaryidentifier", Value: 1}},
			Options: options.Index().SetUnique(true),
		},
		{
			Keys: bson.D{{Key: "eventtype", Value: 1}},
		},
	})
	if err != nil {
		return fmt.Errorf("create notification subscription indexes: %w", err)
	}

	// MongoDB's TTL monitor only processes BSON dates. Repair dated rules
	// missing an expiry, leaving recurring rules and explicit expiries alone.
	day := bson.M{"$dateFromString": bson.M{
		"dateString": "$servicedate", "format": "%Y-%m-%d", "onError": nil,
	}}
	expiry := bson.M{"$add": bson.A{day, NotificationServiceWindow.Milliseconds()}}
	_, err = collection.UpdateMany(ctx, bson.M{
		"expiresat":   nil,
		"servicedate": bson.M{"$regex": "^[0-9]{4}-[0-9]{2}-[0-9]{2}$"},
	}, mongo.Pipeline{
		{{Key: "$set", Value: bson.M{"expiresat": expiry}}},
	})
	if err != nil {
		return fmt.Errorf("backfill notification subscription expiry: %w", err)
	}
	return nil
}

func createUserFareProfileIndexes() {
	_, err := GetCollection("user_fare_profiles").Indexes().CreateOne(context.Background(), mongo.IndexModel{
		Keys:    bson.D{{Key: "userid", Value: 1}},
		Options: options.Index().SetUnique(true),
	})
	if err != nil {
		log.Error().Err(err).Msg("Creating User Fare Profile Index")
	}
}

func createDatasetImportReportIndexes() {
	collection := GetCollection("dataset_import_reports")
	_, err := collection.Indexes().CreateOne(context.Background(), mongo.IndexModel{
		Keys: bson.D{
			{Key: "datasetidentifier", Value: 1},
			{Key: "creationdatetime", Value: -1},
		},
	})
	if err != nil {
		log.Error().Err(err).Msg("Creating Dataset Import Report Index")
	}
}

func createStopTransferIndexes() {
	collection := GetCollection("stop_transfers")
	index := []mongo.IndexModel{
		{
			Keys: bson.D{{Key: "primaryidentifier", Value: 1}},
		},
		{
			Keys: bson.D{{Key: "fromstopref", Value: 1}},
		},
		{
			Keys: bson.D{{Key: "tostopref", Value: 1}},
		},
		{
			Keys: bson.D{
				{Key: "fromstopref", Value: 1},
				{Key: "tostopref", Value: 1},
			},
		},
		{
			Keys: bson.D{{Key: "type", Value: 1}},
		},
		{
			Keys: bson.D{{Key: "modificationdatetime", Value: 1}},
		},
	}

	opts := options.CreateIndexes()
	_, err := collection.Indexes().CreateMany(context.Background(), index, opts)
	if err != nil {
		log.Error().Err(err).Msg("Creating Stop Transfer Index")
	}
}

func createSavedObjectsIndexes() {
	collection := GetCollection("saved_objects")
	index := []mongo.IndexModel{
		{
			Keys: bson.D{{Key: "primaryidentifier", Value: 1}},
		},
		{
			Keys: bson.D{{Key: "userid", Value: 1}},
		},
	}

	opts := options.CreateIndexes()
	_, err := collection.Indexes().CreateMany(context.Background(), index, opts)
	if err != nil {
		log.Error().Err(err).Msg("Creating Saved Object Index")
	}
}

func createOSMStopIndexes() {
	osmStopCollection := GetCollection("osm_stops")
	osmStopIndex := []mongo.IndexModel{
		{
			Keys: bson.D{{Key: "primaryidentifier", Value: 1}},
		},
		{
			Keys: bson.D{{Key: "stopref", Value: 1}},
		},
		{
			Keys: bson.D{{Key: "stopgroupref", Value: 1}},
		},
		{
			Keys: bson.D{{Key: "otheridentifiers", Value: 1}},
		},
		{
			Keys: bson.D{{Key: "stoparea.id", Value: 1}},
		},
	}

	opts := options.CreateIndexes()
	_, err := osmStopCollection.Indexes().CreateMany(context.Background(), osmStopIndex, opts)
	if err != nil {
		log.Error().Err(err).Msg("Creating Index")
	}
}

func createStopsIndexes() {
	// Stops
	// Performance Review [Set N] [PR026] [P2] (indexing): EnsureDatasetRetirementIndexes
	// adds the dataset ID index. The stop indexer still filters inactive stops
	// in Go and reads full stop documents.
	stopsCollection := GetCollection("stops")
	stopsIndex := []mongo.IndexModel{
		{
			Keys: bson.D{{Key: "primaryidentifier", Value: 1}},
		},
		{
			Keys: bson.D{{Key: "location.coordinates", Value: "2d"}},
		},
		{
			Keys: bson.D{{Key: "location", Value: "2dsphere"}},
		},
		{
			Keys: bson.D{{Key: "associations.associatedidentifier", Value: 1}},
		},
		{
			Keys: bson.D{{Key: "otheridentifiers", Value: 1}},
		},
		{
			Keys: bson.D{{Key: "platforms.primaryidentifier", Value: 1}},
		},
	}

	opts := options.CreateIndexes()
	_, err := stopsCollection.Indexes().CreateMany(context.Background(), stopsIndex, opts)
	if err != nil {
		log.Error().Err(err).Msg("Creating Index")
	}

	// Stops raw
	stopsRawCollection := GetCollection("stops_raw")
	stopsRawIndex := []mongo.IndexModel{
		{
			Keys: bson.D{{Key: "primaryidentifier", Value: 1}},
		},
		{
			Keys: bson.D{{Key: "otheridentifiers", Value: 1}},
		},
	}

	opts = options.CreateIndexes()
	_, err = stopsRawCollection.Indexes().CreateMany(context.Background(), stopsRawIndex, opts)
	if err != nil {
		log.Error().Err(err).Msg("Creating Index")
	}

	if err := EnsureStopStagingIndexes(context.Background(), "stops_staging"); err != nil {
		log.Error().Err(err).Msg("Creating stop staging indexes")
	}

	// Stop Groups
	stopGroupsCollection := GetCollection("stop_groups")
	stopGroupsIndex := []mongo.IndexModel{
		{
			Keys: bson.D{{Key: "primaryidentifier", Value: 1}},
		},
	}

	opts = options.CreateIndexes()
	_, err = stopGroupsCollection.Indexes().CreateMany(context.Background(), stopGroupsIndex, opts)
	if err != nil {
		log.Error().Err(err).Msg("Creating Index")
	}
}

// EnsureStopStagingIndexes creates the indexes used by stop-linker staging
// collections. Stop publication uses token-specific collection names, so these
// indexes must be ensured on the active collection after it has been copied.
func EnsureStopStagingIndexes(ctx context.Context, collectionName string) error {
	indexes := []mongo.IndexModel{
		{Keys: bson.D{{Key: "primaryidentifier", Value: 1}}},
		{Keys: bson.D{{Key: "otheridentifiers", Value: 1}}},
	}
	if _, err := GetCollection(collectionName).Indexes().CreateMany(ctx, indexes); err != nil {
		return fmt.Errorf("create stop staging indexes for %s: %w", collectionName, err)
	}
	return nil
}

func createOperatorsIndexes() {
	// Operators
	operatorsCollection := GetCollection("operators")

	operatorIndex := []mongo.IndexModel{
		{
			Keys: bson.D{{Key: "primaryidentifier", Value: 1}},
		},
		{
			Keys: bson.D{{Key: "otheridentifiers", Value: 1}},
		},
		{
			Keys: bson.D{{Key: "operatorgroupref", Value: 1}},
		},
	}

	opts := options.CreateIndexes()
	_, err := operatorsCollection.Indexes().CreateMany(context.Background(), operatorIndex, opts)
	if err != nil {
		log.Error().Err(err).Msg("Creating Index")
	}

	// OperatorGroups
	operatorGroupsCollection := GetCollection("operator_groups")
	operatorGroupsIndex := []mongo.IndexModel{
		{
			Keys: bson.D{{Key: "identifier", Value: 1}},
		},
	}

	opts = options.CreateIndexes()
	_, err = operatorGroupsCollection.Indexes().CreateMany(context.Background(), operatorGroupsIndex, opts)
	if err != nil {
		log.Error().Err(err).Msg("Creating Index")
	}
}

func createJourneysIndexes() error {
	journeysRawCollection := GetCollection(JourneysRawCollectionName)
	_, err := journeysRawCollection.Indexes().CreateMany(context.Background(), []mongo.IndexModel{
		{Keys: bson.D{{Key: "expiry", Value: 1}}, Options: options.Index().SetExpireAfterSeconds(1)},
		{Keys: bson.D{{Key: "primaryidentifier", Value: 1}}},
		{Keys: bson.D{{Key: "serviceref", Value: 1}}},
		{Keys: bson.D{
			{Key: "datasource.datasetid", Value: 1},
			{Key: "datasource.timestamp", Value: 1},
		}},
		{Keys: bson.D{
			{Key: "datasource.originalformat", Value: 1},
			{Key: "datasource.datasetid", Value: 1},
			{Key: "datasource.timestamp", Value: 1},
		}},
	})
	if err != nil {
		return fmt.Errorf("create indexes for %s: %w", JourneysRawCollectionName, err)
	}

	journeyTracksCollection := GetCollection("journey_tracks")
	_, err = journeyTracksCollection.Indexes().CreateMany(context.Background(), []mongo.IndexModel{
		{Keys: bson.D{{Key: "primaryidentifier", Value: 1}}},
		{
			// Covers both per-dataset track lookup and stale-generation cleanup.
			Keys: bson.D{
				{Key: "datasource.datasetid", Value: 1},
				{Key: "datasource.originalformat", Value: 1},
				{Key: "datasource.timestamp", Value: 1},
			},
		},
	})
	if err != nil {
		return fmt.Errorf("create indexes for journey_tracks: %w", err)
	}
	journeyTrackRoutesCollection := GetCollection("journey_track_routes")

	_, err = journeyTrackRoutesCollection.Indexes().CreateMany(context.Background(), []mongo.IndexModel{
		{Keys: bson.D{{Key: "trackref", Value: 1}}},
		{Keys: bson.D{{Key: "primaryidentifier", Value: 1}}},
		{Keys: bson.D{{Key: "routekey", Value: 1}, {Key: "legindex", Value: 1}}},
		{Keys: bson.D{{Key: "datasource.datasetid", Value: 1}, {Key: "datasource.timestamp", Value: 1}}},
		{Keys: bson.D{{Key: "datasource.datasetid", Value: 1}, {Key: "attributes.mode", Value: 1}}},
	})
	if err != nil {
		return fmt.Errorf("create indexes for journey_track_routes: %w", err)
	}

	// Services
	servicesCollection := GetCollection("services")
	serviceNameOperatorRefIndexName := "ServiceNameOperatorRef"
	_, err = servicesCollection.Indexes().CreateMany(context.Background(), []mongo.IndexModel{
		{
			Keys: bson.D{{Key: "primaryidentifier", Value: 1}},
		},
		{
			Keys: bson.D{{Key: "otheridentifiers", Value: 1}},
		},
		{
			Keys: bson.D{{Key: "datasource.datasetid", Value: 1}},
		},
		{
			Keys: bson.D{{Key: "operatorref", Value: 1}},
		},
		{
			Options: &options.IndexOptions{
				Name: &serviceNameOperatorRefIndexName,
			},
			Keys: bson.D{
				{Key: "servicename", Value: 1},
				{Key: "operatorref", Value: 1},
			},
		},
	}, options.CreateIndexes())
	if err != nil {
		log.Error().Err(err).Msg("Creating Index")
	}

	// Journeys
	journeysCollection := GetCollection(JourneysCollectionName)

	// Partial identifier indexes use new names so existing full indexes do not
	// conflict during creation. Retire the old indexes separately after checking usage.
	journeyIdentificationServiceTicketMachineJourneycodeIndexName := "JourneyIdentificationServiceTicketMachineJourneyCode"
	journeyIdentificationServiceTicketMachineJourneycodeNormalizedIndexName := "JourneyIdentificationServiceTicketMachineJourneyCodeNormalized"
	journeyIdentificationServiceBlockNumberIndexName := "JourneyIdentificationServiceBlockNumberJourneyCode"
	journeyIdentificationServiceGTFSIDIndexName := "JourneyIdentificationServiceGTFSID"
	journeyIdentificationServiceGTFSVehicleJourneyCodeIndexName := "JourneyIdentificationServiceGTFSVehicleJourneyCode"
	journeyIdentificationServiceJourneyCodeIndexName := "JourneyIdentificationServiceJourneyCode"
	journeyBlockDatasetDepartureIndexName := "JourneyBlockDatasetDeparture"
	_, err = journeysCollection.Indexes().CreateMany(context.Background(), []mongo.IndexModel{
		{
			Keys: bson.D{{Key: "primaryidentifier", Value: 1}},
		},
		{
			Keys: bson.D{{Key: "serviceref", Value: 1}},
		},
		{
			Keys:    bson.D{{Key: "amendmentstoprefs", Value: 1}},
			Options: options.Index().SetSparse(true),
		},
		{
			Keys: bson.D{{Key: "datasource.datasetid", Value: 1}},
		},
		// Boards can seek by stop alone. SIRI adds service and projects _id.
		{
			Options: options.Index().SetName(JourneyOriginStopServiceIDsIndex),
			Keys: bson.D{
				{Key: "originstoprefs", Value: 1},
				{Key: "serviceref", Value: 1},
				{Key: "_id", Value: 1},
			},
		},
		{
			Options: options.Index().SetName(JourneyDestinationStopServiceIDsIndex),
			Keys: bson.D{
				{Key: "destinationstoprefs", Value: 1},
				{Key: "serviceref", Value: 1},
				{Key: "_id", Value: 1},
			},
		},
		{
			Options: options.Index().SetName(journeyIdentificationServiceTicketMachineJourneycodeIndexName + "Partial").
				SetPartialFilterExpression(bson.M{"otheridentifiers.TicketMachineJourneyCode": bson.M{"$exists": true}}),
			Keys: bson.D{
				{Key: "serviceref", Value: 1},
				{Key: "otheridentifiers.TicketMachineJourneyCode", Value: 1},
			},
		},
		{
			Options: options.Index().SetName(journeyIdentificationServiceTicketMachineJourneycodeNormalizedIndexName + "Partial").
				SetPartialFilterExpression(bson.M{"realtimeidentifiers.TicketMachineJourneyCodeNormalized": bson.M{"$exists": true}}),
			Keys: bson.D{
				{Key: "serviceref", Value: 1},
				{Key: "realtimeidentifiers.TicketMachineJourneyCodeNormalized", Value: 1},
			},
		},
		{
			Options: options.Index().SetName(journeyIdentificationServiceGTFSIDIndexName + "Partial").
				SetPartialFilterExpression(bson.M{"otheridentifiers.GTFS-TripID": bson.M{"$exists": true}}),
			Keys: bson.D{
				{Key: "serviceref", Value: 1},
				{Key: "otheridentifiers.GTFS-TripID", Value: 1},
			},
		},
		{
			Options: options.Index().SetName(journeyIdentificationServiceGTFSVehicleJourneyCodeIndexName + "Partial").
				SetPartialFilterExpression(bson.M{"otheridentifiers.VehicleJourneyCode": bson.M{"$exists": true}}),
			Keys: bson.D{
				{Key: "serviceref", Value: 1},
				{Key: "otheridentifiers.VehicleJourneyCode", Value: 1},
			},
		},
		{
			Options: options.Index().SetName(journeyIdentificationServiceJourneyCodeIndexName + "Partial").
				SetPartialFilterExpression(bson.M{"otheridentifiers.JourneyCode": bson.M{"$exists": true}}),
			Keys: bson.D{
				{Key: "serviceref", Value: 1},
				{Key: "otheridentifiers.JourneyCode", Value: 1},
			},
		},
		{
			Options: options.Index().SetName(journeyIdentificationServiceBlockNumberIndexName + "Partial").
				SetPartialFilterExpression(bson.M{"otheridentifiers.BlockNumber": bson.M{"$exists": true}}),
			Keys: bson.D{
				{Key: "serviceref", Value: 1},
				{Key: "otheridentifiers.BlockNumber", Value: 1},
			},
		},
		{
			Options: options.Index().SetName(journeyBlockDatasetDepartureIndexName + "Partial").
				SetPartialFilterExpression(bson.M{"otheridentifiers.BlockNumber": bson.M{"$exists": true}}),
			Keys: bson.D{
				{Key: "datasource.datasetid", Value: 1},
				{Key: "otheridentifiers.BlockNumber", Value: 1},
				{Key: "departuretime", Value: 1},
			},
		},
		{
			Keys: bson.D{{Key: "otheridentifiers.TrainUID", Value: 1}},
			Options: options.Index().SetName("JourneyTrainUIDPartial").
				SetPartialFilterExpression(bson.M{"otheridentifiers.TrainUID": bson.M{"$exists": true}}),
		},
		{
			Keys: bson.D{{Key: "otheridentifiers.GTFS-TripID", Value: 1}},
			Options: options.Index().SetName("JourneyGTFSTripIDPartial").
				SetPartialFilterExpression(bson.M{"otheridentifiers.GTFS-TripID": bson.M{"$exists": true}}),
		},
		{
			Keys:    bson.D{{Key: "expiry", Value: 1}},
			Options: options.Index().SetExpireAfterSeconds(1), // Expire after 1 second
		},
	}, options.CreateIndexes())
	if err != nil {
		return fmt.Errorf("create indexes for %s: %w", JourneysCollectionName, err)
	}

	// Retry Records
	retryRecordsCollection := GetCollection("retry_records")
	_, err = retryRecordsCollection.Indexes().CreateMany(context.Background(), []mongo.IndexModel{
		{
			Keys:    bson.D{{Key: "creationdatetime", Value: 1}},
			Options: options.Index().SetExpireAfterSeconds(2 * 3600), // Expire after 2 hours
		},
	}, options.CreateIndexes())
	if err != nil {
		log.Error().Err(err).Msg("Creating Index")
	}

	// ServiceAlerts
	serviceAlertsCollection := GetCollection("service_alerts")
	_, err = serviceAlertsCollection.Indexes().CreateMany(context.Background(), []mongo.IndexModel{
		{
			Keys: bson.D{{Key: "primaryidentifier", Value: 1}},
		},
		{
			Keys: bson.D{{Key: "matchedidentifiers", Value: 1}},
		},
		{
			Keys:    bson.D{{Key: "validuntil", Value: 1}},
			Options: options.Index().SetExpireAfterSeconds(32 * 3600), // Expire after 32 hours
		},
		{
			Options: options.Index().SetName("ServiceAlertActiveJourneyCancellation"),
			Keys: bson.D{
				{Key: "alerttype", Value: 1},
				{Key: "matchedidentifiers", Value: 1},
				{Key: "validuntil", Value: 1},
				{Key: "validfrom", Value: 1},
			},
		},
	}, options.CreateIndexes())
	if err != nil {
		log.Error().Err(err).Msg("Creating Index")
	}

	if err := EnsureNotificationTargetIndexes(context.Background()); err != nil {
		return err
	}

	// TfL tracker
	tflTrackerCollection := GetCollection("tfl_tracker")
	_, err = tflTrackerCollection.Indexes().CreateMany(context.Background(), []mongo.IndexModel{
		{
			Keys:    bson.D{{Key: "creationdatetime", Value: 1}},
			Options: options.Index().SetExpireAfterSeconds(4 * 3600), // Expire after 4 hours
		},
		{
			Keys: bson.D{{Key: "line", Value: 1}, {Key: "tripid", Value: 1}},
		},
	}, options.CreateIndexes())
	if err != nil {
		log.Error().Err(err).Msg("Creating Index")
	}
	return nil
}

func EnsureNotificationTargetIndexes(ctx context.Context) error {
	_, err := GetCollection("user_push_notification_target").Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "userid", Value: 1}}},
		{Keys: bson.D{{Key: "userid", Value: 1}, {Key: "pushnotificationtoken", Value: 1}}},
		// Legacy registrations have no device ID. Migrate them when the browser next presents its token.
		{Keys: bson.D{{Key: "userid", Value: 1}, {Key: "deviceid", Value: 1}},
			Options: options.Index().SetUnique(true).SetPartialFilterExpression(bson.M{"deviceid": bson.M{"$exists": true}})},
	})
	return err
}
