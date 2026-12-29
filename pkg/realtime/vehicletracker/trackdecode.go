package vehicletracker

import (
	"github.com/travigo/travigo/pkg/ctdf"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/bsontype"
	"go.mongodb.org/mongo-driver/x/bsonx/bsoncore"
)

// Let the driver decode the metadata as usual, overriding only the track array.
type trackedShape struct {
	ctdf.JourneyTrack `bson:",inline"`
	Points            trackPoints `bson:"track"`
}

// Standard GeoJSON points need only their coordinates. Preserve uncommon
// driver-decoded shapes verbatim, including malformed and 3D vertices.
type trackPoints struct {
	pairs  [][2]float64
	legacy []ctdf.Location
}

func (p trackPoints) len() int { return len(p.pairs) + len(p.legacy) }
func (p trackPoints) at(i int) ctdf.Location {
	if p.pairs != nil {
		return ctdf.Location{Type: "Point", Coordinates: p.pairs[i][:]}
	}
	return p.legacy[i]
}

func (points *trackPoints) UnmarshalBSONValue(t bsontype.Type, data []byte) error {
	if t == bsontype.Array {
		if decoded, ok := decodeTrackPoints(data); ok {
			*points = trackPoints{pairs: decoded}
			return nil
		}
	}
	// Preserve driver conversions and errors for nonstandard or older shapes.
	*points = trackPoints{}
	return bson.UnmarshalValue(t, data, &points.legacy)
}

var pointType = bsoncore.Value{Type: bsontype.String, Data: bsoncore.AppendString(nil, "Point")}

// A cached shape is immutable and its coordinates share its lifetime. Use one
// backing array, with each point's capacity limited to its own pair.
func decodeTrackPoints(data bsoncore.Array) ([][2]float64, bool) {
	// Count without building a temporary []bsoncore.Value for long shapes.
	if len(data) < 5 || data[len(data)-1] != 0 {
		return nil, false
	}
	count := 0
	for rest := data[4 : len(data)-1]; len(rest) > 0; count++ {
		element, next, ok := bsoncore.ReadElement(rest)
		if !ok || element.Value().Type != bsontype.EmbeddedDocument {
			return nil, false
		}
		rest = next
	}
	points := make([][2]float64, count)
	remaining := data[4:]
	for i := range points {
		element, next, _ := bsoncore.ReadElement(remaining)
		remaining = next
		doc, ok := element.Value().DocumentOK()
		if !ok || !doc.Lookup("type").Equal(pointType) {
			return nil, false
		}
		pair, ok := doc.Lookup("coordinates").ArrayOK()
		if !ok || len(pair) < 5 {
			return nil, false
		}
		rest := pair[4:]
		for j := range 2 {
			element, next, ok := bsoncore.ReadElement(rest)
			if !ok {
				return nil, false
			}
			n, ok := element.Value().DoubleOK()
			if !ok {
				return nil, false
			}
			points[i][j] = n
			rest = next
		}
		if len(rest) != 1 || rest[0] != 0 {
			return nil, false
		}

	}
	return points, true
}
