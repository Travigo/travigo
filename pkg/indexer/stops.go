package indexer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/travigo/travigo/pkg/dataaggregator"
	"github.com/travigo/travigo/pkg/dataaggregator/query"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"github.com/travigo/travigo/pkg/dataimporter/manager"
	"github.com/travigo/travigo/pkg/datasetversion"
	"github.com/travigo/travigo/pkg/stopservices"

	"github.com/rs/zerolog/log"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"

	"github.com/elastic/go-elasticsearch/v8/esapi"
	"github.com/elastic/go-elasticsearch/v8/esutil"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/elastic_client"
)

func IndexStops(ctx context.Context) error {
	versions := database.GetCollection("dataset_versions")
	if err := invalidateRetiredStopIndexes(ctx, versions); err != nil {
		return err
	}
	// A missing shared index invalidates every dataset checkpoint. Checking this
	// before rebuilding any dataset prevents the first rebuild from making the
	// index exist and hiding the missing documents from later datasets.
	exists, err := indexExists(ctx, stopDatasetIndexName(""))
	if err != nil {
		return err
	}
	legacyIndexes, err := hasLegacyStopIndexes(ctx)
	if err != nil {
		return err
	}
	if !exists || legacyIndexes {
		if _, err := versions.UpdateMany(ctx, bson.M{"indexedstopsversion": bson.M{"$exists": true}},
			bson.M{"$unset": bson.M{"indexedstopsversion": ""}}); err != nil {
			return fmt.Errorf("invalidate stop index checkpoints for missing shared index: %w", err)
		}
	}
	for _, dataset := range manager.GetRegisteredDataSets() {
		if !dataset.SupportedObjects.Stops ||
			dataset.ImportDestination == datasets.ImportDestinationRealtimeQueue ||
			dataset.ImportDestination == datasets.ImportDestinationSpecificRunner {
			continue
		}
		if err := indexStopDataset(ctx, versions, dataset.Identifier); err != nil {
			return fmt.Errorf("index stop dataset %s: %w", dataset.Identifier, err)
		}
	}
	return nil
}

// RequestStopIndexRebuild records that retired data can affect the search
// documents of retained feeds.
func RequestStopIndexRebuild(ctx context.Context, affected []string) error {
	// Combine overlapping requests in the same write as their timestamp.
	// A pending request without a dataset list covers the entire index.
	var scope any = "$$REMOVE"
	if affected != nil {
		pendingFull := bson.M{"$and": bson.A{
			bson.M{"$ne": bson.A{bson.M{"$type": "$stopindexrebuildafter"}, "missing"}},
			bson.M{"$not": bson.A{bson.M{"$isArray": "$stopindexdatasets"}}},
		}}
		union := bson.M{"$setUnion": bson.A{bson.M{"$ifNull": bson.A{"$stopindexdatasets", bson.A{}}}, bson.M{"$literal": affected}}}
		scope = bson.M{"$cond": bson.A{pendingFull, "$$REMOVE", union}}
	}
	update := mongo.Pipeline{{{Key: "$set", Value: bson.M{
		"stopindexrebuildafter": bson.M{"$max": bson.A{"$stopindexrebuildafter", time.Now()}},
		"stopindexdatasets":     scope,
	}}}}
	_, err := database.GetCollection("dataset_versions").UpdateOne(ctx,
		bson.M{"dataset": datasetversion.LinkerDataset("stop")},
		update,
		options.Update().SetUpsert(true))
	if err != nil {
		return fmt.Errorf("request stop index rebuild: %w", err)
	}
	return nil
}

