package datalinker

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"slices"
	"strings"

	"github.com/travigo/travigo/pkg/ctdf"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type duplicateRow struct {
	A, B, NameA, NameB, DatasetA, DatasetB string
	DirectionA, DirectionB                 string `json:",omitempty"`
	PlatformA, PlatformB                   string `json:",omitempty"`
	DistanceMetres                         *float64
	Confidence, Reason                     string
}

func comparison(a, b *matchStop, d float64, level, reason string) duplicateRow {
	a.prepare()
	b.prepare()
	r := duplicateRow{
		A: a.PrimaryIdentifier, B: b.PrimaryIdentifier,
		NameA: a.PrimaryName, NameB: b.PrimaryName,
		DatasetA: a.dataset(), DatasetB: b.dataset(),
		DirectionA: a.direction, DirectionB: b.direction,
		PlatformA: a.PlatformCode, PlatformB: b.PlatformCode,
		Confidence: level, Reason: reason,
	}
	if d >= 0 {
		v := math.Round(d*10) / 10
		r.DistanceMetres = &v
	}
	return r
}

func reportStopDuplicates(ctx context.Context, raw *mongo.Collection, w io.Writer) error {
	linker := NewLinker[*ctdf.Stop]("stop", stopLinkPipeline())
	_, err := linker.linkGroups(ctx, raw, json.NewEncoder(w))
	return err
}

// Exact components are indivisible. Never infer a link across a chain:
// every member of one component must independently match every member of
// the others, with no competing boarding points from the same dataset.
type stopPlan struct {
	exact    *identifierGroups
	members  map[string][]string
	proposed *identifierGroups
	edges    map[string]int64
	replay   bool
	report   *json.Encoder
}

func (p *stopPlan) emit(row duplicateRow) error {
	if p.report == nil {
		return nil
	}
	return p.report.Encode(row)
}

func (p *stopPlan) component(id string) string {
	if ids := p.members[id]; len(ids) > 0 {
		return ids[0]
	}
	return id
}

func (p *stopPlan) consider(a, b *matchStop) error {
	// A rejected identifier component cannot re-enter through proximity.
	if members, ok := p.members[a.PrimaryIdentifier]; ok && members == nil {
		return nil
	}
	if members, ok := p.members[b.PrimaryIdentifier]; ok && members == nil {
		return nil
	}
	if a.dataset() == b.dataset() || p.component(a.PrimaryIdentifier) == p.component(b.PrimaryIdentifier) {
		return nil
	}
	d := stopDistance(&a.Stop, &b.Stop)
	if d < 0 || d > min(matchRadius(&a.Stop), matchRadius(&b.Stop)) {
		return nil
	}
	a.prepare()
	b.prepare()
	if !relatedNames(a.name, b.name) {
		return nil
	}
	level, reason := classifyStops(a, b, d)
	x, y := p.component(a.PrimaryIdentifier), p.component(b.PrimaryIdentifier)
	if p.replay {
		if level != "high" {
			return nil
		}
		i, ok := p.exact.owner[x]
		j, other := p.exact.owner[y]
		if !ok || !other || i != j {
			level, reason = "medium", "ambiguous or incomplete group"
		}
	} else if level == "high" {
		p.proposed.add([]string{x, y})
		if p.edges == nil {
			p.edges = make(map[string]int64)
		}
		// Count each edge once. Both ends are in the same final component.
		p.edges[x]++
		return nil
	}
	if p.report == nil {
		return nil
	}
	return p.emit(comparison(a, b, d, level, reason))
}

func (p *stopPlan) finish() {
	for _, group := range p.proposed.groups {
		if len(group) == 0 {
			continue
		}
		var required, total, count int64
		for _, id := range group {
			size := int64(max(1, len(p.members[id])))
			required += total * size
			total += size
			count += p.edges[id]
		}
		if count == required {
			p.exact.add(group)
		}
	}
}

