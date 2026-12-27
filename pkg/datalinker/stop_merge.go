package datalinker

import (
	"context"
	"slices"
	"sort"
	"strings"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// Prefer usable, active records. Break quality ties by age then source key
// so Mongo's iteration order never selects a different station.
func stopQuality(s *ctdf.Stop) int {
	q := 0
	if s.Active {
		q += 16
	}
	if validTransferLocation(s.Location) {
		q += 8
	}
	if s.PrimaryName != "" {
		q += 4
	}
	if s.LocationType == "1" {
		q += 2
	}
	if len(s.TransportTypes) > 0 {
		q++
	}
	return q
}

func mergeStops(stops []*ctdf.Stop) *ctdf.Stop {
	sort.Slice(stops, func(i, j int) bool {
		a, b := stops[i], stops[j]
		if x, y := stopQuality(a), stopQuality(b); x != y {
			return x > y
		}
		if a.CreationDateTime.IsZero() != b.CreationDateTime.IsZero() {
			return !a.CreationDateTime.IsZero()
		}
		if !a.CreationDateTime.Equal(b.CreationDateTime) {
			return a.CreationDateTime.Before(b.CreationDateTime)
		}
		return a.PrimaryIdentifier < b.PrimaryIdentifier
	})
	out := *stops[0]
	// Only fill a missing stand when the other sources agree.
	if out.PlatformCode == "" {
		for _, s := range stops[1:] {
			code := strings.TrimSpace(s.PlatformCode)
			if code == "" {
				continue
			}
			if out.PlatformCode != "" && !strings.EqualFold(code, out.PlatformCode) {
				out.PlatformCode = ""
				break
			}
			out.PlatformCode = code
		}
	}
	for _, s := range stops[1:] {
		if out.PrimaryName == "" {
			out.PrimaryName = s.PrimaryName
		}
		if s.PrimaryName != out.PrimaryName {
			out.AlternativeNames = append(out.AlternativeNames, s.PrimaryName)
		}
		out.AlternativeNames = append(out.AlternativeNames, s.AlternativeNames...)
		if !validTransferLocation(out.Location) && validTransferLocation(s.Location) {
			out.Location = s.Location
		}
		if out.Timezone == "" {
			out.Timezone = s.Timezone
		}
		if out.Website == "" {
			out.Website = s.Website
		}
		if out.Descriptor == "" {
			out.Descriptor = s.Descriptor
		}
		if out.Bearing == "" {
			out.Bearing = s.Bearing
		}
		if out.WheelchairBoarding == "" {
			out.WheelchairBoarding = s.WheelchairBoarding
		}
		if s.ModificationDateTime.After(out.ModificationDateTime) {
			out.ModificationDateTime = s.ModificationDateTime
		}
		for _, mode := range s.TransportTypes {
			if !slices.Contains(out.TransportTypes, mode) {
				out.TransportTypes = append(out.TransportTypes, mode)
			}
		}
		for _, a := range s.Associations {
			if a != nil && !slices.ContainsFunc(out.Associations, func(v *ctdf.Association) bool { return v != nil && *a == *v }) {
				out.Associations = append(out.Associations, a)
			}
		}
		for _, e := range s.Entrances {
			if e != nil && !slices.ContainsFunc(out.Entrances, func(v *ctdf.StopEntrance) bool { return v != nil && e.PrimaryIdentifier == v.PrimaryIdentifier }) {
				out.Entrances = append(out.Entrances, e)
			}
		}
		mergeLinkedStopAccessibility(&out, s)
	}
	out.AlternativeNames = uniqueSortedStrings(out.AlternativeNames)
	return &out
}

// An inherited ID describes the original source set, even when it moves
// through a singleton or a larger merge. Never substitute its current host.
type stopIDHistory struct {
	ID      string
	Sources []string
}

type publishedStopIDs struct {
	PrimaryIdentifier string
	OtherIdentifiers  []string
	Sources           []string        `bson:"_linksources"`
	History           []stopIDHistory `bson:"_linkhistory"`
}

func (row publishedStopIDs) historicalIDs() []stopIDHistory {
	history := row.History
	if strings.HasPrefix(row.PrimaryIdentifier, "tmr-stop-") {
		// Legacy merged rows predate explicit source lists. Only current raw
		// primary keys can resolve a candidate from this fallback.
		if len(row.Sources) == 0 {
			for _, id := range row.OtherIdentifiers {
				if !strings.HasPrefix(id, "tmr-stop-") {
					row.Sources = append(row.Sources, id)
				}
			}
		}
		if len(history) == 0 {
			for _, id := range row.OtherIdentifiers {
				if id != row.PrimaryIdentifier && strings.HasPrefix(id, "tmr-stop-") {
					history = append(history, stopIDHistory{id, row.Sources})
				}
			}
		}
		history = append(history, stopIDHistory{row.PrimaryIdentifier, row.Sources})
	}
	return history
}

// A historical ID is safe only when all surviving sources have one owner.
func (h stopIDHistory) destination(owners map[string]string) string {
	target := ""
	for _, id := range h.Sources {
		dest := owners[id]
		if dest == "" {
			continue
		}
		if target != "" && dest != target {
			return ""
		}
		target = dest
	}
	return target
}

func restoreStopIDs(ctx context.Context, raw, stage *mongo.Collection, owners map[string]string) error {
	live := raw.Database().Collection("stops")
	// Both primary and alias lookups use existing indexes, including
	// singletons with inherited IDs.
	prefix := bson.M{"$regex": "^tmr-stop-"}
	filter := bson.M{"$or": bson.A{bson.M{"primaryidentifier": prefix}, bson.M{"otheridentifiers": prefix}}}
	cur, err := live.Find(ctx, filter, options.Find().SetProjection(bson.M{"primaryidentifier": 1, "otheridentifiers": 1, "_linksources": 1, "_linkhistory": 1}))
	if err != nil {
		return err
	}
	defer cur.Close(ctx)
	writes := database.NewCollectionBatch(ctx, stage, 1000, 8<<20)
	var batch []stopIDHistory
	var unresolved []string
	flush := func() error {
		// Singleton ownership is only needed for the current batch.
		for ids := range slices.Chunk(unresolved, 1000) {
			values, err := raw.Distinct(ctx, "primaryidentifier", bson.M{"primaryidentifier": bson.M{"$in": ids}})
			if err != nil {
				return err
			}
			for _, v := range values {
				if id, ok := v.(string); ok {
					owners[id] = id
				}
			}
		}
		for _, h := range batch {
			target := h.destination(owners)
			if target == "" || h.ID == target {
				continue
			}
			update := bson.M{"$addToSet": bson.M{"otheridentifiers": h.ID, "_linkhistory": h}}
			model := mongo.NewUpdateOneModel().SetFilter(bson.M{"primaryidentifier": target}).SetUpdate(update)
			size := len(target) + 2*len(h.ID) + 128
			for _, id := range h.Sources {
				size += len(id) + 16
			}
			if err := writes.Add(model, size); err != nil {
				return err
			}
		}
		for _, id := range unresolved {
			delete(owners, id)
		}
		batch = nil
		unresolved = nil
		return nil
	}
	for cur.Next(ctx) {
		var row publishedStopIDs
		if err := cur.Decode(&row); err != nil {
			return err
		}
		for _, h := range row.historicalIDs() {
			for _, id := range h.Sources {
				if owners[id] == "" {
					unresolved = append(unresolved, id)
				}
			}
			batch = append(batch, h)
			if len(batch) >= 500 || len(unresolved) >= 1000 {
				if err := flush(); err != nil {
					return err
				}
			}
		}
	}
	if err := cur.Err(); err != nil {
		return err
	}
	if err := flush(); err != nil {
		return err
	}
	return writes.Flush()
}

// GetAllStopIDs includes both aliases and platforms. Disjoint published
// stops must not route departures through the same boarding reference.
func resolveBoardingAliases(ctx context.Context, stage *mongo.Collection, owners map[string]string) error {
	refs := bson.M{"$setUnion": bson.A{bson.A{"$primaryidentifier"}, bson.M{"$ifNull": bson.A{"$otheridentifiers", bson.A{}}}, bson.M{"$ifNull": bson.A{"$platforms.primaryidentifier", bson.A{}}}}}
	cur, err := stage.Aggregate(ctx, mongo.Pipeline{
		{{Key: "$match", Value: bson.M{"primaryidentifier": bson.M{"$not": bson.M{"$regex": "^travigo-internalmerge-"}}}}},
		{{Key: "$project", Value: bson.M{"primaryidentifier": 1, "ref": refs}}},
		{{Key: "$unwind", Value: "$ref"}},
		{{Key: "$group", Value: bson.M{"_id": "$ref", "count": bson.M{"$sum": 1}, "stops": bson.M{"$push": "$primaryidentifier"}}}},
		{{Key: "$match", Value: bson.M{"count": bson.M{"$gt": 1}}}},
	}, options.Aggregate().SetAllowDiskUse(true))
	if err != nil {
		return err
	}
	defer cur.Close(ctx)
	writes := database.NewCollectionBatch(ctx, stage, 1000, 8<<20)
	for cur.Next(ctx) {
		var row struct {
			Ref   string `bson:"_id"`
			Stops []string
		}
		if err := cur.Decode(&row); err != nil {
			return err
		}
		for _, id := range row.Stops {
			if id == row.Ref || id == owners[row.Ref] {
				continue
			}
			model := mongo.NewUpdateOneModel().SetFilter(bson.M{"primaryidentifier": id}).SetUpdate(bson.M{"$pull": bson.M{"otheridentifiers": row.Ref, "platforms": bson.M{"primaryidentifier": row.Ref}}})
			if err := writes.Add(model, len(id)+2*len(row.Ref)+128); err != nil {
				return err
			}
		}
	}
	if err := cur.Err(); err != nil {
		return err
	}
	return writes.Flush()
}