func invalidateRetiredStopIndexes(ctx context.Context, versions *mongo.Collection) error {
	filter := bson.M{"dataset": datasetversion.LinkerDataset("stop")}
	var pending struct {
		RebuildAfter time.Time `bson:"stopindexrebuildafter"`
		Datasets     []string  `bson:"stopindexdatasets"`
	}
	err := versions.FindOne(ctx, filter).Decode(&pending)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load stop index rebuild request: %w", err)
	}
	if pending.RebuildAfter.IsZero() {
		return nil
	}
	linkers := []string{datasetversion.LinkerDataset("stop"), datasetversion.LinkerDataset("service"), datasetversion.LinkerDataset("journey")}
	published, err := versions.Distinct(ctx, "dataset", bson.M{
		"dataset": bson.M{"$in": linkers}, "lastmodified": bson.M{"$gt": pending.RebuildAfter},
	})
	if err != nil {
		return fmt.Errorf("check retirement relinking: %w", err)
	}
	if len(published) != len(linkers) {
		return errors.New("link stops, services and journeys after dataset retirement before indexing stops")
	}
	current, err := stopservices.IsCurrent(ctx, database.Instance.Database)
	if err != nil {
		return fmt.Errorf("check stop-services freshness: %w", err)
	}
	if !current {
		// Keep the rebuild request and checkpoints intact. A pending refresh
		// can finish without publishing all datasets while a writer is active.
		log.Warn().Time("rebuild_after", pending.RebuildAfter).
			Msg("Stop-services view is not current; deferring retirement rebuild and continuing normal stop indexing")
		return nil
	}

	// Clear the request after invalidating the checkpoints. A failed index build
	// then resumes using the usual per-dataset checkpoints.
	checkpoints := bson.M{"indexedstopsversion": bson.M{"$exists": true}}
	if pending.Datasets != nil {
		checkpoints["dataset"] = bson.M{"$in": pending.Datasets}
	}
	if _, err := versions.UpdateMany(ctx, checkpoints,
		bson.M{"$unset": bson.M{"indexedstopsversion": ""}}); err != nil {
		return fmt.Errorf("invalidate stop index checkpoints: %w", err)
	}
	filter["stopindexrebuildafter"] = pending.RebuildAfter
	// Requests can share a BSON millisecond. Only acknowledge the scope read.
	filter["stopindexdatasets"] = pending.Datasets
	if pending.Datasets == nil {
		filter["stopindexdatasets"] = bson.M{"$exists": false}
	}
	result, err := versions.UpdateOne(ctx, filter, bson.M{"$unset": bson.M{"stopindexrebuildafter": "", "stopindexdatasets": ""}})
	if err != nil {
		return fmt.Errorf("clear stop index rebuild request: %w", err)
	}
	if result.MatchedCount != 1 {
		return errors.New("stop index rebuild request changed during invalidation")
	}
	return nil
}

func indexStopDataset(ctx context.Context, versions *mongo.Collection, datasetID string) error {
	filter := bson.M{"dataset": datasetID}
	var source ctdf.DatasetVersion
	err := versions.FindOne(ctx, filter).Decode(&source)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load dataset version: %w", err)
	}

	indexName := stopDatasetIndexName(datasetID)
	// This comparison tracks the stop import. Service and journey dependencies
	// embedded in the index have their own refresh lifecycle.
	if !source.IndexedStopsVersion.IsZero() && !source.LastModified.After(source.IndexedStopsVersion) {
		exists, err := indexExists(ctx, indexName)
		if err != nil {
			return err
		}
		if exists {
			return nil
		}

		// The rebuild will create the index before it finishes writing. Clear
		// the old checkpoint so a retry cannot mistake a partial index for success.
		if _, err := versions.UpdateOne(ctx, filter, bson.M{"$unset": bson.M{"indexedstopsversion": ""}}); err != nil {
			return fmt.Errorf("clear checkpoint for missing index: %w", err)
		}
	}

	log.Info().Str("dataset", datasetID).Time("version", source.LastModified).Msg("Indexing stop dataset")
	if err := rebuildStopIndex(ctx, indexName, datasetID); err != nil {
		return err
	}
	result, err := versions.UpdateOne(ctx, filter, bson.M{"$max": bson.M{"indexedstopsversion": source.LastModified}})
	if err != nil {
		return fmt.Errorf("save stop index checkpoint: %w", err)
	}
	if result.MatchedCount == 0 {
		return fmt.Errorf("save stop index checkpoint: source version disappeared")
	}
	log.Info().Str("dataset", datasetID).Msg("Indexed stop dataset")
	return nil
}

func stopDatasetIndexName(_ string) string {
	return "travigo-stops"
}

