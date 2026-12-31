// Package journeyblocks resolves scheduled vehicle workings within one import.
package journeyblocks

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

type key struct{ operator, block string }
type trip struct {
	id             string
	start, end     ctdf.ServiceTime
	calendar       *ctdf.Availability
	previous, next string
	seen           bool
}

// Index retains only timing and calendar data while the importer flushes calls
// and geometry. A TransXChange bundle shares one index across all its files.
type Index struct {
	mu             sync.Mutex
	blocks         map[key][]trip
	rejectedBlocks map[string]bool
	calendars      map[string]*ctdf.Availability
}

// Reject prevents linking across a skipped trip or an approximate frequency.
// An unknown operator invalidates this block number throughout the import.
func (idx *Index) Reject(operator, block string) {
	if strings.TrimSpace(block) == "" {
		return
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if operator == "" {
		if idx.rejectedBlocks == nil {
			idx.rejectedBlocks = make(map[string]bool)
		}
		idx.rejectedBlocks[block] = true
		return
	}
	if idx.blocks == nil {
		idx.blocks = make(map[key][]trip)
	}
	idx.blocks[key{operator, block}] = nil
}

func (idx *Index) Add(j *ctdf.Journey) {
	k := key{j.OperatorRef, j.OtherIdentifiers["BlockNumber"]}
	if strings.TrimSpace(k.block) == "" {
		return
	}
	if j.PrimaryIdentifier == "" || len(j.Calls) < 2 || j.Availability == nil || len(j.Availability.Match) == 0 {
		idx.Reject(k.operator, k.block)
		return
	}
	start, end := j.Calls[0].Departure, j.Calls[len(j.Calls)-1].Arrival
	if start.IsZero() || !end.After(start) {
		idx.Reject(k.operator, k.block)
		return
	}
	encoded, err := bson.Marshal(j.Availability)
	if err != nil {
		idx.Reject(k.operator, k.block)
		return
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.blocks == nil {
		idx.blocks = make(map[key][]trip)
	}
	if items, ok := idx.blocks[k]; idx.rejectedBlocks[k.block] || (ok && items == nil) {
		return
	}
	if idx.calendars == nil {
		idx.calendars = make(map[string]*ctdf.Availability)
	}
	calendar := idx.calendars[string(encoded)]
	if calendar == nil {
		calendar = j.Availability
		idx.calendars[string(encoded)] = calendar
	}
	idx.blocks[k] = append(idx.blocks[k], trip{id: j.PrimaryIdentifier, start: start, end: end, calendar: calendar})
}

// Between date boundaries every CTDF rule is either constant or weekly.
// Checking one week starting at each boundary covers open-ended calendars,
// one-off exceptions and periods shorter than a week without a lookahead limit.
func boundaries(a *ctdf.Availability, days map[time.Time]bool) bool {
	for _, rules := range [][]ctdf.AvailabilityRule{a.Match, a.MatchSecondary, a.Condition, a.Exclude} {
		for _, rule := range rules {
			var from, to string
			switch rule.Type {
			case ctdf.AvailabilityMatchAll, "":
				continue
			case ctdf.AvailabilityDayOfWeek:
				if !validWeekday(rule.Value) {
					return false
				}
				continue
			case ctdf.AvailabilityDate:
				if rule.Value == "" {
					return false
				}
				from, to = rule.Value, rule.Value
			case ctdf.AvailabilityDateRange:
				var ok bool
				from, to, ok = strings.Cut(rule.Value, ":")
				if !ok || (from != "" && to != "" && from > to) {
					return false
				}
			default:
				return false
			}
			if from != "" {
				date, err := time.Parse(ctdf.YearMonthDayFormat, from)
				if err != nil {
					return false
				}
				days[date] = true
			}
			if to != "" {
				date, err := time.Parse(ctdf.YearMonthDayFormat, to)
				if err != nil {
					return false
				}
				days[date.AddDate(0, 0, 1)] = true
			}
		}
	}
	return true
}

func validWeekday(name string) bool {
	for day := time.Sunday; day <= time.Saturday; day++ {
		if day.String() == name {
			return true
		}
	}
	return false
}

func (t *trip) observe(previous, next string) {
	if !t.seen {
		t.previous, t.next, t.seen = previous, next, true
		return
	}
	if t.previous != previous {
		t.previous = ""
	}
	if t.next != next {
		t.next = ""
	}
}

func resolve(items []trip, runs map[*ctdf.Availability]bool) bool {
	dates := map[time.Time]bool{time.Time{}: true}
	active := make(map[*ctdf.Availability]bool)
	for _, t := range items {
		if _, exists := active[t.calendar]; exists {
			continue
		}
		if !boundaries(t.calendar, dates) {
			return false
		}
		active[t.calendar] = false
	}
	sort.Slice(items, func(i, j int) bool { return items[i].start.Before(items[j].start) })
	// One shared calendar means all trips run together. Evaluate it once
	// per import, even if the same exception list occurs in thousands of blocks.
	if len(active) == 1 {
		calendar := items[0].calendar
		valid, known := runs[calendar]
		if !known {
			for boundary := range dates {
				for day := 0; day < 7; day++ {
					if calendar.MatchDate(boundary.AddDate(0, 0, day)) {
						valid = true
						break
					}
				}
				if valid {
					break
				}
			}
			runs[calendar] = valid
		}
		if !valid {
			return false
		}
		for i := 1; i < len(items); i++ {
			if items[i-1].end.After(items[i].start) {
				return false
			}
			items[i-1].next, items[i].previous = items[i].id, items[i-1].id
		}
		return true
	}
	for boundary := range dates {
		for day := 0; day < 7; day++ {
			date := boundary.AddDate(0, 0, day)
			for c := range active {
				active[c] = c.MatchDate(date)
			}
			var last *trip
			prev := ""
			for i := range items {
				t := &items[i]
				if !active[t.calendar] {
					continue
				}
				if last != nil {
					// Concurrent journeys suggest a reused block number or ambiguous working.
					if last.end.After(t.start) {
						return false
					}
					last.observe(prev, t.id)
					prev = last.id
				}
				last = t
			}
			if last != nil {
				last.observe(prev, "")
			}
		}
	}
	return true
}

type Links struct{ Previous, Next string }

// Links emits a pair only if both sides have the same neighbour on every run.
func (idx *Index) Links() map[string]Links {
	result := make(map[string]Links)
	runs := make(map[*ctdf.Availability]bool)
	duplicates := make(map[string]bool)
	for _, items := range idx.blocks {
		for _, t := range items {
			_, exists := duplicates[t.id]
			duplicates[t.id] = exists
		}
	}
	for k, items := range idx.blocks {
		if idx.rejectedBlocks[k.block] || len(items) < 2 || !resolve(items, runs) {
			continue
		}
		byID := make(map[string]string, len(items))
		for _, t := range items {
			byID[t.id] = t.previous
		}
		for _, t := range items {
			if t.next == "" || duplicates[t.id] || duplicates[t.next] || byID[t.next] != t.id {
				continue
			}
			a, b := result[t.id], result[t.next]
			a.Next, b.Previous = t.next, t.id
			result[t.id], result[t.next] = a, b
		}
	}
	return result
}

// Store patches raw journeys only after the whole import
// succeeds. Never upsert a missing journey or write through a newer generation.
func (idx *Index) Store(source *ctdf.DataSourceReference) error {
	// TransXChange can reuse unchanged documents when a retry shares a
	// generation timestamp. Clear both directions even for blocks which are
	// now rejected or missing. GTFS always replaces the whole journey.
	if source.OriginalFormat == "transxchange" {
		filter := bson.M{
			"datasource.datasetid":      source.DatasetID,
			"datasource.timestamp":      source.Timestamp,
			"datasource.originalformat": source.OriginalFormat,
			"$or": bson.A{
				bson.M{"previousjourneyref": bson.M{"$exists": true}},
				bson.M{"nextjourneyref": bson.M{"$exists": true}},
			},
		}
		clear := bson.M{"$unset": bson.M{"previousjourneyref": "", "nextjourneyref": ""}}
		if _, err := database.GetCollection(database.JourneysRawCollectionName).UpdateMany(source.GetImportContext(), filter, clear); err != nil {
			return fmt.Errorf("clear previous vehicle block links: %w", err)
		}
	}
	var writes []mongo.WriteModel
	flush := func() error {
		if len(writes) == 0 {
			return nil
		}
		result, err := database.GetCollection(database.JourneysRawCollectionName).BulkWrite(source.GetImportContext(), writes)
		if err != nil {
			return fmt.Errorf("store vehicle block links: %w", err)
		}
		if result.MatchedCount != int64(len(writes)) {
			return fmt.Errorf("vehicle block import changed during linking: matched %d of %d journeys", result.MatchedCount, len(writes))
		}
		writes = writes[:0]
		return nil
	}
	for id, links := range idx.Links() {
		set := bson.M{}
		if links.Previous != "" {
			set["previousjourneyref"] = links.Previous
		}
		if links.Next != "" {
			set["nextjourneyref"] = links.Next
		}
		filter := bson.M{"primaryidentifier": id, "datasource.datasetid": source.DatasetID, "datasource.timestamp": source.Timestamp, "datasource.originalformat": source.OriginalFormat}
		writes = append(writes, mongo.NewUpdateOneModel().SetFilter(filter).SetUpdate(bson.M{"$set": set}))
		if len(writes) >= 1000 {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	return flush()
}
