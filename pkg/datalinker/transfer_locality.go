package datalinker

import (
	"context"
	"fmt"
	"math"

	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const (
	transferSnapshotTileDegrees        = 0.05
	transferRepairTileDegrees          = 0.01
	maxTransferLocalityTiles           = 50000
	maxTransferLocalityIDs             = 10000
	maxTransferLocalityIDBytes         = 1 << 20
	maxTransferIncrementalNeighborhood = 10000
)

func transferSnapshotTile(lat, lon float64) string {
	return transferTile(lat, lon, transferSnapshotTileDegrees)
}

func transferRepairSnapshotTile(lat, lon float64) string {
	return transferTile(lat, lon, transferRepairTileDegrees)
}

func transferTile(lat, lon, tileDegrees float64) string {
	// Normalize longitude so equivalent points around the date line share the
	// same bounded tile coordinate space.
	lon = math.Mod(lon+180, 360)
	if lon < 0 {
		lon += 360
	}
	lon -= 180
	latIndex := int(math.Floor((lat + 90) / tileDegrees))
	lonIndex := int(math.Floor((lon + 180) / tileDegrees))
	return fmt.Sprintf("%d:%d", latIndex, lonIndex)
}

// loadTransferNeighbourhood adds snapshots that could affect transfers around
// the supplied stops. Existing entries win because callers may have newer
// source snapshots than those persisted by the previous build.
func loadTransferNeighbourhood(ctx context.Context, seeds []transferSnapshot, radius int, into map[string]transferSnapshot, maxSnapshots, maxBytes int) error {
	if len(seeds) == 0 {
		return nil
	}
	tiles, ids := transferLocalityCandidates(seeds, radius)
	if tiles == nil {
		return errTransferRepairLimit
	}
	coll := database.GetCollection(transferSnapshotCollection)
	filter := transferLocalityFilter(tiles, ids)
	return loadTransferSnapshotQueryBounded(ctx, coll, filter, into, maxSnapshots, maxBytes)
}

func loadTransferSnapshotIDs(ctx context.Context, ids []string, into map[string]transferSnapshot, maxSnapshots, maxBytes int) error {
	ids = uniqueNonempty(ids)
	return forEachTransferRepairIDBatch(ids, func(batch []string) error {
		return loadTransferSnapshotQueryBounded(ctx, database.GetCollection(transferSnapshotCollection), bson.M{"_id": bson.M{"$in": batch}}, into, maxSnapshots, maxBytes)
	})
}

func loadTransferSnapshotQuery(ctx context.Context, coll *mongo.Collection, filter bson.M, into map[string]transferSnapshot) error {
	return loadTransferSnapshotQueryBounded(ctx, coll, filter, into, maxTransferIncrementalNeighborhood, transferRepairMaxCandidateBytes)
}

func loadTransferSnapshotQueryBounded(ctx context.Context, coll *mongo.Collection, filter bson.M, into map[string]transferSnapshot, maxNew, maxBytes int) error {
	if into == nil {
		return fmt.Errorf("transfer snapshot destination map is nil")
	}
	cur, err := coll.Find(ctx, filter, options.Find().SetBatchSize(512))
	if err != nil {
		return fmt.Errorf("read bounded transfer neighbourhood snapshots: %w", err)
	}
	defer cur.Close(ctx)
	if maxNew < 0 {
		maxNew = maxTransferIncrementalNeighborhood
	}
	if maxBytes < 0 {
		maxBytes = transferRepairMaxCandidateBytes
	}
	totalBytes := transferSnapshotMapMemoryEstimate(into)
	if totalBytes > maxBytes {
		return errTransferRepairLimit
	}
	for cur.Next(ctx) {
		var snapshot transferSnapshot
		if err := cur.Decode(&snapshot); err != nil {
			return fmt.Errorf("decode transfer neighbourhood snapshot: %w", err)
		}
		if _, exists := into[snapshot.ID]; exists {
			continue
		}
		if len(into) >= maxNew {
			return errTransferRepairLimit
		}
		snapshotBytes := transferSnapshotMemoryEstimate(snapshot)
		if totalBytes+snapshotBytes > maxBytes {
			return errTransferRepairLimit
		}
		into[snapshot.ID] = snapshot
		totalBytes += snapshotBytes
	}
	if err := cur.Err(); err != nil {
		return fmt.Errorf("read bounded transfer neighbourhood snapshots: %w", err)
	}
	return nil
}

func transferSnapshotMapMemoryEstimate(snapshots map[string]transferSnapshot) int {
	total := 0
	for _, snapshot := range snapshots {
		total += transferSnapshotMemoryEstimate(snapshot)
	}
	return total
}

func transferLocalityFilter(tiles, ids []string) bson.M {
	if tiles == nil {
		return bson.M{}
	}
	clauses := bson.A{}
	if len(tiles) > 0 {
		clauses = append(clauses, bson.M{"tile": bson.M{"$in": tiles}})
	}
	if len(ids) > 0 {
		values := ids
		clauses = append(clauses,
			bson.M{"_id": bson.M{"$in": values}},
			bson.M{"associations": bson.M{"$in": values}},
			bson.M{"platforms": bson.M{"$in": values}},
		)
	}
	if len(clauses) == 0 {
		return bson.M{}
	}
	return bson.M{"$or": clauses}
}

// A nil tile slice signals that the tile expansion exceeded its bound and the
// caller should use a full scan. IDs include both directions of references.
func transferLocalityCandidates(seeds []transferSnapshot, radius int) ([]string, []string) {
	if radius < 0 {
		radius = 0
	}
	latDelta := float64(radius) / 110500.0
	tileSet := make(map[string]struct{})
	idSet := make(map[string]struct{})
	idBytes := 0
	addID := func(id string) bool {
		if id == "" {
			return true
		}
		if _, exists := idSet[id]; exists {
			return true
		}
		idSet[id] = struct{}{}
		idBytes += len(id) + 16
		return idBytes <= maxTransferLocalityIDBytes
	}
	for _, seed := range seeds {
		for _, id := range seed.Associations {
			if !addID(id) {
				return nil, nil
			}
		}
		for _, id := range seed.Platforms {
			if !addID(id) {
				return nil, nil
			}
		}
		if !addID(seed.ID) {
			return nil, nil
		}

		minLat := math.Max(-90, seed.Latitude-latDelta)
		maxLat := math.Min(90, seed.Latitude+latDelta)
		lat0 := int(math.Floor((minLat + 90) / transferSnapshotTileDegrees))
		lat1 := int(math.Floor((maxLat + 90) / transferSnapshotTileDegrees))
		maxAbsLat := math.Max(math.Abs(minLat), math.Abs(maxLat))
		lonRange := 180.0
		if maxAbsLat < 89.999999 {
			lonRange = math.Min(180, float64(radius)/(110500*math.Cos(maxAbsLat*math.Pi/180)))
		}
		lonRange += transferSnapshotTileDegrees // include edge tiles touched by a point radius
		center := normalizedLongitude(seed.Longitude)
		lon0 := int(math.Floor((center - lonRange + 180) / transferSnapshotTileDegrees))
		lon1 := int(math.Floor((center + lonRange + 180) / transferSnapshotTileDegrees))
		if lonRange >= 180 {
			lon0, lon1 = 0, int(math.Round(360/transferSnapshotTileDegrees))-1
		}
		for lat := lat0; lat <= lat1; lat++ {
			for lon := lon0; lon <= lon1; lon++ {
				wrapped := lon % int(math.Round(360/transferSnapshotTileDegrees))
				if wrapped < 0 {
					wrapped += int(math.Round(360 / transferSnapshotTileDegrees))
				}
				tileSet[fmt.Sprintf("%d:%d", lat, wrapped)] = struct{}{}
				if len(tileSet) > maxTransferLocalityTiles || len(idSet) > maxTransferLocalityIDs {
					return nil, nil
				}
			}
		}
	}
	tiles, ids := make([]string, 0, len(tileSet)), make([]string, 0, len(idSet))
	for tile := range tileSet {
		tiles = append(tiles, tile)
	}
	for id := range idSet {
		ids = append(ids, id)
	}
	return tiles, ids
}

// transferRepairLocalityTiles uses a finer, repair-only tile grid. It bounds
// longitude by both the exact distance window and the existing walk-grid
// window, then filters candidates by exact directional distance.
func transferRepairLocalityTiles(seeds []transferSnapshot, radius int, incoming bool) []string {
	tileSet := make(map[string]struct{})
	for _, seed := range seeds {
		lat0, lat1, lon0, lon1, tileCount := transferRepairTileBounds(seed, radius, incoming)
		for lat := lat0; lat <= lat1; lat++ {
			for lon := lon0; lon <= lon1; lon++ {
				wrapped := lon % tileCount
				if wrapped < 0 {
					wrapped += tileCount
				}
				tileSet[fmt.Sprintf("%d:%d", lat, wrapped)] = struct{}{}
				if len(tileSet) > maxTransferLocalityTiles {
					return nil
				}
			}
		}
	}
	tiles := make([]string, 0, len(tileSet))
	for tile := range tileSet {
		tiles = append(tiles, tile)
	}
	return tiles
}

func transferRepairTileBounds(seed transferSnapshot, radius int, incoming bool) (lat0, lat1, lon0, lon1, tileCount int) {
	if radius < 0 {
		radius = 0
	}
	latDelta := float64(radius) / metresPerDegree
	minLat := math.Max(-90, seed.Latitude-latDelta)
	maxLat := math.Min(90, seed.Latitude+latDelta)
	lat0 = int(math.Floor((math.Nextafter(minLat, math.Inf(-1)) + 90) / transferRepairTileDegrees))
	lat1 = int(math.Floor((math.Nextafter(maxLat, math.Inf(1)) + 90) / transferRepairTileDegrees))
	tileCount = int(math.Round(360 / transferRepairTileDegrees))

	// Walking distance uses the origin's latitude. For incoming edges the
	// origin can lie anywhere in this band, including closer to the pole.
	latitude := seed.Latitude
	if incoming {
		latitude = math.Max(math.Abs(minLat), math.Abs(maxLat))
	}
	cosLatitude := math.Abs(math.Cos(latitude * math.Pi / 180))
	distanceLonRange := 180.0
	if cosLatitude > 0 {
		distanceLonRange = float64(radius) / (metresPerDegree * cosLatitude)
	}
	// The transfer grid compares raw longitudes (it does not wrap at the
	// date line), so clip the distance interval to valid stop coordinates
	// before intersecting it with the grid-cell interval.
	minLon := math.Max(-180, seed.Longitude-distanceLonRange)
	maxLon := math.Min(180, seed.Longitude+distanceLonRange)
	cellDegrees := float64(radius) / metresPerDegree
	if cellDegrees > 0 {
		gridCosLatitude := math.Max(cosLatitude, .01)
		gridRange := int(math.Ceil((float64(radius) / (metresPerDegree * gridCosLatitude)) / cellDegrees))
		if gridRange < 1 {
			gridRange = 1
		}
		fromGridLongitude := int(math.Floor(seed.Longitude / cellDegrees))
		gridMinLon := float64(fromGridLongitude-gridRange) * cellDegrees
		gridMaxLon := float64(fromGridLongitude+gridRange+1) * cellDegrees
		minLon = math.Max(minLon, gridMinLon)
		maxLon = math.Min(maxLon, gridMaxLon)
	}
	lon0 = int(math.Floor((math.Nextafter(minLon, math.Inf(-1)) + 180) / transferRepairTileDegrees))
	lon1 = int(math.Floor((math.Nextafter(maxLon, math.Inf(1)) + 180) / transferRepairTileDegrees))
	if maxLon-minLon >= 360 {
		lon0, lon1 = 0, tileCount-1
	}
	return lat0, lat1, lon0, lon1, tileCount
}

func normalizedLongitude(lon float64) float64 {
	lon = math.Mod(lon+180, 360)
	if lon < 0 {
		lon += 360
	}
	return lon - 180
}

func uniqueNonempty(ids []string) []string {
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, exists := seen[id]; !exists {
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	return out
}

func ensureTransferLocalityIndexes(ctx context.Context) error {
	coll := database.GetCollection(transferSnapshotCollection)
	indexes := []mongo.IndexModel{
		{Keys: bson.D{{Key: "tile", Value: 1}}},
		{Keys: bson.D{{Key: "associations", Value: 1}}},
		{Keys: bson.D{{Key: "platforms", Value: 1}}},
	}
	if _, err := coll.Indexes().CreateMany(ctx, indexes, options.CreateIndexes()); err != nil {
		return fmt.Errorf("ensure transfer snapshot locality indexes: %w", err)
	}
	return nil
}
