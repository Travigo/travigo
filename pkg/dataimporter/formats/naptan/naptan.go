package naptan

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"golang.org/x/sync/errgroup"
)

const (
	DateTimeFormat              string = "2006-01-02T15:04:05"
	defaultStopGroupBatchSize          = 5000
	defaultStopBatchSize               = 5000
	defaultStationStopBatchSize        = 500
	defaultImportWorkers               = 2
)

var (
	stationStopTypes  = map[string]bool{"MET": true, "RLY": true, "FER": true}
	skipStopTypes     = map[string]bool{"PLT": true, "RPL": true, "FBT": true, "TMU": true, "RSE": true, "FTD": true}
	platformStopTypes = map[string]bool{"PLT": true, "RPL": true, "FBT": true}
)

type NaPTAN struct {
	CreationDateTime     string `xml:",attr"`
	ModificationDateTime string `xml:",attr"`

	SchemaVersion string `xml:",attr"`

	StopPoints []*StopPoint
	StopAreas  []*StopArea
}

func naptanStopUpdate(stop *ctdf.Stop) bson.M {
	update := bson.M{"$set": stop}
	unset := bson.M{}
	// BSON omitempty would otherwise retain the previous active flag and
	// direction indicator. Explicit false also excludes inactive transfers.
	if !stop.Active {
		update["$set"] = struct {
			*ctdf.Stop `bson:",inline"`
			Active     bool
		}{stop, false}
	}
	if stop.Descriptor == "" {
		unset["descriptor"] = ""
	}
	if stop.PrimaryName == "" {
		unset["primaryname"] = ""
	}
	if len(stop.TransportTypes) == 0 {
		unset["transporttypes"] = ""
	}
	if len(stop.Associations) == 0 {
		unset["associations"] = ""
	}
	if stop.Bearing == "" {
		unset["bearing"] = ""
	}
	if stop.LocationType == "" {
		unset["locationtype"] = ""
	}
	if stop.Accessibility == nil {
		unset["accessibility"] = ""
	}
	if len(stop.Platforms) == 0 {
		unset["platforms"] = ""
	}
	if len(unset) > 0 {
		update["$unset"] = unset
	}
	return update
}

func (naptanDoc *NaPTAN) Validate() error {
	if naptanDoc.CreationDateTime == "" {
		return errors.New("CreationDateTime must be set")
	}
	if naptanDoc.ModificationDateTime == "" {
		return errors.New("ModificationDateTime must be set")
	}
	if naptanDoc.SchemaVersion != "2.4" && naptanDoc.SchemaVersion != "2.5" {
		return fmt.Errorf("SchemaVersion must be 2.4 or 2.5 but is %s", naptanDoc.SchemaVersion)
	}

	return nil
}

type bulkWriter interface {
	BulkWrite(context.Context, []mongo.WriteModel, ...*options.BulkWriteOptions) (*mongo.BulkWriteResult, error)
}

// A failed or unacknowledged batch must abort the import rather than allowing
// the manager to delete untouched records from the previous snapshot.
func writeBatches[T any](ctx context.Context, writer bulkWriter, phase string, source []T, batchSize int, build func([]T) []mongo.WriteModel) (int, error) {
	group, batchCtx := errgroup.WithContext(ctx)
	group.SetLimit(defaultImportWorkers)
	var acknowledged atomic.Int64
	batchNumber := 0
	for batch := range slices.Chunk(source, batchSize) {
		if batchCtx.Err() != nil {
			break
		}
		offset := batchNumber
		batchNumber++
		group.Go(func() error {
			if err := batchCtx.Err(); err != nil {
				return err
			}
			operations := build(batch)
			if len(operations) == 0 {
				return nil
			}
			result, err := writer.BulkWrite(batchCtx, operations, options.BulkWrite().SetOrdered(false))
			if err != nil {
				return fmt.Errorf("write NaPTAN %s batch %d: %w", phase, offset, err)
			}
			if result == nil || result.MatchedCount+result.UpsertedCount != int64(len(operations)) {
				return fmt.Errorf("write NaPTAN %s batch %d: incomplete acknowledgement for %d operations", phase, offset, len(operations))
			}
			acknowledged.Add(result.MatchedCount + result.UpsertedCount)
			return nil
		})
	}
	err := group.Wait()
	if err != nil {
		return int(acknowledged.Load()), err
	}
	return int(acknowledged.Load()), ctx.Err()
}

func (naptanDoc *NaPTAN) Import(dataset datasets.DataSet, datasource *ctdf.DataSourceReference) (datasets.DataImportReport, error) {
	if !dataset.SupportedObjects.Stops || !dataset.SupportedObjects.StopGroups {
		return datasets.DataImportReport{}, errors.New("this format requires stops & stopgroups to be enabled")
	}
	return naptanDoc.importWithWriters(context.Background(), dataset, datasource, database.GetCollection("stops_raw"), database.GetCollection("stop_groups"))
}

