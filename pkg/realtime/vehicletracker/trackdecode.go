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

type trackPoints []ctdf.Location

func (points *trackPoints) UnmarshalBSONValue(t bsontype.Type, data []byte) error {
	if t == bsontype.Array {
		if decoded, ok := decodeTrackPoints(data); ok {
			*points = decoded
			return nil
		}
	}
	// Preserve driver conversions and errors for nonstandard or older shapes.
	return bson.UnmarshalValue(t, data, (*[]ctdf.Location)(points))
}

var pointType = bsoncore.Value{Type: bsontype.String, Data: bsoncore.AppendString(nil, "Point")}

// A cached shape is immutable and its coordinates share its lifetime. Use one
// backing array, with each point's capacity limited to its own pair.
func decodeTrackPoints(data bsoncore.Array) ([]ctdf.Location, bool) {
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
	points := make([]ctdf.Location, count)
	coords := make([]float64, 2*count)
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
			coords[2*i+j] = n
			rest = next
		}
		if len(rest) != 1 || rest[0] != 0 {
			return nil, false
		}
		points[i] = ctdf.Location{Type: "Point", Coordinates: coords[2*i : 2*i+2 : 2*i+2]}
	}
	return points, true
}
