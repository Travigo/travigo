package stats

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"github.com/travigo/travigo/pkg/departuregraph"
	"github.com/travigo/travigo/pkg/realtime/realtimestore"
	"github.com/travigo/travigo/pkg/realtime/vehicletracker/identifiers"
	"github.com/travigo/travigo/pkg/redis_client"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type LiveCoverage struct {
	AsOf                time.Time         `json:"asOf"`
	Scheduled           int               `json:"scheduled"`
	Expected            int               `json:"expected"`
	Fresh               int               `json:"fresh"`
	Stale               int               `json:"stale"`
	Missing             int               `json:"missing"`
	GPS                 int               `json:"gps"`
	ProviderPredictions int               `json:"providerPredictions"`
	GPSPredictions      int               `json:"gpsPredictions"`
	TripDelay           int               `json:"tripDelay"`
	Runs                []LiveCoverageRun `json:"runs"`
}

type LiveCoverageRun struct {
	ID           string    `json:"id"`
	Service      string    `json:"service"`
	Operator     string    `json:"operator"`
	Dataset      string    `json:"dataset"`
	Region       string    `json:"region"`
	Departure    time.Time `json:"departure"`
	Expected     bool      `json:"expected"`
	GPS          bool      `json:"gps"`
	Prediction   string    `json:"prediction"`
	Status       string    `json:"status"`
	GTFSEvidence string    `json:"gtfsEvidence"`

	trip, route, direction, start, serviceDate string
	journeyID                                  string
}

type trackerSchedule struct {
	region string
	linked bool
	feeds  []datasets.DataSet
}

var trackerSchedules = sync.OnceValue(func() map[string]trackerSchedule {
	sources := datasets.LoadDataSources()
	var links []datasets.DataSet
	for _, source := range sources {
		for _, d := range source.Datasets {
			if d.SupportedObjects.RealtimeJourneys && !d.ExcludeFromAutomatedImport && d.LinkedDataset != "" {
				d.Identifier = source.Identifier + "-" + d.Identifier
				links = append(links, d)
			}
		}
	}
	result := map[string]trackerSchedule{}
	for _, source := range sources {
		for _, d := range source.Datasets {
			if !d.SupportedObjects.Journeys {
				continue
			}
			id := source.Identifier + "-" + d.Identifier
			schedule := trackerSchedule{region: source.Region}
			for _, feed := range links {
				if ok, _ := path.Match(feed.LinkedDataset, id); !ok {
					continue
				}
				schedule.linked = true
				if feed.Format == datasets.DataSetFormatGTFSRealtime {
					schedule.feeds = append(schedule.feeds, feed)
				}
			}
			result[id] = schedule
		}
	}
	return result
})