func (naptanDoc *NaPTAN) importWithWriters(ctx context.Context, dataset datasets.DataSet, datasource *ctdf.DataSourceReference, stopsCollection, stopGroupsCollection bulkWriter) (datasets.DataImportReport, error) {
	// This is the full national snapshot, not a regional subset. Never
	// replace it with an empty inventory or a source missing a station class.
	if len(naptanDoc.StopPoints) == 0 {
		return datasets.DataImportReport{}, errors.New("empty NaPTAN stop inventory")
	}
	if dataset.Identifier == "gb-dft-naptan" {
		types := make(map[string]bool, len(stationStopTypes))
		for _, stop := range naptanDoc.StopPoints {
			types[stop.StopClassification.StopType] = true
		}
		for stopType := range stationStopTypes {
			if !types[stopType] {
				return datasets.DataImportReport{}, fmt.Errorf("national NaPTAN snapshot missing station type %s", stopType)
			}
		}
		if len(naptanDoc.StopAreas) == 0 {
			return datasets.DataImportReport{}, errors.New("national NaPTAN snapshot missing stop areas")
		}
	}

	log.Info().Msg("Converting & Importing CTDF StopGroups into Mongo")
	stationStopGroups := map[string]bool{}
	var mutex sync.Mutex
	stopGroupCount, err := writeBatches(ctx, stopGroupsCollection, "stop groups", naptanDoc.StopAreas, defaultStopGroupBatchSize, func(batch []*StopArea) []mongo.WriteModel {
		operations := make([]mongo.WriteModel, 0, len(batch))
		for _, area := range batch {
			group := area.ToCTDF()
			group.DataSource = datasource
			if group.Type == "station" || group.Type == "port" {
				mutex.Lock()
				stationStopGroups[group.PrimaryIdentifier] = true
				mutex.Unlock()
			}
			operations = append(operations, mongo.NewUpdateOneModel().
				SetFilter(bson.M{"primaryidentifier": group.PrimaryIdentifier}).
				SetUpdate(bson.M{"$set": group}).SetUpsert(true))
		}
		return operations
	})
	if err != nil {
		return datasets.DataImportReport{}, err
	}
	log.Info().Int("count", stopGroupCount).Msg("Acknowledged NaPTAN stop group writes")

	log.Info().Msg("Converting & Importing CTDF Stops into Mongo")
	stationStopGroupContents := map[string][]*StopPoint{}
	var stationStops []*StopPoint
	stopCount, err := writeBatches(ctx, stopsCollection, "ordinary stops", naptanDoc.StopPoints, defaultStopBatchSize, func(batch []*StopPoint) []mongo.WriteModel {
		operations := make([]mongo.WriteModel, 0, len(batch))
		for _, point := range batch {
			stop := point.ToCTDF()
			stop.DataSource = datasource
			for _, association := range stop.Associations {
				if stationStopGroups[association.AssociatedIdentifier] {
					mutex.Lock()
					stationStopGroupContents[association.AssociatedIdentifier] = append(stationStopGroupContents[association.AssociatedIdentifier], point)
					mutex.Unlock()
				}
			}
			if stationStopTypes[point.StopClassification.StopType] {
				mutex.Lock()
				stationStops = append(stationStops, point)
				mutex.Unlock()
				continue
			}
			if skipStopTypes[point.StopClassification.StopType] {
				continue
			}
			operations = append(operations, mongo.NewUpdateOneModel().
				SetFilter(bson.M{"primaryidentifier": stop.PrimaryIdentifier}).
				SetUpdate(naptanStopUpdate(stop)).SetUpsert(true))
		}
		return operations
	})
	if err != nil {
		return datasets.DataImportReport{}, err
	}
	log.Info().Int("count", stopCount).Msg("Acknowledged NaPTAN ordinary stop writes")

	log.Info().Msg("Converting & Importing CTDF station Stops into Mongo")
	stationCount, err := writeBatches(ctx, stopsCollection, "station stops", stationStops, defaultStationStopBatchSize, func(batch []*StopPoint) []mongo.WriteModel {
		operations := make([]mongo.WriteModel, 0, len(batch))
		for _, stationPoint := range batch {
			station := stationPoint.ToCTDF()
			station.DataSource = datasource
			for _, area := range stationPoint.StopAreas {
				key := fmt.Sprintf("gb-stopgroup-%s", area.StopAreaCode)
				for _, point := range stationStopGroupContents[key] {
					if platformStopTypes[point.StopClassification.StopType] {
						stop := point.ToCTDF()
						station.Platforms = append(station.Platforms, &ctdf.StopPlatform{PrimaryIdentifier: stop.PrimaryIdentifier, PrimaryName: stop.PrimaryName, Location: stop.Location, Accessibility: stop.Accessibility})
						station.OtherIdentifiers = append(station.OtherIdentifiers, stop.PrimaryIdentifier)
					}
				}
			}
			operations = append(operations, mongo.NewUpdateOneModel().
				SetFilter(bson.M{"primaryidentifier": station.PrimaryIdentifier}).
				SetUpdate(naptanStopUpdate(station)).SetUpsert(true))
		}
		return operations
	})
	if err != nil {
		return datasets.DataImportReport{}, err
	}
	log.Info().Int("count", stationCount).Msg("Acknowledged NaPTAN station stop writes")
	log.Info().Msg("Successfully imported into MongoDB")

	return datasets.DataImportReport{
		ImportedStops:      stopCount + stationCount,
		ImportedStopGroups: stopGroupCount,
	}, nil
}