// DeleteStopDatasetIndex removes the search index of a retired stop dataset.
func DeleteStopDatasetIndex(ctx context.Context, datasetID string) error {
	if datasetID == "" || strings.ContainsAny(datasetID, "*,?/%\\") {
		return fmt.Errorf("invalid dataset ID for stop index deletion: %q", datasetID)
	}
	if err := deleteStopDatasetDocuments(ctx, datasetID); err != nil {
		return err
	}
	// Remove this datasource's old index too, so retirement also cleans up
	// installations that have not yet completed the shared-index migration.
	return deleteIndex(ctx, fmt.Sprintf("travigo-stops-%s", datasetID))
}

func deleteStopDatasetDocuments(ctx context.Context, datasetID string) error {
	indexName := stopDatasetIndexName("")
	exists, err := indexExists(ctx, indexName)
	if err != nil || !exists {
		return err
	}
	body, err := json.Marshal(map[string]interface{}{
		"query": map[string]interface{}{
			"term": map[string]interface{}{"DatasetID": datasetID},
		},
	})
	if err != nil {
		return fmt.Errorf("encode stop dataset deletion query: %w", err)
	}
	refresh := true
	request := esapi.DeleteByQueryRequest{
		Index:   []string{indexName},
		Body:    bytes.NewReader(body),
		Refresh: &refresh,
	}
	resp, err := request.Do(ctx, elastic_client.Client)
	if err != nil {
		return fmt.Errorf("delete stop dataset documents: %w", err)
	}
	defer resp.Body.Close()
	if resp.IsError() {
		return fmt.Errorf("delete stop dataset documents: %s", resp.String())
	}
	var result struct {
		TimedOut bool              `json:"timed_out"`
		Failures []json.RawMessage `json:"failures"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return fmt.Errorf("decode stop dataset deletion result: %w", err)
	}
	if result.TimedOut || len(result.Failures) > 0 {
		return fmt.Errorf("delete stop dataset documents incomplete: timed_out=%t failures=%d", result.TimedOut, len(result.Failures))
	}
	return nil
}

func indexExists(ctx context.Context, indexName string) (bool, error) {
	request := esapi.IndicesExistsRequest{Index: []string{indexName}}
	resp, err := request.Do(ctx, elastic_client.Client)
	if err != nil {
		return false, fmt.Errorf("check stop index: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == 404 {
		return false, nil
	}
	if resp.StatusCode != 200 {
		return false, fmt.Errorf("check stop index: %s", resp.Status())
	}
	return true, nil
}

func deleteIndex(ctx context.Context, indexName string) error {
	request := esapi.IndicesDeleteRequest{Index: []string{indexName}}
	resp, err := request.Do(ctx, elastic_client.Client)
	if err != nil {
		return fmt.Errorf("delete stop index: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 404 && resp.IsError() {
		return fmt.Errorf("delete stop index: %s", resp.Status())
	}
	return nil
}

func deleteLegacyStopIndexes(ctx context.Context) error {
	resp, err := elastic_client.Client.Cat.Indices(
		elastic_client.Client.Cat.Indices.WithContext(ctx),
		elastic_client.Client.Cat.Indices.WithIndex("travigo-stops-*"),
		elastic_client.Client.Cat.Indices.WithFormat("json"),
	)
	if err != nil {
		return fmt.Errorf("list legacy stop indexes: %w", err)
	}
	defer resp.Body.Close()
	if resp.IsError() {
		return fmt.Errorf("list legacy stop indexes: %s", resp.Status())
	}

	var indexes []struct {
		Index string `json:"index"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&indexes); err != nil {
		return fmt.Errorf("decode stop indexes: %w", err)
	}

	for _, index := range indexes {
		if index.Index != stopDatasetIndexName("") {
			if err := deleteIndex(ctx, index.Index); err != nil {
				return fmt.Errorf("delete legacy stop index %s: %w", index.Index, err)
			}
		}
	}
	return nil
}

func setStopIndexReplicas(ctx context.Context, replicas int) error {
	exists, err := indexExists(ctx, stopDatasetIndexName(""))
	if err != nil || !exists {
		return err
	}
	request := esapi.IndicesPutSettingsRequest{
		Index: []string{stopDatasetIndexName("")},
		Body:  strings.NewReader(fmt.Sprintf(`{"index":{"number_of_replicas":%d}}`, replicas)),
	}
	resp, err := request.Do(ctx, elastic_client.Client)
	if err != nil {
		return fmt.Errorf("set stop index replicas: %w", err)
	}
	defer resp.Body.Close()
	if resp.IsError() {
		return fmt.Errorf("set stop index replicas: %s", resp.String())
	}
	return nil
}