// LiveJourneyCoverage is separate from the retained daily totals. A scheduled
// run without a linked tracker feed does not lower the expected coverage rate.
func LiveJourneyCoverage(ctx context.Context, now time.Time, serviceID, operatorID string) (LiveCoverage, error) {
	report := LiveCoverage{AsOf: now.UTC(), Runs: []LiveCoverageRun{}}
	services, err := realtimeJourneyCoverageServices(ctx, serviceID, operatorID)
	if err != nil {
		return report, err
	}
	serviceByRef, refs := coverageServiceRefs(services)
	if len(refs) == 0 {
		return report, nil
	}
	schedules := trackerSchedules()
	versions, err := identifiers.PublishedVersions(ctx)
	if err != nil {
		return report, err
	}
	projection := bson.M{
		"_id": 0, "primaryidentifier": 1, "serviceref": 1, "operatorref": 1,
		"datasource.datasetid": 1, "datasource.originalformat": 1, "departuretimezone": 1,
		"direction": 1, "otheridentifiers.GTFS-RouteID": 1, "otheridentifiers.GTFS-TripID": 1, "otheridentifiers.GTFS-TripStartTime": 1,
		"availability": 1, "calls.start": 1, "calls.end": 1, "calls.arrival": 1, "calls.departure": 1,
	}
	// Include the preceding local service date for overnight journeys.
	dates := []time.Time{}
	for offset := -2; offset <= 1; offset++ {
		dates = append(dates, now.UTC().Truncate(24*time.Hour).AddDate(0, 0, offset))
	}
	query := bson.M{"serviceref": bson.M{"$in": refs}, "$and": bson.A{
		departuregraph.ServiceDateMongoFilter(dates),
		bson.M{"$or": bson.A{bson.M{"expiry": bson.M{"$exists": false}}, bson.M{"expiry": bson.M{"$gt": now}}}},
	}}
	cursor, err := database.GetCollection(database.JourneysCollectionName).Find(ctx, query, options.Find().SetProjection(projection))
	if err != nil {
		return report, err
	}
	defer cursor.Close(ctx)
	zones := map[string]*time.Location{"": time.UTC}
	ids := []string{}
	for cursor.Next(ctx) {
		var j ctdf.Journey
		if err := cursor.Decode(&j); err != nil {
			return report, err
		}
		if j.DataSource == nil || j.Availability == nil || j.PrimaryIdentifier == "" {
			continue
		}
		dataset := j.DataSource.DatasetID
		source := schedules[dataset]
		loc := zones[j.DepartureTimezone]
		if loc == nil {
			loc, err = time.LoadLocation(j.DepartureTimezone)
			if err != nil {
				return report, err
			}
			zones[j.DepartureTimezone] = loc
		}
		local := now.In(loc)
		for _, day := range []time.Time{local.AddDate(0, 0, -1), local} {
			if !j.Availability.MatchDate(day) {
				continue
			}
			var first, last time.Time
			for dep, arr := range ctdf.ScheduledLegTimesOnServiceDate(&j, day) {
				if first.IsZero() {
					first = dep
				}
				last = arr
			}
			if first.IsZero() || now.Before(first) || !now.Before(last) {
				continue
			}
			id := fmt.Sprintf(ctdf.RealtimeJourneyIDFormat, day.Format(ctdf.YearMonthDayFormat), j.PrimaryIdentifier)
			ids = append(ids, id)
			row := LiveCoverageRun{ID: id, journeyID: j.PrimaryIdentifier, Service: serviceByRef[j.ServiceRef], Operator: j.OperatorRef, Region: source.region, Dataset: dataset, Expected: source.linked, Departure: first}
			row.trip, row.route, row.direction = j.OtherIdentifiers["GTFS-TripID"], j.OtherIdentifiers["GTFS-RouteID"], j.Direction
			row.serviceDate = day.Format(ctdf.YearMonthDayFormat)
			row.start = j.OtherIdentifiers["GTFS-TripStartTime"]
			if dep := j.Calls[0].Departure; row.start == "" && !dep.IsZero() {
				row.start = fmt.Sprintf("%02d:%02d:%02d", 24*(dep.YearDay()-1)+dep.Hour(), dep.Minute(), dep.Second())
			}
			report.Runs = append(report.Runs, row)
		}
	}
	if err := cursor.Err(); err != nil {
		return report, err
	}
	runs, err := realtimestore.TrackerCoverage(ctx, ids)
	if err != nil {
		return report, err
	}
	for n := range report.Runs {
		row := &report.Runs[n]
		report.observe(row, runs[row.ID])
	}
	if err := report.checkMissingTrips(ctx, versions); err != nil {
		return report, err
	}
	slices.SortFunc(report.Runs, func(a, b LiveCoverageRun) int { return a.Departure.Compare(b.Departure) })
	return report, nil
}

