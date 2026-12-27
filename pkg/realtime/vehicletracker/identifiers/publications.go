package identifiers

import (
	"context"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// Refresh published checkpoints once per process, outside the observation
// path. A failed read must leave the last complete snapshot intact.
var publications atomic.Value

func WatchPublications(ctx context.Context) {
	refresh := func() {
		read, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		keys, err := PublishedVersions(read)
		if err != nil {
			log.Warn().Err(err).Msg("Unable to refresh tracker timetable versions")
			return
		}
		publications.Store(keys)
	}
	refresh()
	go func() {
		tick := time.NewTicker(time.Minute)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				refresh()
			}
		}
	}()
}

func PublishedVersions(ctx context.Context) (map[string]string, error) {
	cursor, err := database.GetCollection("dataset_versions").Find(ctx, bson.M{"publishedjourneysversion": bson.M{"$exists": true}}, options.Find().SetProjection(bson.M{"dataset": 1, "publishedjourneysversion": 1}))
	if err != nil {
		return nil, err
	}
	var versions []ctdf.DatasetVersion
	if err := cursor.All(ctx, &versions); err != nil {
		return nil, err
	}
	return publicationKeys(versions), nil
}

func matchesRegionalDataset(pattern, dataset string) bool {
	prefix, suffix, ok := strings.Cut(pattern, "*")
	return ok && prefix != "" && len(dataset) > len(prefix)+len(suffix) &&
		strings.HasPrefix(dataset, prefix) && strings.HasSuffix(dataset, suffix)
}

func publicationKeys(versions []ctdf.DatasetVersion) map[string]string {
	keys := map[string]string{}
	groups := map[string]uint64{}
	for _, v := range versions {
		if v.PublishedJourneysVersion.IsZero() {
			continue
		}
		ver := strconv.FormatInt(v.PublishedJourneysVersion.UnixMilli(), 10)
		keys[v.Dataset] = ver
		// Regional wildcard feeds share one identification namespace.
		for _, pattern := range []string{"gb-dft-bods-gtfs-schedule-*", "us-nyc-mta-bus-*-gtfs-schedule", cyprusMotionSchedules} {
			if matchesRegionalDataset(pattern, v.Dataset) {
				groups[pattern] ^= xxhash.Sum64String(v.Dataset + "@" + ver)
			}
		}
	}
	for pattern, hash := range groups {
		keys[pattern] = strconv.FormatUint(hash, 16)
	}
	return keys
}

func Publication(dataset string) string {
	keys, _ := publications.Load().(map[string]string)
	return keys[dataset]
}

func JourneyCacheKey(id string) string {
	dataset, _, ok := strings.Cut(id, "-journey-")
	if ok {
		if version := Publication(dataset); version != "" {
			return id + "@" + version
		}
	}
	return id
}