func hasLegacyStopIndexes(ctx context.Context) (bool, error) {
	resp, err := elastic_client.Client.Cat.Indices(
		elastic_client.Client.Cat.Indices.WithContext(ctx),
		elastic_client.Client.Cat.Indices.WithIndex("travigo-stops-*"),
		elastic_client.Client.Cat.Indices.WithFormat("json"),
	)
	if err != nil {
		return false, fmt.Errorf("list legacy stop indexes: %w", err)
	}
	defer resp.Body.Close()
	if resp.IsError() {
		return false, fmt.Errorf("list legacy stop indexes: %s", resp.Status())
	}
	var indexes []struct {
		Index string `json:"index"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&indexes); err != nil {
		return false, fmt.Errorf("decode legacy stop indexes: %w", err)
	}
	return len(indexes) > 0, nil
}

func createStopIndex(ctx context.Context, indexName string) error {
	mapping := `{
		"settings": {
			"number_of_shards": 1,
			"number_of_replicas": 0
		},
		"mappings": {
			"properties": {
				"DatasetID": {"type": "keyword"},
				"Location": {
					"properties": {
						"coordinates": {
							"type": "float"
						},
						"type": {
							"type": "text",
							"fields": {
								"keyword": {
									"type": "keyword",
									"ignore_above": 256
								}
							}
						}
					}
				},
				"OtherIdentifiers": {
					"type": "text",
					"fields": {
						"keyword": {
							"type": "keyword",
							"ignore_above": 256
						}
					}
				},
				"OtherNames": {
					"type": "text",
					"fields": {
						"keyword": {
							"type": "keyword",
							"ignore_above": 256
						}
					}
				},
				"PrimaryIdentifier": {
					"type": "text",
					"fields": {
						"keyword": {
							"type": "keyword",
							"ignore_above": 256
						}
					}
				},
				"AlternativeNames": {"type":"text"},
				"PrimaryName": {
					"type": "text",
					"fields": {
						"keyword": {
							"type": "keyword",
							"ignore_above": 256
						},
						"search_as_you_type": {
							"type": "search_as_you_type"
						}
					}
				},
				"TransportTypes": {
					"type": "text",
					"fields": {
						"keyword": {
							"type": "keyword",
							"ignore_above": 256
						}
					}
				}
			}
		}
	}`

	indexReq := esapi.IndicesCreateRequest{
		Index: indexName,
		Body:  strings.NewReader(mapping),
	}

	resp, err := indexReq.Do(ctx, elastic_client.Client)
	if err != nil {
		return fmt.Errorf("create stop index: %w", err)
	}
	defer resp.Body.Close()
	if resp.IsError() {
		return fmt.Errorf("create stop index: %s", resp.String())
	}
	var result struct {
		Acknowledged bool `json:"acknowledged"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return fmt.Errorf("decode stop index creation result: %w", err)
	}
	if !result.Acknowledged {
		return fmt.Errorf("stop index creation was not acknowledged")
	}
	return nil
}

