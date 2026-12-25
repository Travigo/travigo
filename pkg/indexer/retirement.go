package indexer

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/datasetversion"
	"github.com/travigo/travigo/pkg/stopservices"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// RetiredStopIndexScope runs while raw rows and the previous linked records
// still exist. A nil scope means invalidate every checkpoint. Never narrow an
// outstanding request or infer dependencies from a partially deleted feed.
func RetiredStopIndexScope(ctx context.Context, ids []string) []string {
	scope, err := retiredStopIndexScope(ctx, ids)
	if err != nil {
		log.Warn().Err(err).Msg("Cannot bound retired stop dependencies, requesting full stop indexing")
		return nil
	}
	return scope
}

func retiredStopIndexScope(ctx context.Context, ids []string) ([]string, error) {
	pending := bson.A{
		bson.M{"dataset": datasetversion.LinkerDataset("stop"), "stopindexrebuildafter": bson.M{"$exists": true}},
		bson.M{"dataset": datasetversion.GraphRetirementDataset, string(datasetversion.GraphJourneys): bson.M{"$exists": true}},
	}
	err := database.GetCollection("dataset_versions").FindOne(ctx, bson.M{"$or": pending}).Err()
	if err == nil {
		return nil, nil
	}
	if !errors.Is(err, mongo.ErrNoDocuments) {
		return nil, err
	}

	// A cancelled import may have replaced raw identifiers while the live
	// merged records still contain the previous ones. Both linkers must have
	// completed after every retiring source before we can follow its aliases.
	stop, service := datasetversion.LinkerDataset("stop"), datasetversion.LinkerDataset("service")
	versions, err := database.GetCollection("dataset_versions").Find(ctx, bson.M{"dataset": bson.M{"$in": slices.Concat(ids, []string{stop, service})}},
		options.Find().SetProjection(bson.M{"dataset": 1, "lastmodified": 1}))
	if err != nil {
		return nil, err
	}
	defer versions.Close(ctx)
	stamps := make(map[string]time.Time)
	for versions.Next(ctx) {
		var row struct {
			Dataset      string
			LastModified time.Time
		}
		if err := versions.Decode(&row); err != nil {
			return nil, err
		}
		if row.LastModified.IsZero() || !stamps[row.Dataset].IsZero() {
			return nil, nil
		}
		stamps[row.Dataset] = row.LastModified
	}
	if err := versions.Err(); err != nil {
		return nil, err
	}
	for _, id := range ids {
		if stamps[id].IsZero() || !stamps[stop].After(stamps[id]) || !stamps[service].After(stamps[id]) {
			return nil, nil
		}
	}

	current, err := stopservices.IsCurrent(ctx, database.Instance.Database)
	if err != nil || !current {
		return nil, err
	}

	// Bound the identifier lists sent back to Mongo. The distinct result is
	// itself capped by Mongo's BSON limit; oversized responses also fall back.
	distinct := func(collection, field string, filter bson.M) ([]string, error) {
		values, err := database.GetCollection(collection).Distinct(ctx, field, filter)
		if err != nil {
			return nil, err
		}
		refs := make([]string, 0, len(values))
		size := 0
		for _, v := range values {
			if field == "otheridentifiers" && (v == nil || v == "") {
				continue
			}
			id, ok := v.(string)
			size += len(id)
			if !ok || id == "" || size > 1<<20 || len(refs) >= 20000 {
				return nil, fmt.Errorf("invalid or excessive %s identifiers in %s", field, collection)
			}
			refs = append(refs, id)
		}
		return refs, nil
	}
	owned := bson.M{"datasource.datasetid": bson.M{"$in": ids}}
	stops, err := distinct("stops_raw", "primaryidentifier", owned)
	if err != nil {
		return nil, err
	}
	for _, id := range stops {
		// Manual merge markers are removed from the linked identifiers.
		if strings.HasPrefix(id, "travigo-internalmerge-") {
			return nil, nil
		}
	}
	lookup := func(refs []string) bson.M {
		in := bson.M{"$in": refs}
		return bson.M{"$or": bson.A{bson.M{"primaryidentifier": in}, bson.M{"otheridentifiers": in}}}
	}
	// A merged service may be used under any of its raw identifiers, including
	// by journeys belonging to retained feeds.
	services, err := distinct("services_raw", "primaryidentifier", owned)
	if err != nil {
		return nil, err
	}
	linked := lookup(services)
	for _, field := range []string{"primaryidentifier", "otheridentifiers"} {
		aliases, err := distinct("services", field, linked)
		if err != nil {
			return nil, err
		}
		services = append(services, aliases...)
	}
	// The refs index starts with dataset, not service. Resolve other feeds'
	// calls through the live journey service index to avoid a global refs scan.
	refs, err := distinct(stopservices.RefsCollectionName, "stopref", bson.M{"dataset": bson.M{"$in": ids}})
	if err != nil {
		return nil, err
	}
	if len(services) > 0 {
		shared, err := distinct(database.JourneysCollectionName, "calls.stopref", bson.M{
			"serviceref": bson.M{"$in": services}, "datasource.datasetid": bson.M{"$nin": ids},
		})
		if err != nil {
			return nil, err
		}
		refs = append(refs, shared...)
	}
	if len(stops) == 0 && len(services) == 0 && len(refs) == 0 {
		return nil, nil
	}
	in := bson.M{"$in": append(refs, stops...)}
	affected := bson.M{"$or": bson.A{
		bson.M{"primaryidentifier": in}, bson.M{"otheridentifiers": in},
		bson.M{"platforms.primaryidentifier": bson.M{"$in": refs}},
	}}
	owners, err := distinct("stops", "datasource.datasetid", affected)
	if err != nil {
		return nil, err
	}
	// When the retired feed owned a merged stop its surviving members can
	// become independent documents under different dataset IDs.
	peers, err := distinct("stops", "otheridentifiers", lookup(stops))
	if err != nil {
		return nil, err
	}
	raw, err := distinct("stops_raw", "datasource.datasetid", bson.M{"primaryidentifier": bson.M{"$in": peers}})
	if err != nil {
		return nil, err
	}
	owners = append(owners, raw...)
	slices.Sort(owners)
	return slices.DeleteFunc(slices.Compact(owners), func(id string) bool { return slices.Contains(ids, id) }), nil
}