func (r *LiveCoverage) observe(row *LiveCoverageRun, live *ctdf.RealtimeJourney) {
	r.Scheduled++
	if !row.Expected {
		row.Status = "unlinked"
		return
	}
	r.Expected++
	if live == nil {
		row.Status = "missing"
		r.Missing++
		return
	}
	fresh := func(at time.Time) bool { return !at.After(r.AsOf.Add(time.Minute)) && r.AsOf.Sub(at) <= 5*time.Minute }
	row.GPS = live.VehicleLocationObservedAt != nil && fresh(*live.VehicleLocationObservedAt) && live.VehicleLocation.Type == "Point"
	if row.GPS {
		r.GPS++
	}
	if fresh(live.ModificationDateTime) {
		for _, stop := range live.Stops {
			if stop == nil || stop.TimeType != ctdf.RealtimeJourneyStopTimeEstimatedFuture || (stop.DepartureTime.Before(r.AsOf) && stop.ArrivalTime.Before(r.AsOf)) {
				continue
			}
			switch live.Reliability {
			case ctdf.RealtimeJourneyReliabilityExternalProvided:
				row.Prediction = "provider"
				r.ProviderPredictions++
			case ctdf.RealtimeJourneyReliabilityTripDelay:
				row.Prediction = "tripDelay"
				r.TripDelay++
			case ctdf.RealtimeJourneyReliabilityLocationWithTrack, ctdf.RealtimeJourneyReliabilityLocationWithoutTrack:
				row.Prediction = "gps"
				r.GPSPredictions++
			}
			break
		}
	}
	if row.GPS || row.Prediction != "" {
		row.Status = "fresh"
		r.Fresh++
	} else {
		row.Status = "stale"
		r.Stale++
	}
}

// Inspect existing admission records only for gaps. Absence of a cached
// identity cannot distinguish an unpublished feed from an expired observation.
func (r *LiveCoverage) checkMissingTrips(ctx context.Context, versions map[string]string) error {
	for rows := range slices.Chunk(r.Runs, 32) {
		pipe := redis_client.Client.Pipeline()
		checks := map[int][]*redis.SliceCmd{}
		for n, row := range rows {
			if row.Status != "missing" && row.Status != "stale" {
				continue
			}
			for _, key := range row.mappingKeys(r.AsOf, versions) {
				checks[n] = append(checks[n], pipe.HMGet(ctx, key, "journey_id", "last_updated", "service_date"))
			}
		}
		if len(checks) == 0 {
			continue
		}
		if _, err := pipe.Exec(ctx); err != nil {
			return err
		}
		for n, commands := range checks {
			row := &rows[n]
			row.GTFSEvidence = "noRecentMapping"
			for _, cmd := range commands {
				fields := cmd.Val()
				if len(fields) != 3 || fields[0] == nil {
					continue
				}
				if date, _ := fields[2].(string); date != "" && date != row.serviceDate {
					continue
				}
				raw, _ := fields[1].(string)
				ns, err := strconv.ParseInt(raw, 10, 64)
				if err != nil || time.Unix(0, ns).After(r.AsOf.Add(time.Minute)) || r.AsOf.Sub(time.Unix(0, ns)) > 5*time.Minute {
					continue
				}
				if fields[0] == row.journeyID {
					row.GTFSEvidence = "matchedWithoutFreshData"
					break
				}
				if fields[0] == "N/A" {
					row.GTFSEvidence = "unmatched"
				} else {
					row.GTFSEvidence = "matchedOtherJourney"
				}
			}
		}
	}
	return nil
}

// Only gaps need the optional route, direction, clock and date variants.
func (row *LiveCoverageRun) mappingKeys(now time.Time, versions map[string]string) []string {
	if row.trip == "" {
		return nil
	}
	var keys []string
	for _, feed := range trackerSchedules()[row.Dataset].feeds {
		for _, undated := range []bool{false, true} {
			partition := row.serviceDate
			if undated {
				partition = now.UTC().Format(ctdf.YearMonthDayFormat)
			}
			base := identifiers.GTFSLocalID(feed.Identifier, feed.LinkedDataset, partition, row.trip)
			for _, clock := range slices.Compact([]string{"", row.start}) {
				key := base
				if clock != "" {
					key += "-" + clock
				}
				if ver := versions[feed.LinkedDataset]; ver != "" {
					key += "@" + ver
				}
				for _, route := range slices.Compact([]string{"", row.route}) {
					for _, direction := range slices.Compact([]string{"", row.direction}) {
						id := identifiers.GTFSMappingID(key, route, direction, undated)
						keys = append(keys, identifiers.MappingKey(id))
					}
				}
			}
		}
	}
	return keys
}