func rebuildStopIndex(ctx context.Context, indexName, datasetID string) error {
	// Dataset documents are replaced independently inside one shared index.
	// A failed rebuild can be retried by deleting this dataset's partial rows.
	if err := deleteStopDatasetDocuments(ctx, datasetID); err != nil {
		return err
	}
	exists, err := indexExists(ctx, indexName)
	if err != nil {
		return err
	}
	if !exists {
		if err := createStopIndex(ctx, indexName); err != nil {
			return err
		}
	}

	bulk, err := esutil.NewBulkIndexer(esutil.BulkIndexerConfig{
		// Keep bulk buffers within 8 MiB even on high-core batch nodes.
		NumWorkers:    4,
		FlushBytes:    2 << 20,
		Client:        elastic_client.Client,
		Index:         indexName,
		FlushInterval: 15 * time.Second,
		OnError: func(_ context.Context, err error) {
			log.Error().Err(err).Str("index", indexName).Msg("Stop index bulk request failed")
		},
	})
	if err != nil {
		return fmt.Errorf("create stop bulk indexer: %w", err)
	}
	indexErr := indexStopsFromMongo(ctx, datasetID, bulk)
	closeErr := bulk.Close(ctx)
	if err := errors.Join(indexErr, closeErr); err != nil {
		return err
	}
	stats := bulk.Stats()
	if stats.NumFailed != 0 || stats.NumIndexed != stats.NumAdded {
		return fmt.Errorf("stop index bulk writes incomplete: indexed %d of %d stops (%d failed)", stats.NumIndexed, stats.NumAdded, stats.NumFailed)
	}

	refresh := esapi.IndicesRefreshRequest{Index: []string{indexName}}
	resp, err := refresh.Do(ctx, elastic_client.Client)
	if err != nil {
		return fmt.Errorf("refresh stop index: %w", err)
	}
	defer resp.Body.Close()
	if resp.IsError() {
		return fmt.Errorf("refresh stop index: %s", resp.String())
	}
	var result struct {
		Shards struct {
			Successful int `json:"successful"`
			Failed     int `json:"failed"`
		} `json:"_shards"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return fmt.Errorf("decode stop index refresh result: %w", err)
	}
	if result.Shards.Failed > 0 || result.Shards.Successful == 0 {
		return fmt.Errorf("stop index refresh incomplete: %d successful shards, %d failed", result.Shards.Successful, result.Shards.Failed)
	}
	return nil
}

type basicService struct {
	PrimaryIdentifier    string
	ServiceName          string
	OperatorRef          string
	BrandColour          string
	SecondaryBrandColour string
	BrandIcon            string
	TransportType        ctdf.TransportType
}

const railDepartureBoardWarmConcurrency = 4
const stopServiceIndexBatchSize = 250

func indexStopsFromMongo(ctx context.Context, datasetID string, bulk esutil.BulkIndexer) error {
	now := time.Now()
	stopsCollection := database.GetCollection("stops")

	cursor, err := stopsCollection.Find(ctx, bson.M{"datasource.datasetid": datasetID})
	if err != nil {
		return fmt.Errorf("fetch stops: %w", err)
	}
	defer cursor.Close(ctx)

	railWarmJobs := make(chan *ctdf.Stop, railDepartureBoardWarmConcurrency)
	var railWarmGroup sync.WaitGroup
	var railWarmRequested atomic.Int64
	var railWarmCompleted atomic.Int64
	var railWarmErrors atomic.Int64
	for worker := 0; worker < railDepartureBoardWarmConcurrency; worker++ {
		railWarmGroup.Add(1)
		go func() {
			defer railWarmGroup.Done()
			for stop := range railWarmJobs {
				_, err := dataaggregator.Lookup[[]*ctdf.DepartureBoard](query.DepartureBoard{
					Stop:          stop,
					Count:         1,
					StartDateTime: now,
				})
				if err != nil {
					railWarmErrors.Add(1)
					log.Warn().Err(err).Str("stop", stop.PrimaryIdentifier).Msg("Failed to warm rail departure board cache")
					continue
				}
				railWarmCompleted.Add(1)
			}
		}()
	}

	totalStops := 0
	inactiveSkipped := 0
	railInactiveSkipped := 0
	indexedStops := 0
	railIndexedStops := 0
	activeStops := make([]*ctdf.Stop, 0, stopServiceIndexBatchSize)
	indexStopBatch := func(stops []*ctdf.Stop) error {
		if len(stops) == 0 {
			return nil
		}
		servicesByStop, err := dataaggregator.Lookup[map[string][]*ctdf.Service](query.ServicesByStops{
			Stops:   stops,
			Context: ctx,
		})
		if err != nil {
			return fmt.Errorf("load services for stop batch starting at %s: %w", stops[0].PrimaryIdentifier, err)
		}

		for _, stop := range stops {
			services := servicesByStop[stop.PrimaryIdentifier]
			basicServices := make([]*basicService, 0, len(services))

			// Force a filling of the cache of the stops journeys for rail only - TODO a bit of a hack
			// Performance Review [Set N] [PR098] [P2] (indexing): Sending to this small warm-up queue
			// blocks the Mongo cursor and all subsequent index production when boards are
			// slow. Count=1 still runs full board/realtime/estimate work and can trigger
			// graph-to-Mongo fallback. Decouple optional warming from successful index
			// publication and warm only versioned static cache entries with a time budget.
			if len(stop.TransportTypes) == 1 && stop.TransportTypes[0] == ctdf.TransportTypeRail {
				railWarmRequested.Add(1)
				select {
				case railWarmJobs <- stop:
				case <-ctx.Done():
					return ctx.Err()
				}
			}

			for _, service := range services {
				basicServices = append(basicServices, &basicService{
					PrimaryIdentifier:    service.PrimaryIdentifier,
					ServiceName:          service.ServiceName,
					OperatorRef:          service.OperatorRef,
					BrandColour:          service.BrandColour,
					SecondaryBrandColour: service.SecondaryBrandColour,
					BrandIcon:            service.BrandIcon,
					TransportType:        service.TransportType,
				})
			}

			jsonStop, err := json.Marshal(map[string]interface{}{
				"DatasetID":         datasetID,
				"PrimaryIdentifier": stop.PrimaryIdentifier,
				"OtherIdentifiers":  stop.OtherIdentifiers,
				"PrimaryName":       stop.PrimaryName,
				"AlternativeNames":  stop.AlternativeNames,
				"Descriptor":        stop.Descriptor,
				"TransportTypes":    stop.TransportTypes,
				"Location":          stop.Location,
				"Services":          basicServices,
			})
			if err != nil {
				return fmt.Errorf("encode stop %s: %w", stop.PrimaryIdentifier, err)
			}
			if err := bulk.Add(ctx, esutil.BulkIndexerItem{
				DocumentID: datasetID + ":" + stop.PrimaryIdentifier,
				Action:     "index",
				Body:       bytes.NewReader(jsonStop),
				OnFailure: func(_ context.Context, item esutil.BulkIndexerItem, response esutil.BulkIndexerResponseItem, err error) {
					log.Error().Err(err).Str("stop", item.DocumentID).Str("reason", response.Error.Reason).Msg("Failed to index stop")
				},
			}); err != nil {
				return fmt.Errorf("queue stop %s: %w", stop.PrimaryIdentifier, err)
			}
			indexedStops++
			if stopHasTransportType(stop, ctdf.TransportTypeRail) {
				railIndexedStops++
			}
		}
		return nil
	}

	defer func() {
		close(railWarmJobs)
		railWarmGroup.Wait()
		log.Info().
			Int("total_stops", totalStops).
			Int("indexed_stops", indexedStops).
			Int("rail_indexed_stops", railIndexedStops).
			Int("inactive_skipped", inactiveSkipped).
			Int("rail_inactive_skipped", railInactiveSkipped).
			Int64("rail_cache_warm_requested", railWarmRequested.Load()).
			Int64("rail_cache_warm_completed", railWarmCompleted.Load()).
			Int64("rail_cache_warm_errors", railWarmErrors.Load()).
			Msg("Scanned stops for indexing")
	}()

	for cursor.Next(ctx) {
		stop := new(ctdf.Stop)
		if err := cursor.Decode(stop); err != nil {
			return fmt.Errorf("decode stop: %w", err)
		}

		totalStops++

		if !stop.Active {
			inactiveSkipped++
			if stopHasTransportType(stop, ctdf.TransportTypeRail) {
				railInactiveSkipped++
			}
			continue
		}

		activeStops = append(activeStops, stop)
		if len(activeStops) == cap(activeStops) {
			if err := indexStopBatch(activeStops); err != nil {
				return err
			}
			activeStops = activeStops[:0]
		}
	}
	if err := cursor.Err(); err != nil {
		return fmt.Errorf("iterate stops: %w", err)
	}
	if err := indexStopBatch(activeStops); err != nil {
		return err
	}
	return nil
}

func stopHasTransportType(stop *ctdf.Stop, transportType ctdf.TransportType) bool {
	if stop == nil {
		return false
	}

	for _, stopTransportType := range stop.TransportTypes {
		if stopTransportType == transportType {
			return true
		}
	}

	return false
}
