package datalinker

import (
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/travigo/travigo/pkg/ctdf"
)

type matchStop struct {
	ctdf.Stop                              `bson:",inline"`
	LinkServices                           []string
	LinkParentName                         string
	parsed                                 bool
	name, direction, indicator, parentName string
}

// A projected stop is immutable while it is in the spatial window.
func (s *matchStop) prepare() {
	if s.parsed {
		return
	}
	s.name = matchName(&s.Stop)
	s.direction = stopDirection(&s.Stop)
	s.indicator = withoutDirection(s.Descriptor)
	s.parentName = stopWords(s.LinkParentName)
	s.parsed = true
}

func (s *matchStop) dataset() string {
	if s.DataSource == nil {
		return ""
	}
	return s.DataSource.DatasetID
}

func stopWords(s string) string {
	return strings.Join(strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }), " ")
}

var boundDirection = regexp.MustCompile(`\b(north ?east|north ?west|south ?east|south ?west|north|south|east|west|ne|nw|se|sw|n|s|e|w) ?bound\b`)
var compass = map[string]string{"north": "n", "south": "s", "east": "e", "west": "w", "northeast": "ne", "northwest": "nw", "southeast": "se", "southwest": "sw", "n": "n", "s": "s", "e": "e", "w": "w", "nw": "nw", "ne": "ne", "se": "se", "sw": "sw"}

func stopDirection(s *ctdf.Stop) string {
	dir := compass[stopWords(s.Bearing)]
	for _, m := range boundDirection.FindAllStringSubmatch(stopWords(s.PrimaryName+" "+s.Descriptor), -1) {
		d := compass[strings.ReplaceAll(m[1], " ", "")]
		if dir != "" && dir != d {
			return "ambiguous"
		}
		dir = d
	}
	return dir
}

func withoutDirection(value string) string {
	return strings.Join(strings.Fields(boundDirection.ReplaceAllString(stopWords(value), "")), " ")
}

func matchName(s *ctdf.Stop) string {
	n := withoutDirection(s.PrimaryName)
	if s.LocationType == "1" || slices.Contains(s.TransportTypes, ctdf.TransportTypeRail) {
		for _, suffix := range []string{" railway station", " train station", " rail station", " station"} {
			if base, ok := strings.CutSuffix(n, suffix); ok {
				return base
			}
		}
	}
	return n
}

// Shorter names contained in longer ones are useful for review, but a
// qualifier may be the only difference between two neighbouring stations.
func relatedNames(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	for _, word := range strings.Fields(a) {
		if len(word) >= 4 && strings.Contains(" "+b+" ", " "+word+" ") {
			return true
		}
	}
	return false
}

func stopDistance(a, b *ctdf.Stop) float64 {
	if !validTransferLocation(a.Location) || !validTransferLocation(b.Location) {
		return -1
	}
	x, y := a.Location.Coordinates, b.Location.Coordinates
	return metresPerDegree * math.Hypot(y[1]-x[1], math.Remainder(y[0]-x[0], 360)*math.Cos((x[1]+y[1])*math.Pi/360))
}

func isRoadStop(s *ctdf.Stop) bool {
	return slices.Contains(s.TransportTypes, ctdf.TransportTypeBus) || slices.Contains(s.TransportTypes, ctdf.TransportTypeCoach) || slices.Contains(s.TransportTypes, ctdf.TransportTypeTaxiBus)
}

func matchRadius(s *ctdf.Stop) float64 {
	if isRoadStop(s) {
		return 30
	}
	r := 250.0
	for _, mode := range s.TransportTypes {
		switch mode {
		case ctdf.TransportTypeTram, ctdf.TransportTypeMetro:
			r = min(r, 50)
		case ctdf.TransportTypeRail:
			r = min(r, 200)
		}
	}
	return r
}

func overlaps(a, b []string) bool {
	for _, v := range a {
		if v != "" && slices.Contains(b, v) {
			return true
		}
	}
	return false
}

func codes(s *ctdf.Stop, prefix string) []string {
	var result []string
	for _, id := range s.OtherIdentifiers {
		if strings.HasPrefix(id, prefix) && len(id) > len(prefix) {
			result = append(result, id)
		}
	}
	if strings.HasPrefix(s.PrimaryIdentifier, prefix) {
		result = append(result, s.PrimaryIdentifier)
	}
	return result
}

