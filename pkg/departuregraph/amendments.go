package departuregraph

import (
	"context"
	"reflect"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/realtime/nationalrail/railutils"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// All IDs belong to one static routing generation. A search pins one immutable
// set for both reverse reachability and forward expansion.
type planAmendments struct {
	superseded map[dayKey]map[string]bool
	routes     map[journeyDayKey]amendedRoute
	departures map[bucketKey][]departureEntry
	origins    map[uint32][][]uint32
}

type amendedRoute struct {
	ref       string
	templates []pathTemplateRecord
	times     []pathTimeRecord
}

func (g *Graph) pollAmendments(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		now := time.Now()
		dates := rollingDates(now, g.config.DaysBehind, g.config.DaysAhead)
		read, cancel := context.WithTimeout(ctx, 20*time.Second)
		rows, err := loadAmendments(read, now, dates)
		cancel()
		if err != nil {
			if ctx.Err() == nil {
				log.Warn().Err(err).Msg("Failed to refresh Darwin planner amendments")
			}
		} else {
			d := g.current.Load()
			d.mu.RLock()
			if d.StaticRoutingReady {
				d.publishAmendments(d.indexAmendments(rows, dates))
			}
			d.mu.RUnlock()
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Only reachability changes invalidate cached corridors. A running search
// can finish using its previous snapshot without retaining it in the cache.
func (d *graphData) publishAmendments(next *planAmendments) {
	prev := d.amendments.Load()
	if prev == nil && next == nil {
		return
	}
	changed := prev == nil || next == nil || !reflect.DeepEqual(prev.origins, next.origins)
	d.corridorMu.Lock()
	defer d.corridorMu.Unlock()
	if changed {
		d.corridors = nil
	}
	d.amendments.Store(next)
}

func loadAmendments(ctx context.Context, now time.Time, dates []time.Time) ([]ctdf.Journey, error) {
	filter := journeyServiceDateFilter(dates)
	filter["datasource.datasetid"] = bson.M{"$in": bson.A{railutils.DarwinAmendmentDataset, railutils.VSTPDataset}}
	filter["replacesjourneyrefs.0"] = bson.M{"$exists": true}
	filter["expiry"] = bson.M{"$gt": now}
	opts := options.Find().SetProjection(bson.M{
		"datasource.datasetid": 1, "primaryidentifier": 1, "availability": 1, "amendmentstoprefs": 1, "replacesjourneyrefs": 1,
		"calls.stopref": 1, "calls.start": 1, "calls.end": 1, "calls.arrival": 1, "calls.departure": 1, "calls.activity": 1,
	})
	cursor, err := database.GetCollection(database.JourneysCollectionName).Find(ctx, filter, opts)
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	var rows []ctdf.Journey
	err = cursor.All(ctx, &rows)
	return rows, err
}

// Look up the original run via its old boarding stops. The full journey ID
// index is deliberately released after a graph build.
func (d *graphData) amendmentParent(day dayKey, j *ctdf.Journey) (journeyID, bool) {
	for _, ref := range j.AmendmentStopRefs {
		b := d.DepartureBuckets[bucketKey{Day: day, StopRef: d.StopIDs[ref]}]
		for _, entry := range d.FlatDepartures[b.DepartureStart : b.DepartureStart+b.DepartureCount] {
			if d.stringView(d.Journeys[entry.journey()].PrimaryID) == j.ReplacesJourneyRefs[0] {
				return entry.journey(), true
			}
		}
	}
	return 0, false
}

func (d *graphData) indexAmendments(rows []ctdf.Journey, dates []time.Time) *planAmendments {
	a := &planAmendments{
		superseded: map[dayKey]map[string]bool{},
		routes:     map[journeyDayKey]amendedRoute{},
		departures: map[bucketKey][]departureEntry{},
		origins:    map[uint32][][]uint32{},
	}
	// Apply VSTP replacements first, independent of cursor order. Suppress
	// both the original train and its Darwin amendment on matching days only.
	for i := range rows {
		j := &rows[i]
		if j.DataSource == nil || j.DataSource.DatasetID != railutils.VSTPDataset || j.Availability == nil {
			continue
		}
		for _, date := range dates {
			day := makeDayKey(date)
			if !d.CompleteDays[day] || !j.Availability.MatchDate(date) {
				continue
			}
			if a.superseded[day] == nil {
				a.superseded[day] = map[string]bool{}
			}
			for _, ref := range j.ReplacesJourneyRefs {
				a.superseded[day][ref] = true
			}
		}
	}
	for i := range rows {
		j := &rows[i]
		if j.DataSource != nil && j.DataSource.DatasetID == railutils.VSTPDataset {
			continue
		}
		if len(j.ReplacesJourneyRefs) != 1 || j.Availability == nil || j.ValidatePath() != nil {
			continue
		}
		for _, date := range dates {
			day := makeDayKey(date)
			if !d.CompleteDays[day] || !j.Availability.MatchDate(date) {
				continue
			}
			if a.superseded[day][j.ReplacesJourneyRefs[0]] {
				continue
			}
			id, ok := d.amendmentParent(day, j)
			if !ok {
				continue
			}
			a.add(d, journeyDayKey{Day: day, Journey: id}, j)
		}
	}
	if len(a.routes) == 0 && len(a.superseded) == 0 {
		return nil
	}
	return a
}

func (a *planAmendments) add(d *graphData, key journeyDayKey, j *ctdf.Journey) {
	route := amendedRoute{ref: j.PrimaryIdentifier}
	var entries []departureEntry
	var stops []uint32
	var previous int32
	for from, to := range j.LegCalls() {
		origin, ok := d.stopIndex(from.StopRef)
		dest, found := d.stopIndex(to.StopRef)
		if !ok || !found || from.Departure.IsZero() || to.Arrival.IsZero() {
			return
		}
		if len(stops) == 0 {
			stops = append(stops, origin)
		}
		stops = append(stops, dest)
		times := orderedPathTimes(serviceSeconds(from.Departure), serviceSeconds(to.Arrival), previous, len(entries) > 0)
		previous = times.DestinationArrival
		entry, ok := packDepartureEntry(key.Journey, uint32(len(entries)), times.OriginDeparture)
		if !ok {
			return
		}
		entries = append(entries, entry)
		route.templates = append(route.templates, pathTemplateRecord{
			OriginStopRef: d.StopIDs[from.StopRef], DestinationStopRef: d.StopIDs[to.StopRef],
			OriginActivity: packActivities(from.Activity), DestinationActivity: packActivities(to.Activity),
		})
		route.times = append(route.times, times)
	}
	if len(entries) == 0 {
		return
	}
	a.routes[key] = route
	for i, entry := range entries {
		tmpl := route.templates[i]
		if canBoardAt(tmpl.OriginActivity) {
			bucket := bucketKey{Day: key.Day, StopRef: tmpl.OriginStopRef}
			a.departures[bucket] = append(a.departures[bucket], entry)
		}
		a.origins[stops[i+1]] = append(a.origins[stops[i+1]], stops[:i+1])
	}
}

func (q *planQueue) route(key journeyDayKey) amendedRoute {
	if route, ok := q.amendments.routes[key]; ok {
		return route
	}
	d := q.data
	r := d.Journeys[key.Journey]
	return amendedRoute{templates: d.PathTemplates[r.TemplateStart : r.TemplateStart+r.PathCount], times: d.PathTimes[r.PathStart : r.PathStart+r.PathCount]}
}
