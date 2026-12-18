package vehicletracker

import (
	"math"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/realtime/telemetry"
)

type journeyPositionMatch struct {
	PathIndex       int
	LegProgress     float64
	JourneyProgress float64
	DistanceMetres  float64
	UsedGlobalTrack bool
	HasTrackMatch   bool
}

// matchJourneyProgress returns the closest shaped match and whole-journey
// progress without projecting scheduled stops onto the global track. It is for
// callers that score candidates from distance and progress but do not need the
// corresponding leg and leg progress.
func matchJourneyProgress(journey *ctdf.Journey, vehicle ctdf.Location) (journeyPositionMatch, bool) {
	start := time.Now()
	defer func() { telemetry.Observe(telemetry.Geometry, time.Since(start)) }()
	return matchJourneyTrack(journey, vehicle, false)
}

func matchJourneyTrack(journey *ctdf.Journey, vehicle ctdf.Location, mapGlobalProgressToPath bool) (journeyPositionMatch, bool) {
	if journey == nil || vehicle.Type != "Point" || len(vehicle.Coordinates) < 2 {
		return journeyPositionMatch{}, false
	}

	var best journeyPositionMatch
	found := false
	pathIndex := -1
	for origin := range journey.LegCalls() {
		pathIndex++
		path := origin.Outgoing
		if path == nil || len(path.Track) < 2 {
			continue
		}
		limit := math.Inf(1)
		if found {
			limit = best.DistanceMetres
		}
		distance, progress, ok := closestTrackPositionBelow(vehicle, path.Track, limit)
		if !ok || (found && distance >= best.DistanceMetres) {
			continue
		}
		best = journeyPositionMatch{PathIndex: pathIndex, LegProgress: progress, DistanceMetres: distance, HasTrackMatch: true}
		found = true
	}
	legCount := pathIndex + 1
	if found {
		best.JourneyProgress = (float64(best.PathIndex) + best.LegProgress) / float64(legCount)
		return best, true
	}

	if len(journey.Track) < 2 || legCount == 0 {
		return journeyPositionMatch{}, false
	}
	distance, globalProgress, ok := closestTrackPosition(vehicle, journey.Track)
	if !ok {
		return journeyPositionMatch{}, false
	}
	match := journeyPositionMatch{PathIndex: -1, JourneyProgress: globalProgress, DistanceMetres: distance, UsedGlobalTrack: true, HasTrackMatch: true}
	if mapGlobalProgressToPath {
		match.PathIndex, match.LegProgress = pathForGlobalProgress(journey, globalProgress)
	}
	return match, true
}

// matchJourneyPositionWithStopFallback keeps identified journeys trackable when
// their source feed has no shape geometry. Candidate discovery deliberately uses
// matchJourneyProgress only: nearest stops are too weak a signal to identify an
// otherwise unknown trip.
func matchJourneyPositionWithStopFallback(journey *ctdf.Journey, vehicle ctdf.Location) (journeyPositionMatch, bool) {
	start := time.Now()
	defer func() { telemetry.Observe(telemetry.Geometry, time.Since(start)) }()
	if match, ok := matchJourneyTrack(journey, vehicle, true); ok {
		return match, true
	}
	if journey == nil || vehicle.Type != "Point" || len(vehicle.Coordinates) < 2 {
		return journeyPositionMatch{}, false
	}

	closestPathIndex := -1
	closestDistance := math.Inf(1)
	legCount := 0
	for _, destination := range journey.LegCalls() {
		index := legCount
		legCount++
		if destination.Stop == nil || destination.Stop.Location == nil {
			continue
		}
		distance := vehicle.Distance(destination.Stop.Location)
		if distance < closestDistance {
			closestPathIndex = index
			closestDistance = distance
		}
	}
	if closestPathIndex < 0 {
		return journeyPositionMatch{}, false
	}

	progress := 0.5
	if closestPathIndex > 0 {
		_, previous := journey.LegEndpoints(closestPathIndex - 1)
		_, current := journey.LegEndpoints(closestPathIndex)
		if previous != nil && previous.Stop != nil && previous.Stop.Location != nil && current != nil && current.Stop != nil && current.Stop.Location != nil {
			previousDistance := vehicle.Distance(previous.Stop.Location)
			currentDistance := vehicle.Distance(current.Stop.Location)
			if total := previousDistance + currentDistance; total > 0 {
				progress = previousDistance / total
			}
		}
	}
	return journeyPositionMatch{PathIndex: closestPathIndex, LegProgress: progress, JourneyProgress: (float64(closestPathIndex) + progress) / float64(legCount), DistanceMetres: closestDistance, UsedGlobalTrack: true}, true
}