func stopConflict(a, b *ctdf.Stop, da, db string) string {
	if da == "ambiguous" || db == "ambiguous" || da != "" && db != "" && da != db {
		return "direction"
	}
	if a.PlatformCode != "" && b.PlatformCode != "" && !strings.EqualFold(a.PlatformCode, b.PlatformCode) {
		return "platform"
	}
	for _, prefix := range []string{"gb-atco-", "gb-crs-", "gb-stanox-", "gb-tiploc-", "gb-naptan-", "gb-nlc-"} {
		x, y := codes(a, prefix), codes(b, prefix)
		if len(x) > 0 && len(y) > 0 && !overlaps(x, y) {
			return "different " + prefix + " codes"
		}
	}
	return ""
}

func associationID(s *ctdf.Stop, kind string) string {
	for _, v := range s.Associations {
		if v != nil && v.Type == kind {
			return v.AssociatedIdentifier
		}
	}
	return ""
}

func classifyStops(a, b *matchStop, d float64) (string, string) {
	a.prepare()
	b.prepare()
	if reason := stopConflict(&a.Stop, &b.Stop, a.direction, b.direction); reason != "" {
		return "conflicting", reason
	}
	if strings.TrimPrefix(a.LocationType, "0") != strings.TrimPrefix(b.LocationType, "0") {
		return "conflicting", "station or boarding level differs"
	}
	if a.LocationType != "" && a.LocationType != "0" && a.LocationType != "1" {
		return "low", "entrance, node or boarding area"
	}
	if len(a.TransportTypes) != 1 || len(b.TransportTypes) != 1 || a.TransportTypes[0] == ctdf.TransportTypeUnknown || b.TransportTypes[0] == ctdf.TransportTypeUnknown {
		return "medium", "missing or mixed modes"
	}
	mode := a.TransportTypes[0]
	if mode != b.TransportTypes[0] {
		return "conflicting", "transport mode"
	}
	if a.Timezone != "" && b.Timezone != "" && a.Timezone != b.Timezone {
		return "conflicting", "timezone"
	}
	if a.name != b.name {
		return "low", "partial name"
	}
	if (a.PlatformCode == "") != (b.PlatformCode == "") {
		return "medium", "only one stand or platform known"
	}
	parentA, parentB := associationID(&a.Stop, "stop_group"), associationID(&b.Stop, "stop_group")
	if (parentA == "") != (parentB == "") {
		return "medium", "parent on one side only"
	}
	if x, y := associationID(&a.Stop, "locality"), associationID(&b.Stop, "locality"); x != "" && y != "" && x != y {
		return "conflicting", "locality"
	}
	if a.LinkParentName != "" && b.LinkParentName != "" && a.parentName != b.parentName {
		return "conflicting", "parent station"
	}
	shared := overlaps(a.LinkServices, b.LinkServices)
	limit := 10.0
	switch mode {
	case ctdf.TransportTypeBus, ctdf.TransportTypeCoach, ctdf.TransportTypeTaxiBus:
		if a.direction == "" || b.direction == "" {
			return "medium", "unverified road direction"
		}
		if a.indicator != b.indicator {
			return "medium", "different stop indicators"
		}
		limit = 8
	case ctdf.TransportTypeTram, ctdf.TransportTypeMetro, ctdf.TransportTypeRail, ctdf.TransportTypeFerry:
		if a.LocationType == "1" {
			limit = matchRadius(&a.Stop) / 3
		} else if a.indicator != b.indicator || a.direction != b.direction {
			// Opposing boarding points often share a route label.
			return "medium", "different boarding indicators"
		} else if a.PlatformCode == "" && a.direction == "" && !(mode == ctdf.TransportTypeRail && shared && parentA == "") {
			return "medium", "unverified boarding point"
		}
	default:
		return "low", "unsupported mode"
	}
	if parentA != "" && parentA != parentB && (a.LinkParentName == "" || b.LinkParentName == "") && !shared {
		return "medium", "unverified parent stations"
	}
	if d > limit {
		return "medium", "outside automatic distance"
	}
	if isRoadStop(&a.Stop) {
		return "high", "matching direction, name and proximity"
	}
	if shared {
		return "high", "name, mode, proximity and shared service"
	}
	return "high", "name, mode and compatible boarding evidence"
}