// Markers linked by an explicit shared token form one curated set. A
// neighbouring record reached via a feed's aliases is not part of that set.
func (p *stopPlan) exactGroup(group []string, records map[string]*ctdf.Stop) error {
	var ids []string
	curated := newIdentifierGroups()
	for _, id := range group {
		r := records[id]
		if r == nil {
			continue
		}
		if !strings.HasPrefix(id, "travigo-internalmerge-") {
			ids = append(ids, id)
		} else if r.DataSource != nil && r.DataSource.DatasetID == "travigo-insert-record" {
			curated.add(append([]string{id}, r.OtherIdentifiers...))
		}
	}
	if len(ids) == 0 {
		return nil
	}
	slices.Sort(ids)
	sameMarker := func(a, b string) bool {
		i, ok := curated.owner[a]
		j, found := curated.owner[b]
		return ok && found && i == j
	}
	var conflict string
	for i, id := range ids {
		for _, other := range ids[:i] {
			if sameMarker(id, other) {
				continue
			}
			a, b := records[id], records[other]
			if stopDistance(a, b) > 1000 {
				conflict = "identifier spans over 1 km"
			}
			if isRoadStop(a) || isRoadStop(b) {
				if why := stopConflict(a, b, stopDirection(a), stopDirection(b)); why != "" {
					conflict = why
				}
			}
			if conflict != "" {
				break
			}
		}
		if conflict != "" {
			break
		}
	}
	if conflict == "" {
		p.exact.add(group)
		for _, id := range ids {
			p.members[id] = ids
		}
	} else {
		// Keep only the explicitly named links. Block the whole disputed
		// component from re-entering the merge through proximity.
		for _, id := range ids {
			p.members[id] = nil
		}
		for _, set := range curated.groups {
			if len(set) > 0 {
				p.exact.add(set)
			}
		}
	}
	if p.report == nil {
		return nil
	}
	for i, id := range ids[1:] {
		first := ids[0]
		level, reason := "confirmed", "shared identifier"
		if conflict != "" {
			level, reason = "conflicting", conflict
		}
		for _, prior := range ids[:i+1] {
			if sameMarker(prior, id) {
				first, level, reason = prior, "confirmed", "explicit merge"
				break
			}
		}
		a, b := records[first], records[id]
		if err := p.emit(comparison(&matchStop{Stop: *a}, &matchStop{Stop: *b}, stopDistance(a, b), level, reason)); err != nil {
			return err
		}
	}
	return nil
}

func planStops(ctx context.Context, raw *mongo.Collection, groups [][]string, report *json.Encoder) ([][]string, error) {
	p := stopPlan{exact: newIdentifierGroups(), members: map[string][]string{}, proposed: newIdentifierGroups(), report: report}
	for len(groups) > 0 {
		n := linkerBatchLength(groups, 1000)
		records, err := loadLinkerPrimaryRecords[*ctdf.Stop](ctx, raw, groups[:n])
		if err != nil {
			return nil, err
		}
		for _, group := range groups[:n] {
			if err := p.exactGroup(group, records); err != nil {
				return nil, err
			}
		}
		groups = groups[n:]
	}
	if err := p.scan(ctx, raw); err != nil {
		return nil, err
	}
	p.finish()
	// Reports re-read candidates after resolving ambiguity instead of retaining
	// one row per pair. Normal publication only needs the first scan.
	if report != nil && len(p.edges) > 0 {
		p.replay = true
		if err := p.scan(ctx, raw); err != nil {
			return nil, err
		}
	}
	return p.exact.finish(), nil
}

// Project before sorting. Mongo can spill the sort, and Go retains just
// two adjacent latitude bands plus the proposed high-confidence edges.
// Earth-centred X/Y buckets also work across the antimeridian.
func (p *stopPlan) scan(ctx context.Context, raw *mongo.Collection) error {
	fields := bson.M{"_id": 0}
	for _, k := range strings.Fields("primaryidentifier primaryname otheridentifiers datasource.datasetid location locationtype descriptor platformcode bearing associations transporttypes timezone linkservices linkparentname") {
		fields[k] = 1
	}
	fields["latitude"] = bson.M{"$arrayElemAt": bson.A{"$location.coordinates", 1}}
	cur, err := raw.Aggregate(ctx, mongo.Pipeline{
		{{Key: "$match", Value: bson.M{"active": true, "location.coordinates.1": bson.M{"$exists": true}, "datasource.datasetid": bson.M{"$gt": ""}}}},
		{{Key: "$project", Value: fields}},
		{{Key: "$sort", Value: bson.D{{Key: "latitude", Value: 1}, {Key: "primaryidentifier", Value: 1}}}},
	}, options.Aggregate().SetAllowDiskUse(true))
	if err != nil {
		return err
	}
	defer cur.Close(ctx)
	type cell [2]int
	type band map[cell][]*matchStop
	current, previous := band{}, band{}
	row := 0
	const scale = metresPerDegree / 250.0
	for cur.Next(ctx) {
		var s matchStop
		if err := cur.Decode(&s); err != nil {
			return err
		}
		if !validTransferLocation(s.Location) || s.PrimaryName == "" || s.PrimaryIdentifier == "" || s.dataset() == "" {
			continue
		}
		lon, lat := s.Location.Coordinates[0], s.Location.Coordinates[1]
		next := int(math.Floor(lat * scale))
		if next != row {
			previous = current
			if next > row+1 {
				previous = nil
			}
			current = band{}
			row = next
		}
		radius := scale * 180 / math.Pi * math.Cos(lat*math.Pi/180)
		x, y := int(math.Floor(radius*math.Cos(lon*math.Pi/180))), int(math.Floor(radius*math.Sin(lon*math.Pi/180)))
		for dx := -1; dx <= 1; dx++ {
			for dy := -1; dy <= 1; dy++ {
				for _, bucket := range []band{current, previous} {
					for _, other := range bucket[cell{x + dx, y + dy}] {
						if err := p.consider(other, &s); err != nil {
							return err
						}
					}
				}
			}
		}
		current[cell{x, y}] = append(current[cell{x, y}], &s)
	}
	return cur.Err()
}