func pathForGlobalProgress(journey *ctdf.Journey, globalProgress float64) (int, float64) {
	track := journey.Track
	shape := newStopProjectionShape(journey.TrackRef, track)
	previous := 0.0
	lastIndex := journey.LegCount() - 1
	index := -1
	for _, destination := range journey.LegCalls() {
		index++
		if destination.Stop == nil || destination.Stop.Location == nil || len(destination.Stop.Location.Coordinates) < 2 {
			continue
		}
		destinationProgress, ok := cachedStopProgress(shape, *destination.Stop.Location, track)
		if !ok {
			continue
		}
		if globalProgress <= destinationProgress || index == lastIndex {
			span := destinationProgress - previous
			if span <= 0 {
				return index, 0
			}
			return index, math.Max(0, math.Min(1, (globalProgress-previous)/span))
		}
		previous = destinationProgress
	}
	return lastIndex, 1
}

func closestTrackPosition(location ctdf.Location, track []ctdf.Location) (float64, float64, bool) {
	return closestTrackPositionBelow(location, track, math.Inf(1))
}

func closestTrackPositionBelow(location ctdf.Location, track []ctdf.Location, limit float64) (float64, float64, bool) {
	if len(location.Coordinates) < 2 {
		return 0, 0, false
	}
	lon, lat := location.Coordinates[0], location.Coordinates[1]
	closestDistance := limit
	closestAlong := 0.0
	along := 0.0
	lengths := cachedTrackLengths(track)
	for index := 0; index < len(track)-1; index++ {
		start, end := track[index], track[index+1]
		if len(start.Coordinates) < 2 || len(end.Coordinates) < 2 {
			continue
		}
		// A clamped projection lies inside the segment's coordinate bounds.
		// Longitude uses the chord lower bound at latitudes up to 60 degrees
		// (2R*cos(60)/180 > 35 km/degree). Avoid it across the antimeridian.
		if lengths != nil {
			x, y := start.Coordinates, end.Coordinates
			if (lat-math.Max(x[1], y[1]))*110000 > closestDistance || (math.Min(x[1], y[1])-lat)*110000 > closestDistance {
				continue
			}
			if math.Abs(lat) <= 60 && math.Abs(x[1]) <= 60 && math.Abs(y[1]) <= 60 && math.Abs(lon-x[0]) <= 180 && math.Abs(lon-y[0]) <= 180 &&
				((lon-math.Max(x[0], y[0]))*35000 > closestDistance || (math.Min(x[0], y[0])-lon)*35000 > closestDistance) {
				continue
			}
		}
		fraction := projectOntoTrackSegment(location, start, end)
		coordinates := [2]float64{start.Coordinates[0] + fraction*(end.Coordinates[0]-start.Coordinates[0]), start.Coordinates[1] + fraction*(end.Coordinates[1]-start.Coordinates[1])}
		projected := ctdf.Location{Coordinates: coordinates[:]}
		distance := location.Distance(&projected)
		var segmentLength float64
		if lengths != nil {
			along = lengths[index]
			segmentLength = lengths[index+1] - along
		} else {
			segmentLength = start.Distance(&end)
		}
		if distance < closestDistance {
			closestDistance = distance
			closestAlong = along + fraction*segmentLength
		}
		along += segmentLength
	}
	if lengths != nil {
		along = lengths[len(lengths)-1]
	}
	if along <= 0 || closestDistance >= limit {
		return 0, 0, false
	}
	return closestDistance, closestAlong / along, true
}

func projectOntoTrackSegment(point, start, end ctdf.Location) float64 {
	meanLatitudeRadians := ((point.Coordinates[1] + start.Coordinates[1] + end.Coordinates[1]) / 3) * math.Pi / 180
	longitudeScale := math.Cos(meanLatitudeRadians)
	dx := (end.Coordinates[0] - start.Coordinates[0]) * longitudeScale
	dy := end.Coordinates[1] - start.Coordinates[1]
	lengthSquared := dx*dx + dy*dy
	fraction := 0.0
	if lengthSquared > 0 {
		px := (point.Coordinates[0] - start.Coordinates[0]) * longitudeScale
		py := point.Coordinates[1] - start.Coordinates[1]
		fraction = math.Max(0, math.Min(1, (px*dx+py*dy)/lengthSquared))
	}
	return fraction
}
